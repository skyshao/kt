package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"kt/internal/transfer"
	"kt/internal/sshpool"
	"kt/internal/vault"
)

func printSyncUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt sync <源主机>:<源目录> [目标目录] [参数]
      kt sync <本地目录> [目标目录] [参数]

自适应树形分发（默认阅读 50-sync.yml）：优先节点间 tree/p2p 扩散（零中转落盘），
东西向不可达的节点自动降级为控制机流式中转（stream），支持断线重路由与校验续传。

常用参数:
  -g, --group TARGET       目标主机模式（默认 all）
  -i, --inventory FILE     主机清单路径
  -f, --forks N            并发数（默认读取 50-sync.yml）
      --transport MODE     传输模式：auto（默认）/ tree / p2p / stream / hub
      --engine TYPE        兼容引擎参数：auto / rsync / tar
      --retries N          失败自动重试次数
      --bwlimit RATE       单连接限速（如 200M）
      --temp-dir DIR       hub 模式控制机中转目录
      --keep-temp          保留控制机中转目录
      --delete             镜像模式：删除目标多余文件
      --backup             覆盖前在目标保留 .bak.<run_id>
      --compress           启用传输压缩
      --exclude PATTERN    排除模式（可多次指定）
      --owner USER[:GRP]   同步后设置属主
      --mode MODE          同步后设置权限
      --no-become          禁用自动 sudo 提权
      --include-src        目标列表保留源主机
      --no-space-check     跳过磁盘空间预检
      --dry-run            演练模式
      --list-hosts         只列出目标主机
      --src-user USER      外部源主机登录用户
      --src-port PORT      外部源主机 SSH 端口
      --src-key FILE       外部源主机私钥
      --src-pass PASS      外部源主机密码
