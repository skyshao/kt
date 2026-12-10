package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
	"kt/internal/modules"
	"kt/internal/sshpool"
	"kt/internal/tx"
)

func printDiskUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt disk <子命令> [参数]

子命令:
  ls   [选项]                    只读盘点节点块设备，标出可初始化裸盘
  init <设备> [挂载点] -g TARGET 安全预检、备份 fstab、格式化并挂载（默认读取 60-disk.yml）

示例:
  kt disk ls -g all
  kt disk init vdd /qingstor -g k8s_worker --dry-run
  kt disk init vdd -g k8s_worker --yes
`)
}

func (a *appContext) cmdDisk(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printDiskUsage(stdout)
		return 1
	}
	switch args[0] {
	case "-h", "--help", "help":
		printDiskUsage(stdout)
		return 0
	case "ls":
		return a.cmdDiskLS(args[1:], stdout, stderr)
	case "init":
		return a.cmdDiskInit(args[1:], stdout, stderr)
	default:
		logErr(stderr, fmt.Sprintf("未知 disk 子命令：%s（仅支持 ls / init）", args[0]))
		return 1
	}
}

func (a *appContext) cmdDiskLS(args []string, stdout, stderr io.Writer) int {
	targetPat := "all"
	invPath := ""
	forks := 0
	listOnly := false

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			fmt.Fprintln(stdout, "用法: kt disk ls [-g TARGET] [-i FILE] [-f N] [--list-hosts]")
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
		case "--list-hosts":
			listOnly = true
		default:
			logErr(stderr, fmt.Sprintf("未知选项：%s", args[i]))
			return 1
		}
	}

	cfg, inv, ledger, err := a.loadRuntimeBundle(invPath, listOnly)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}
	targets, err := resolveTargets(inv, ledger, targetPat)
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

	logStep(stdout, fmt.Sprintf("磁盘盘点 | 目标：%s（%d 台）", targetPat, len(targets)))
	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	outs, runErr := modules.RunDiskLS(context.Background(), pool, targets, a.rootDir, forks)
	for _, o := range outs {
		fmt.Fprintf(stdout, "--- %s ---\n%s", o.Host, ensureTrailingNL(o.Stdout))
	}
	if runErr != nil {
		logErr(stderr, runErr.Error())
		return 1
	}
	logInfo(stdout, "磁盘盘点完成 ✓")
	return 0
}

func (a *appContext) cmdDiskInit(args []string, stdout, stderr io.Writer) int {
	targetPat := ""
	invPath := ""
	forks := 0
	devArg := ""
	mountDir := ""
	mountSet := false
	fs := ""
	opts := ""
	label := ""
	owner := ""
	modePerm := ""
	allowNonempty := false
	allowSet := false
	dryRun := false
	yes := false
	listOnly := false

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			fmt.Fprintln(stdout, "用法: kt disk init <设备> [挂载点] -g TARGET [--fs xfs|ext4] [--opts OPTS] [--label L] [--owner U] [--mode M] [--allow-nonempty] [--dry-run] [--yes] [--list-hosts]")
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
		case "--fs":
			i++
			fs = args[i]
		case "--opts":
			i++
			opts = args[i]
		case "--label":
			i++
			label = args[i]
		case "--owner":
			i++
			owner = args[i]
		case "--mode":
			i++
			modePerm = args[i]
		case "--allow-nonempty":
			allowNonempty = true
			allowSet = true
		case "--dry-run":
			dryRun = true
		case "--yes":
			yes = true
		case "--list-hosts":
			listOnly = true
		default:
			if strings.HasPrefix(args[i], "-") {
				logErr(stderr, fmt.Sprintf("未知选项：%s", args[i]))
				return 1
			}
			if devArg == "" {
				devArg = args[i]
			} else if !mountSet {
				mountDir = args[i]
				mountSet = true
			} else {
				logErr(stderr, fmt.Sprintf("多余参数：%s", args[i]))
				return 1
			}
		}
	}

	if devArg == "" {
		logErr(stderr, "用法：kt disk init <设备> [挂载点] -g TARGET")
		return 1
	}
	if targetPat == "" {
		logErr(stderr, "disk init 属于不可逆磁盘操作，必须显式指定目标主机 -g（如 -g k8s_worker 或 -g all）")
		return 1
	}

	cfg, inv, ledger, err := a.loadRuntimeBundle(invPath, listOnly || dryRun)
	if err != nil {
		// If dryRun failed only because vault wasn't available, don't mask real errors unless vault is required
		logErr(stderr, err.Error())
		return 1
	}

	if !mountSet {
		mountDir = cfg.DiskMountDir
	}
	if fs == "" {
		fs = cfg.DiskFS
	}
	if opts == "" {
		opts = cfg.DiskMountOpts
	}
	if !allowSet {
		allowNonempty = cfg.DiskAllowNonempty
	}
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}

	initOpts := modules.DiskInitOpts{
		Device:        devArg,
		MountDir:      mountDir,
		FS:            fs,
		MountOpts:     opts,
		Label:         label,
		Owner:         owner,
		ModePerm:      modePerm,
		AllowNonempty: allowNonempty,
		DryRun:        dryRun,
		Forks:         forks,
	}
	if err := modules.ValidateDiskInitOpts(&initOpts, cfg); err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	targets, err := resolveTargets(inv, ledger, targetPat)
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

	if !dryRun && !yes {
		logWarn(stderr, "即将执行磁盘初始化操作（格式化属于不可逆变更）：")
		fmt.Fprintf(stdout, "  目标模式 : %s (%d 台)\n  目标设备 : %s\n  挂载目录 : %s\n  文件系统 : %s\n  fstab选项: %s\n",
			targetPat, len(targets), initOpts.Device, initOpts.MountDir, initOpts.FS, initOpts.MountOpts)
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			logErr(stderr, "非交互终端执行 disk init 必须追加 --yes（建议先跑 --dry-run）")
			return 1
		}
		fmt.Fprint(stdout, "确认继续执行? 请输入 yes 确认: ")
		ans, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.TrimSpace(ans) != "yes" {
			logWarn(stdout, "已取消执行")
			return 0
		}
	}

	logStep(stdout, fmt.Sprintf("磁盘初始化 | %s | %s -> %s (%s)", targetPat, initOpts.Device, initOpts.MountDir, initOpts.FS))
	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	outs, runErr := modules.RunDiskInit(context.Background(), pool, targets, a.rootDir, a.runID, cfg, initOpts)
	for _, o := range outs {
		fmt.Fprintf(stdout, "--- %s [%s] ---\n%s", o.Host, o.State, ensureTrailingNL(o.Stdout))
	}
	if runErr != nil {
		logErr(stderr, runErr.Error())
		return 1
	}
	if dryRun {
		logInfo(stdout, "磁盘预检演练完成 ✓（未做任何改动）")
	} else {
		logInfo(stdout, "磁盘初始化完成 ✓（/etc/fstab 已备份至 backup/disk/）")
	}
	return 0
}

func printBackupUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt backup <子命令>

子命令:
  list                     列出已备份的服务、主机数与最近 run
  show <服务> [run_id]      列出某次备份的文件
  restore <服务> [run_id]   推回原路径（默认只预览，确认恢复请加 --yes）
    --hosts PATTERN        只恢复匹配的主机（如 'master*'）
    --yes                  确认执行 restore
`)
}

