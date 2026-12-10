package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"kt/internal/config"
	"kt/internal/sshpool"
	"kt/internal/transfer"
	"kt/internal/vault"
)

func printImagesUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt images <子命令> [参数]

子命令:
  copy <SRC> <DEST> [选项]     镜像拷贝（默认开启多架构 --all；支持 --from-file 清单并发）
  load <SRC> [选项]            导入镜像（远程优先临时 OCI Registry 按层直拉，不通自动降级 tar）
  sync [选项] <SRC> <DEST>     透传 skopeo sync
  raw  <skopeo原生参数...>     显式透传给 skopeo

copy 常用选项（默认值读取 40-images.yml）:
  --all                        多架构模式（copy 默认开启）
  --no-all                     关闭 copy 默认多架构，仅拷贝当前主机单架构
  --arch ARCH                  指定架构（如 amd64 / arm64，自动关闭默认 --all）
  --os OS                      指定 OS（默认读取 40-images.yml）
  --format FMT                 导出本地 tar 格式：多架构默认 oci，单架构默认 docker
  --insecure / --no-insecure   是否跳过 TLS 校验（默认读取 40-images.yml）
  --src-creds USER:PASS        源仓库认证
  --dest-creds USER:PASS       目标仓库认证
  --use-vault-creds            从 vault.yml 的 vault_registry_credentials 读取目标认证
  --from-file FILE             批量镜像清单文件（文本或 YAML）
  --dest-prefix PREFIX         配合 --from-file 自动拼装目标仓库前缀
  -c, --concurrency N          批量拷贝并发数（默认读取 40-images.yml）
  --dry-run                    演练模式

load 常用选项:
  -g, --group TARGET           目标主机（不指定则本机导入）
  -i, --inventory FILE         主机清单路径
  -f, --forks N                远程并发数
  --load-mode MODE             auto（默认，优先临时 Registry 直拉）/ registry / tar
  --runtime TYPE               auto / containerd / docker
  --namespace NS               containerd 命名空间（默认读取 40-images.yml）
  --all / --arch ARCH          全架构或指定架构