`)
}

func (a *appContext) cmdSync(args []string, stdout, stderr io.Writer) int {
	src := ""
	dest := ""
	targetPat := "all"
	invPath := ""
	transport := ""
	engine := ""
	forks := 0
	retries := -1
	bwlimit := ""
	tempDir := ""
	keepTemp, keepSet := false, false
	delExtra, delSet := false, false
	backup, backupSet := false, false
	compress, compSet := false, false
	noBecome := false
	includeSrc := false
	noSpaceCheck := false
	dryRun := false
	listOnly := false
	owner := ""
	mode := ""
	srcUser := ""
	srcPort := 0
	srcKey := ""
	srcPass := os.Getenv("KT_SYNC_SRC_PASS")
	var excludes []string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printSyncUsage(stdout)
			return 0
		case "-g", "--group":
			i++
			targetPat = args[i]
		case "-i", "--inventory":
			i++
			invPath = args[i]
		case "-f", "--forks":
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				logErr(stderr, fmt.Sprintf("--forks 必须是正整数：%s", args[i]))
				return 1
			}
			forks = n
		case "--transport":
			i++
			transport = args[i]
		case "--engine":
			i++
			engine = args[i]
		case "--retries":
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 0 {
				logErr(stderr, fmt.Sprintf("--retries 必须是非负整数：%s", args[i]))
				return 1
			}
			retries = n
		case "--bwlimit":
			i++
			bwlimit = args[i]
		case "--temp-dir":
			i++
			tempDir = args[i]
		case "--keep-temp":
			keepTemp, keepSet = true, true
		case "--delete":
			delExtra, delSet = true, true
		case "--backup":
			backup, backupSet = true, true
		case "--compress":
			compress, compSet = true, true
		case "--exclude":
			i++
			excludes = append(excludes, args[i])
		case "--owner":
			i++
			owner = args[i]
		case "--mode":
			i++
			mode = args[i]
		case "--no-become":
			noBecome = true
		case "--include-src":
			includeSrc = true
		case "--no-space-check":
			noSpaceCheck = true
		case "--dry-run":
			dryRun = true
		case "--list-hosts":
			listOnly = true
		case "--src-user":
			i++
			srcUser = args[i]
		case "--src-port":
			i++
			p, _ := strconv.Atoi(args[i])
			srcPort = p
		case "--src-key":
			i++
			srcKey = args[i]
		case "--src-pass":
			i++
			srcPass = args[i]
		default:
			if strings.HasPrefix(args[i], "-") {
				logErr(stderr, fmt.Sprintf("未知选项：%s（kt sync -h 查看帮助）", args[i]))
				return 1
			}
			if src == "" {
				src = args[i]
			} else if dest == "" {
				dest = args[i]
			} else {
				logErr(stderr, fmt.Sprintf("多余参数：%s", args[i]))
				return 1
			}
		}
	}

	if src == "" {
		printSyncUsage(stdout)
		return 1
	}

	cfg, inv, ledger, err := a.loadRuntimeBundle(invPath, listOnly)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	if transport == "" {
		transport = cfg.SyncTransport
	}
	if engine == "" {
		engine = cfg.SyncEngine
	}
	if forks <= 0 {
		forks = cfg.SyncForks
	}
	if retries < 0 {
		retries = cfg.SyncRetries
	}
	if bwlimit == "" {
		bwlimit = cfg.SyncBwlimit
	}
	if tempDir == "" {
		tempDir = cfg.SyncTempDir
	}
	if !keepSet {
		keepTemp = cfg.SyncKeepTemp
	}
	if !delSet {
		delExtra = cfg.SyncDelete
	}
	if !backupSet {
		backup = cfg.SyncBackup
	}
	if !compSet {
		compress = cfg.SyncCompress
	}
	mergedExcludes := append(append([]string{}, cfg.SyncExcludes...), excludes...)

	if listOnly {
		hosts, mErr := inv.MatchHosts(targetPat)
		if mErr != nil {
			logErr(stderr, mErr.Error())
			return 1
		}
		fmt.Fprintf(stdout, "  hosts (%d):\n", len(hosts))
		for _, h := range hosts {
			fmt.Fprintf(stdout, "    %s\n", h.Name)
		}
		return 0
	}

	// Prompt password for external source host if no key/pass supplied
	if strings.Contains(src, ":") && !fileOrDirExists(src) && srcKey == "" && srcPass == "" {
		hostSpec := strings.SplitN(src, ":", 2)[0]
		hostOnly := hostSpec
		if strings.Contains(hostSpec, "@") {
			hostOnly = strings.SplitN(hostSpec, "@", 2)[1]
		}
		if _, ok := inv.LookupHost(hostOnly); !ok && !dryRun {
			if pw, pErr := vault.PromptPassword(fmt.Sprintf("外部源主机 (%s) 登录密码（回车跳过）: ", hostSpec)); pErr == nil {
				srcPass = pw
			}
		}
	}

	logFile, logPath, err := a.openLog("sync")
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	defer logFile.Close()
	out := io.MultiWriter(stdout, logFile)

	pool := sshpool.NewPool(15 * time.Second)
	defer pool.Close()

	start := time.Now()
	results, runErr := transfer.RunSync(context.Background(), pool, inv, cfg, ledger, transfer.SyncOpts{
		Src:           src,
		Dest:          dest,
		TargetPattern: targetPat,
		Transport:     transport,
		Engine:        engine,
		Forks:         forks,
		Retries:       retries,
		Bwlimit:       bwlimit,
		TempDir:       tempDir,
		KeepTemp:      keepTemp,
		Delete:        delExtra,
		Backup:        backup,
		Compress:      compress,
		Excludes:      mergedExcludes,
		Owner:         owner,
		Mode:          mode,
		NoBecome:      noBecome,
		IncludeSrc:    includeSrc,
		NoSpaceCheck:  noSpaceCheck,
		DryRun:        dryRun,
		SrcUser:       srcUser,
		SrcPort:       srcPort,
		SrcKey:        srcKey,
		SrcPass:       srcPass,
		RunID:         a.runID,
	}, out)
	if runErr != nil {
		logErr(stderr, fmt.Sprintf("%v（日志：%s）", runErr, logPath))
		return 1
	}
	if dryRun {
		return 0
	}

	okCnt, failCnt := 0, 0
	logStep(out, fmt.Sprintf("同步汇总（总耗时 %s）", time.Since(start).Round(time.Millisecond)))
	for _, r := range results {
		if r.OK {
			okCnt++
			fmt.Fprintf(out, "  [OK  ] %-22s (%s)\n", r.Host, r.Transport)
		} else {
			failCnt++
			fmt.Fprintf(out, "  [FAIL] %-22s (%s): %v\n", r.Host, r.Transport, r.Err)
		}
	}
	if failCnt > 0 {
		logErr(stderr, fmt.Sprintf("同步未全部成功：%d 成功，%d 失败，日志：%s", okCnt, failCnt, logPath))
		return 1
	}
	logInfo(out, fmt.Sprintf("全部 %d 台目标主机同步完成 ✓（日志：%s）", okCnt, logPath))
	return 0
}

func fileOrDirExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