func (a *appContext) cmdBackup(args []string, stdout, stderr io.Writer) int {
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
		args = args[1:]
	}

	hostPat := ""
	invPath := ""
	yes := false
	var pos []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printBackupUsage(stdout)
			return 0
		case "--hosts":
			i++
			hostPat = args[i]
		case "-i", "--inventory":
			i++
			invPath = args[i]
		case "--yes":
			yes = true
		default:
			pos = append(pos, args[i])
		}
	}

	switch sub {
	case "-h", "--help", "help":
		printBackupUsage(stdout)
		return 0
	case "list":
		sums, err := tx.ListBackups(a.rootDir)
		if err != nil {
			logErr(stderr, err.Error())
			return 1
		}
		if len(sums) == 0 {
			logInfo(stdout, "还没有任何备份（backup/ 为空）")
			return 0
		}
		fmt.Fprintf(stdout, "%-14s %-8s %-20s %-8s %s\n", "服务", "主机数", "最近run", "文件数", "大小(B)")
		fmt.Fprintln(stdout, strings.Repeat("-", 68))
		for _, s := range sums {
			r := s.LatestRun
			if r == "" {
				r = "-"
			}
			fmt.Fprintf(stdout, "%-14s %-8d %-20s %-8d %d\n", s.Service, s.HostCount, r, s.FileCount, s.SizeBytes)
		}
		return 0

	case "show":
		if len(pos) < 1 {
			logErr(stderr, "用法：kt backup show <服务> [run_id]")
			return 1
		}
		runID := ""
		if len(pos) >= 2 {
			runID = pos[1]
		}
		files, resolvedRun, err := tx.ShowBackup(a.rootDir, pos[0], runID)
		if err != nil {
			logErr(stderr, err.Error())
			return 1
		}
		logStep(stdout, fmt.Sprintf("%s / %s", pos[0], resolvedRun))
		for _, f := range files {
			fmt.Fprintln(stdout, "  "+f)
		}
		return 0

	case "restore":
		if len(pos) < 1 {
			logErr(stderr, "用法：kt backup restore <服务> [run_id] [--hosts PATTERN] [--yes]")
			return 1
		}
		svc := pos[0]
		runID := ""
		if len(pos) >= 2 {
			runID = pos[1]
		}
		plan, resolvedRun, err := tx.CollectRestorePlan(a.rootDir, svc, runID, hostPat)
		if err != nil {
			logErr(stderr, err.Error())
			return 1
		}
		if len(plan) == 0 {
			logWarn(stderr, fmt.Sprintf("未找到匹配的备份文件（service=%s, run=%s）", svc, resolvedRun))
			return 0
		}
		logStep(stdout, fmt.Sprintf("回滚预览：%s / %s（%d 台主机）", svc, resolvedRun, len(plan)))
		for host, items := range plan {
			for _, it := range items {
				fmt.Fprintf(stdout, "  %s: %s -> %s\n", host, it.LocalPath, it.RemotePath)
			}
		}
		if !yes {
			logWarn(stdout, "预览模式未实际推回；确认回滚请追加 --yes")
			return 0
		}

		cfg, inv, ledger, err := a.loadRuntimeBundle(invPath, false)
		if err != nil {
			logErr(stderr, err.Error())
			return 1
		}
		var hostList []string
		for h := range plan {
			hostList = append(hostList, h)
		}
		targets, err := resolveTargets(inv, ledger, strings.Join(hostList, ","))
		if err != nil {
			logErr(stderr, err.Error())
			return 1
		}
		pool := sshpool.NewPool(10 * time.Second)
		defer pool.Close()

		results := tx.RestoreBackup(context.Background(), pool, targets, plan, cfg.ExecDefaultForks, false)
		failCnt := 0
		for _, r := range results {
			if r.Err != nil {
				failCnt++
				logErr(stderr, fmt.Sprintf("%s: %v", r.Target.Name, r.Err))
			} else {
				fmt.Fprintf(stdout, "  [OK] %s 恢复 %d 个文件\n", r.Target.Name, r.Value)
			}
		}
		if failCnt > 0 {
			return 1
		}
		logInfo(stdout, "备份恢复完成 ✓")
		return 0

	default:
		logErr(stderr, fmt.Sprintf("未知 backup 子命令：%s", sub))
		return 1
	}
}