`)
}

func (a *appContext) cmdImages(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printImagesUsage(stdout)
		return 1
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "-h", "--help", "help":
		printImagesUsage(stdout)
		return 0
	case "copy":
		return a.cmdImagesCopy(rest, stdout, stderr)
	case "load":
		return a.cmdImagesLoad(rest, stdout, stderr)
	case "sync":
		return a.cmdImagesSync(rest, stdout, stderr)
	case "raw":
		return a.cmdImagesRaw(rest, stdout, stderr)
	default:
		return a.cmdImagesRaw(args, stdout, stderr)
	}
}

func (a *appContext) cmdImagesCopy(args []string, stdout, stderr io.Writer) int {
	cfg, err := config.LoadConfig(a.rootDir)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	opts := transfer.CopyOpts{
		All:      cfg.ImagesCopyAll,
		OS:       cfg.ImagesDefaultOS,
		Insecure: cfg.ImagesInsecure,
	}
	fromFile := ""
	destPrefix := ""
	concurrency := cfg.ImagesCopyConcurrency

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printImagesUsage(stdout)
			return 0
		case "--all":
			opts.All = true
			opts.ExplicitAll = true
		case "--no-all":
			opts.All = false
			opts.NoAll = true
		case "--arch":
			i++
			opts.Arch = args[i]
		case "--os":
			i++
			opts.OS = args[i]
		case "--format":
			i++
			opts.Format = args[i]
			opts.FormatSet = true
		case "--insecure":
			opts.Insecure = true
		case "--no-insecure":
			opts.Insecure = false
		case "--src-creds":
			i++
			opts.SrcCreds = args[i]
		case "--dest-creds":
			i++
			opts.DestCreds = args[i]
		case "--use-vault-creds":
			opts.UseVault = true
		case "--from-file":
			i++
			fromFile = args[i]
		case "--dest-prefix":
			i++
			destPrefix = args[i]
		case "-c", "--concurrency":
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				logErr(stderr, fmt.Sprintf("--concurrency 必须是正整数：%s", args[i]))
				return 1
			}
			concurrency = n
		case "--dry-run":
			opts.DryRun = true
		case "--":
			opts.Extra = append(opts.Extra, args[i+1:]...)
			i = len(args)
		default:
			if strings.HasPrefix(args[i], "-") {
				opts.Extra = append(opts.Extra, args[i])
			} else if opts.Src == "" && fromFile == "" {
				opts.Src = args[i]
			} else if opts.Dest == "" && fromFile == "" {
				opts.Dest = args[i]
			} else {
				opts.Extra = append(opts.Extra, args[i])
			}
		}
	}

	skBin, err := transfer.ResolveSkopeo(a.rootDir)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	var ledger *vault.Ledger
	if opts.UseVault {
		_, _, l, lErr := a.loadRuntimeBundle("", false)
		if lErr != nil {
			logErr(stderr, lErr.Error())
			return 1
		}
		ledger = l
	}

	// Batch manifest mode
	if fromFile != "" {
		pairs, pErr := transfer.ParseImageListFile(fromFile, destPrefix)
		if pErr != nil {
			logErr(stderr, pErr.Error())
			return 1
		}
		logStep(stdout, fmt.Sprintf("images copy 批量同步（%d 个镜像，并发=%d）", len(pairs), concurrency))
		if err := transfer.RunImagesCopyBatch(context.Background(), a.rootDir, skBin, pairs, opts, ledger, concurrency, stdout); err != nil {
			logErr(stderr, err.Error())
			return 1
		}
		if !opts.DryRun {
			logInfo(stdout, "批量 images copy 完成 ✓")
		}
		return 0
	}

	plan, err := transfer.BuildCopyPlan(a.rootDir, skBin, opts, ledger)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	logStep(stdout, "images copy")
	fmt.Fprintf(stdout, "  源  ：%s\n  目标：%s\n", plan.NormSrc, plan.NormDest)
	if plan.AllArch {
		fmt.Fprintln(stdout, "  架构：全部架构 (--all)")
	} else if opts.Arch != "" {
		fmt.Fprintf(stdout, "  架构：%s/%s\n", opts.OS, opts.Arch)
	} else if plan.AutoSingleReason != "" {
		fmt.Fprintf(stdout, "  架构：当前主机单架构（%s）\n", plan.AutoSingleReason)
	} else if opts.NoAll {
		fmt.Fprintln(stdout, "  架构：当前主机单架构 (--no-all)")
	}

	if opts.DryRun {
		logWarn(stderr, "演练模式，未实际执行：")
		fmt.Fprintf(stdout, "  %s %s\n", plan.SkopeoBin, strings.Join(plan.Args, " "))
		return 0
	}

	logFile, logPath, err := a.openLog("images-copy")
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	defer logFile.Close()

	cmd := exec.Command(plan.SkopeoBin, plan.Args...)
	cmd.Stdout = io.MultiWriter(stdout, logFile)
	cmd.Stderr = io.MultiWriter(stderr, logFile)
	if err := cmd.Run(); err != nil {
		logErr(stderr, fmt.Sprintf("images copy 失败：%v（日志：%s）", err, logPath))
		return 1
	}
	logInfo(stdout, "images copy 完成 ✓")
	return 0
}

func (a *appContext) cmdImagesLoad(args []string, stdout, stderr io.Writer) int {
	cfg, err := config.LoadConfig(a.rootDir)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	opts := transfer.LoadOpts{
		OS:        cfg.ImagesDefaultOS,
		Insecure:  cfg.ImagesInsecure,
		Namespace: cfg.ImagesContainerdNamespace,
		RemoteDir: cfg.ImagesRemoteTmpDir,
		LoadMode:  cfg.ImagesLoadMode,
		Runtime:   "auto",
		RunID:     a.runID,
	}
	invPath := ""
	targetSet := false
	listOnly := false

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printImagesUsage(stdout)
			return 0
		case "-g", "--group":
			i++
			opts.TargetPattern = args[i]
			targetSet = true
		case "-i", "--inventory":
			i++
			invPath = args[i]
		case "-f", "--forks":
			i++
			n, _ := strconv.Atoi(args[i])
			opts.Forks = n
		case "--load-mode":
			i++
			opts.LoadMode = args[i]
		case "--runtime":
			i++
			opts.Runtime = args[i]
		case "--namespace":
			i++
			opts.Namespace = args[i]
		case "--remote-dir":
			i++
			opts.RemoteDir = args[i]
		case "--keep-remote":
			opts.KeepRemote = true
		case "--no-extract-arch":
			opts.NoExtractArch = true
		case "--all":
			opts.All = true
		case "--arch":
			i++
			opts.Arch = args[i]
		case "--os":
			i++
			opts.OS = args[i]
		case "--insecure":
			opts.Insecure = true
		case "--no-insecure":
			opts.Insecure = false
		case "--src-creds":
			i++
			opts.SrcCreds = args[i]
		case "--list-hosts":
			listOnly = true
		case "--dry-run":
			opts.DryRun = true
		default:
			if strings.HasPrefix(args[i], "-") {
				logErr(stderr, fmt.Sprintf("未知选项：%s", args[i]))
				return 1
			}
			if opts.Src == "" {
				opts.Src = args[i]
			} else {
				logErr(stderr, fmt.Sprintf("多余参数：%s", args[i]))
				return 1
			}
		}
	}

	if opts.Forks <= 0 {
		opts.Forks = cfg.ExecDefaultForks
	}

	var targets []sshpool.Target
	if targetSet {
		_, inv, ledger, err := a.loadRuntimeBundle(invPath, listOnly)
		if err != nil {
			logErr(stderr, err.Error())
			return 1
		}
		targets, err = resolveTargets(inv, ledger, opts.TargetPattern)
		if err != nil {
			logErr(stderr, err.Error())
			return 1
		}
		if listOnly {
			fmt.Fprintf(stdout, "  hosts (%d):\n", len(targets))
			for _, t := range targets {
				fmt.Fprintf(stdout, "    %s\n", t.Name)
			}
			return 0
		}
	}

	if opts.Src == "" {
		logErr(stderr, "用法：kt images load <镜像tar或docker://源> [-g 目标主机] [--all | --arch <架构>]")
		return 1
	}

	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	if err := transfer.RunImagesLoad(context.Background(), pool, targets, cfg, a.rootDir, opts, stdout); err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if !opts.DryRun {
		logInfo(stdout, "images load 完成 ✓")
	}
	return 0
}

func (a *appContext) cmdImagesSync(args []string, stdout, stderr io.Writer) int {
	cfg, err := config.LoadConfig(a.rootDir)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	skBin, err := transfer.ResolveSkopeo(a.rootDir)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	allArch := false
	arch := ""
	osName := cfg.ImagesDefaultOS
	insecure := cfg.ImagesInsecure
	dryRun := false
	srcCreds, destCreds := "", ""
	var pass []string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printImagesUsage(stdout)
			return 0
		case "--all":
			allArch = true
		case "--arch":
			i++
			arch = args[i]
		case "--os":
			i++
			osName = args[i]
		case "--insecure":
			insecure = true
		case "--no-insecure":
			insecure = false
		case "--src-creds":
			i++
			srcCreds = args[i]
		case "--dest-creds":
			i++
			destCreds = args[i]
		case "--dry-run":
			dryRun = true
		case "--":
			pass = append(pass, args[i+1:]...)
			i = len(args)
		default:
			pass = append(pass, args[i])
		}
	}

	pol, err := transfer.ResolveSkopeoPolicy(a.rootDir, pass)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	var cmdArgs []string
	cmdArgs = append(cmdArgs, pol...)
	if arch != "" {
		cmdArgs = append(cmdArgs, "--override-os", osName, "--override-arch", arch)
	}
	cmdArgs = append(cmdArgs, "sync")
	if allArch {
		cmdArgs = append(cmdArgs, "--all")
	}
	if insecure {
		cmdArgs = append(cmdArgs, "--src-tls-verify=false", "--dest-tls-verify=false")
	}
	if srcCreds != "" {
		cmdArgs = append(cmdArgs, "--src-creds", srcCreds)
	}
	if destCreds != "" {
		cmdArgs = append(cmdArgs, "--dest-creds", destCreds)
	}
	cmdArgs = append(cmdArgs, pass...)

	if dryRun {
		fmt.Fprintf(stdout, "  %s %s\n", skBin, strings.Join(cmdArgs, " "))
		return 0
	}
	cmd := exec.Command(skBin, cmdArgs...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	return 0
}

func (a *appContext) cmdImagesRaw(args []string, stdout, stderr io.Writer) int {
	skBin, err := transfer.ResolveSkopeo(a.rootDir)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	pol, err := transfer.ResolveSkopeoPolicy(a.rootDir, args)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	full := append(pol, args...)
	cmd := exec.Command(skBin, full...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode()
		}
		logErr(stderr, err.Error())
		return 1
	}
	return 0
}
