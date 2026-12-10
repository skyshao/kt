package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"kt/internal/config"
	"kt/internal/sshpool"
	"kt/internal/vault"
)

var builtinDangerRe = regexp.MustCompile(`(mkfs|wipefs|dd\s+if=|rm\s+-[a-zA-Z]*[rf]|reboot|shutdown|poweroff|init\s+0|>\s*/dev/(sd|nvme|vd)|chmod\s+-R\s+777)`)

func (a *appContext) loadRuntimeBundle(invPath string, skipVault bool) (*config.Config, *config.Inventory, *vault.Ledger, error) {
	cfg, err := config.LoadConfig(a.rootDir)
	if err != nil {
		return nil, nil, nil, err
	}
	if invPath == "" {
		invPath = a.defaultInventory()
	}
	inv, err := config.LoadInventory(invPath)
	if err != nil {
		return nil, nil, nil, err
	}
	if skipVault {
		return cfg, inv, &vault.Ledger{}, nil
	}
	vf := a.vaultFile()
	raw, err := os.ReadFile(vf)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("缺少加密台账 %s（请先执行 kt init）: %w", vf, err)
	}
	if !vault.IsEncrypted(raw) {
		return nil, nil, nil, fmt.Errorf("登录台账 %s 是明文！请先执行 kt vault encrypt", vf)
	}
	pw, err := vault.ResolvePassword(a.rootDir, "")
	if err != nil {
		return nil, nil, nil, err
	}
	plain, err := vault.Decrypt(raw, pw)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("解密台账失败：%w", err)
	}
	ledger, err := vault.ParseLedger(plain)
	if err != nil {
		return nil, nil, nil, err
	}
	return cfg, inv, ledger, nil
}

func resolveTargets(inv *config.Inventory, ledger *vault.Ledger, pattern string) ([]sshpool.Target, error) {
	hosts, err := inv.MatchHosts(pattern)
	if err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("目标主机列表为空（-g %s）", pattern)
	}
	targets := make([]sshpool.Target, len(hosts))
	for i, h := range hosts {
		hc := ledger.ResolveHostCred(h.Name, h.Groups, h.User, h.Port)
		targets[i] = sshpool.Target{
			Name:           h.Name,
			Addr:           h.Addr,
			User:           hc.User,
			Port:           hc.Port,
			Password:       hc.Password,
			BecomePassword: hc.BecomePassword,
			KeyFile:        hc.KeyFile,
			Become:         hc.Become,
		}
	}
	return targets, nil
}

func (a *appContext) cmdInit(_ []string, stdout, stderr io.Writer) int {
	a.prepareDirs()
	logStep(stdout, "初始化 kt 工程")
	invDst := filepath.Join(a.rootDir, "inventory", "hosts.yml")
	invSrc := filepath.Join(a.rootDir, "inventory", "hosts.yml.example")
	if _, err := os.Stat(invDst); err == nil {
		logInfo(stdout, "inventory/hosts.yml 已存在，保持不动")
	} else {
		tpl, err := os.ReadFile(invSrc)
		if err != nil {
			logErr(stderr, fmt.Sprintf("读取模板 %s 失败：%v", invSrc, err))
			return 1
		}
		if err := os.MkdirAll(filepath.Dir(invDst), 0755); err != nil {
			logErr(stderr, err.Error())
			return 1
		}
		if err := os.WriteFile(invDst, tpl, 0644); err != nil {
			logErr(stderr, err.Error())
			return 1
		}
		logInfo(stdout, "已生成 inventory/hosts.yml —— 请按现场填写主机名与 ansible_host")
	}

	if _, err := os.Stat(a.vaultFile()); err == nil {
		logInfo(stdout, "登录台账已存在，保持不动")
	} else {
		if rc := a.vaultInit(stdout, stderr); rc != 0 {
			return rc
		}
	}
	logInfo(stdout, "完成。下一步：kt vault edit 填入现场凭据 -> kt ping")
	return 0
}

func printPingUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt ping [选项]

参数:
  -g, --group TARGET     目标主机模式（默认 all）
  -i, --inventory FILE   主机清单路径
  -f, --forks N          并发数
      --list-hosts       只列出匹配的目标主机
`)
}

func (a *appContext) cmdPing(args []string, stdout, stderr io.Writer) int {
	targetPat := "all"
	invPath := ""
	forks := 0
	listOnly := false

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printPingUsage(stdout)
			return 0
		case "-g", "--group":
			if i+1 >= len(args) {
				logErr(stderr, args[i]+" 需要参数")
				return 1
			}
			i++
			targetPat = args[i]
		case "-i", "--inventory":
			if i+1 >= len(args) {
				logErr(stderr, args[i]+" 需要参数")
				return 1
			}
			i++
			invPath = args[i]
		case "-f", "--forks":
			if i+1 >= len(args) {
				logErr(stderr, args[i]+" 需要参数")
				return 1
			}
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
			logErr(stderr, fmt.Sprintf("未知选项：%s（kt ping -h 查看帮助）", args[i]))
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

	logStep(stdout, fmt.Sprintf("验证到 %d 台节点的 SSH 凭据（并发=%d）", len(targets), forks))
	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	results := sshpool.RunBatch(context.Background(), targets, forks, func(ctx context.Context, t sshpool.Target) (string, error) {
		return "pong", pool.Ping(ctx, t)
	})

	failCnt := 0
	for _, r := range results {
		if r.Err != nil {
			failCnt++
			fmt.Fprintf(stderr, "  [FAIL] %-20s (%s:%d user=%s) -> %v\n", r.Target.Name, r.Target.Addr, r.Target.Port, r.Target.User, r.Err)
		} else {
			fmt.Fprintf(stdout, "  [OK  ] %-20s (%s:%d user=%s) %s\n", r.Target.Name, r.Target.Addr, r.Target.Port, r.Target.User, r.Dur.Round(time.Millisecond))
		}
	}
	if failCnt > 0 {
		logErr(stderr, fmt.Sprintf("连通性检查：%d 成功，%d 失败", len(targets)-failCnt, failCnt))
		return 1
	}
	logInfo(stdout, fmt.Sprintf("全部 %d 台节点连通 ✓", len(targets)))
	return 0
}

func printExecUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt exec -a "命令" [参数]
      kt exec "命令"

参数:
  -g, --group TARGET     目标主机（默认 all）
  -i, --inventory FILE   主机清单路径
  -a, --args ARGS        要执行的命令
  -f, --forks N          并发数（默认读取 70-exec.yml）
  -b, --become           sudo 提权
      --timeout SEC      单机超时秒数（默认读取 70-exec.yml）
      --i-know           允许执行高危命令
      --list-hosts       只列出匹配的主机
`)
}

func (a *appContext) cmdExec(args []string, stdout, stderr io.Writer) int {
	targetPat := "all"
	invPath := ""
	cmdStr := ""
	forks := 0
	timeoutSec := -1
	become := false
	iKnow := false
	listOnly := false

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printExecUsage(stdout)
			return 0
		case "-g", "--group":
			i++
			if i >= len(args) {
				logErr(stderr, "-g 需要参数")
				return 1
			}
			targetPat = args[i]
		case "-i", "--inventory":
			i++
			if i >= len(args) {
				logErr(stderr, "-i 需要参数")
				return 1
			}
			invPath = args[i]
		case "-a", "--args":
			i++
			if i >= len(args) {
				logErr(stderr, "-a 需要参数")
				return 1
			}
			cmdStr = args[i]
		case "-f", "--forks":
			i++
			if i >= len(args) {
				logErr(stderr, "-f 需要参数")
				return 1
			}
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				logErr(stderr, fmt.Sprintf("--forks 必须是正整数：%s", args[i]))
				return 1
			}
			forks = n
		case "--timeout":
			i++
			if i >= len(args) {
				logErr(stderr, "--timeout 需要参数")
				return 1
			}
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 0 {
				logErr(stderr, fmt.Sprintf("--timeout 必须是非负整数：%s", args[i]))
				return 1
			}
			timeoutSec = n
		case "-b", "--become":
			become = true
		case "--i-know":
			iKnow = true
		case "--list-hosts":
			listOnly = true
		default:
			if strings.HasPrefix(args[i], "-") {
				logErr(stderr, fmt.Sprintf("未知选项：%s", args[i]))
				return 1
			}
			if cmdStr == "" {
				cmdStr = args[i]
			} else {
				logErr(stderr, fmt.Sprintf("多余参数：%s", args[i]))
				return 1
			}
		}
	}

	if !listOnly && cmdStr == "" {
		printExecUsage(stdout)
		return 1
	}

	cfg, inv, ledger, err := a.loadRuntimeBundle(invPath, listOnly)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}
	if timeoutSec < 0 {
		timeoutSec = cfg.ExecTimeoutSec
	}

	if !listOnly && !iKnow {
		if matched, reason := checkDangerCommand(cmdStr, cfg.ExecExtraDangerPatterns); matched {
			logErr(stderr, fmt.Sprintf("检测到高危命令（%s），拒绝批量执行。\n  确认无误请追加 --i-know", reason))
			return 1
		}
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

	logFile, logPath, err := a.openLog("exec")
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	defer logFile.Close()
	out := io.MultiWriter(stdout, logFile)
	errOut := io.MultiWriter(stderr, logFile)

	logInfo(out, fmt.Sprintf("目标：%s（%d 台）| 并发：%d | 提权：%v", targetPat, len(targets), forks, become))
	fmt.Fprintf(out, "命令：%s\n日志：%s\n", cmdStr, logPath)

	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	results := sshpool.RunBatch(context.Background(), targets, forks, func(ctx context.Context, t sshpool.Target) (sshpool.ExecResult, error) {
		return pool.Exec(ctx, t, cmdStr, sshpool.ExecOpts{
			Become:  become,
			Timeout: time.Duration(timeoutSec) * time.Second,
		})
	})

	failCnt := 0
	for _, r := range results {
		if r.Err != nil {
			failCnt++
			fmt.Fprintf(errOut, "--- %s | FAILED (rc=%d, %s) ---\n", r.Target.Name, r.Value.ExitCode, r.Dur.Round(time.Millisecond))
			if r.Value.Stdout != "" {
				fmt.Fprint(errOut, ensureTrailingNL(r.Value.Stdout))
			}
			if r.Value.Stderr != "" {
				fmt.Fprint(errOut, ensureTrailingNL(r.Value.Stderr))
			} else {
				fmt.Fprintf(errOut, "%v\n", r.Err)
			}
		} else {
			fmt.Fprintf(out, "--- %s | OK (%s) ---\n", r.Target.Name, r.Dur.Round(time.Millisecond))
			if r.Value.Stdout != "" {
				fmt.Fprint(out, ensureTrailingNL(r.Value.Stdout))
			}
			if r.Value.Stderr != "" {
				fmt.Fprint(out, ensureTrailingNL(r.Value.Stderr))
			}
		}
	}
	if failCnt > 0 {
		logErr(errOut, fmt.Sprintf("批量执行完成：%d 成功，%d 失败，日志：%s", len(targets)-failCnt, failCnt, logPath))
		return 1
	}
	logInfo(out, fmt.Sprintf("批量执行完成 ✓（%d 台）", len(targets)))
	return 0
}

func checkDangerCommand(cmd string, extraPatterns []string) (bool, string) {
	if m := builtinDangerRe.FindString(cmd); m != "" {
		return true, "命中内置护栏: " + m
	}
	for _, pat := range extraPatterns {
		re, err := regexp.Compile(pat)
		if err != nil {
			continue
		}
		if re.MatchString(cmd) {
			return true, "命中 70-exec.yml 规则: " + pat
		}
	}
	return false, ""
}

func printCpUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt cp <本地路径> <远端路径> [参数]

参数:
  -g, --group TARGET     目标主机（默认 all）
  -i, --inventory FILE   主机清单路径
  -m, --mode MODE        远端权限，如 0644 / 0755
  -o, --owner USER       远端属主
  -b, --become           sudo 提权（写 /etc 需要）
      --backup           覆盖前在远端留 .bak
  -f, --forks N          并发数
      --list-hosts       只列出目标主机
`)
}

func (a *appContext) cmdCp(args []string, stdout, stderr io.Writer) int {
	targetPat := "all"
	invPath := ""
	src := ""
	dest := ""
	modeStr := ""
	modeSet := false
	owner := ""
	become := false
	backup := false
	backupSet := false
	forks := 0
	listOnly := false

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printCpUsage(stdout)
			return 0
		case "-g", "--group":
			i++
			targetPat = args[i]
		case "-i", "--inventory":
			i++
			invPath = args[i]
		case "-m", "--mode":
			i++
			modeStr = args[i]
			modeSet = true
		case "-o", "--owner":
			i++
			owner = args[i]
		case "-f", "--forks":
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				logErr(stderr, fmt.Sprintf("--forks 必须是正整数：%s", args[i]))
				return 1
			}
			forks = n
		case "-b", "--become":
			become = true
		case "--backup":
			backup = true
			backupSet = true
		case "--list-hosts":
			listOnly = true
		default:
			if strings.HasPrefix(args[i], "-") {
				logErr(stderr, fmt.Sprintf("未知选项：%s", args[i]))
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

	if !listOnly && (src == "" || dest == "") {
		printCpUsage(stdout)
		return 1
	}
	if !listOnly {
		if _, err := os.Stat(src); err != nil {
			logErr(stderr, fmt.Sprintf("本地路径不存在：%s", src))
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
	if !modeSet {
		modeStr = cfg.CpDefaultMode
	}
	if !backupSet {
		backup = cfg.CpBackup
	}

	var fileMode os.FileMode
	if modeStr != "" {
		parsed, err := strconv.ParseUint(modeStr, 8, 32)
		if err != nil {
			logErr(stderr, fmt.Sprintf("非法权限模式 %q: %v", modeStr, err))
			return 1
		}
		fileMode = os.FileMode(parsed)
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

	logInfo(stdout, fmt.Sprintf("分发：%s -> %s:%s（%d 台，并发=%d）", src, targetPat, dest, len(targets), forks))
	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	results := sshpool.RunBatch(context.Background(), targets, forks, func(ctx context.Context, t sshpool.Target) (string, error) {
		return "ok", pool.CopyPath(ctx, t, src, dest, sshpool.CopyOpts{
			Become: become,
			Mode:   fileMode,
			Owner:  owner,
			Backup: backup,
		})
	})

	failCnt := 0
	for _, r := range results {
		if r.Err != nil {
			failCnt++
			logErr(stderr, fmt.Sprintf("%s: %v", r.Target.Name, r.Err))
		} else {
			fmt.Fprintf(stdout, "  [OK] %s (%s)\n", r.Target.Name, r.Dur.Round(time.Millisecond))
		}
	}
	if failCnt > 0 {
		logErr(stderr, fmt.Sprintf("分发未全部成功：%d 成功，%d 失败", len(targets)-failCnt, failCnt))
		return 1
	}
	logInfo(stdout, "分发完成 ✓")
	return 0
}

func printFetchUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt fetch <远端路径> [本地目录] [参数]

参数:
  -g, --group TARGET     目标主机（默认 all）
  -i, --inventory FILE   主机清单路径
  -b, --become           sudo 提权（读 root 文件需要）
  -f, --forks N          并发数
      --flat             所有主机的文件平铺到一层
      --list-hosts       只列出目标主机
`)
}

func (a *appContext) cmdFetch(args []string, stdout, stderr io.Writer) int {
	targetPat := "all"
	invPath := ""
	src := ""
	destDir := ""
	become := false
	flat := false
	flatSet := false
	forks := 0
	listOnly := false

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printFetchUsage(stdout)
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
		case "-b", "--become":
			become = true
		case "--flat":
			flat = true
			flatSet = true
		case "--list-hosts":
			listOnly = true
		default:
			if strings.HasPrefix(args[i], "-") {
				logErr(stderr, fmt.Sprintf("未知选项：%s", args[i]))
				return 1
			}
			if src == "" {
				src = args[i]
			} else if destDir == "" {
				destDir = args[i]
			} else {
				logErr(stderr, fmt.Sprintf("多余参数：%s", args[i]))
				return 1
			}
		}
	}

	if !listOnly && src == "" {
		printFetchUsage(stdout)
		return 1
	}

	cfg, inv, ledger, err := a.loadRuntimeBundle(invPath, listOnly)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}
	if !flatSet {
		flat = cfg.FetchFlat
	}
	if destDir == "" {
		destDir = filepath.Join(a.rootDir, "reports", "fetched", a.runID)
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

	logInfo(stdout, fmt.Sprintf("收集：%s:%s -> %s（%d 台）", targetPat, src, destDir, len(targets)))
	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	base := filepath.Base(src)
	results := sshpool.RunBatch(context.Background(), targets, forks, func(ctx context.Context, t sshpool.Target) (string, error) {
		var dst string
		if flat {
			dst = filepath.Join(destDir, fmt.Sprintf("%s_%s", t.Name, base))
		} else {
			dst = filepath.Join(destDir, t.Name, strings.TrimPrefix(src, "/"))
		}
		return dst, pool.FetchFile(ctx, t, src, dst, sshpool.FetchOpts{Become: become})
	})

	failCnt := 0
	for _, r := range results {
		if r.Err != nil {
			failCnt++
			logErr(stderr, fmt.Sprintf("%s: %v", r.Target.Name, r.Err))
		} else {
			fmt.Fprintf(stdout, "  [OK] %s -> %s (%s)\n", r.Target.Name, r.Value, r.Dur.Round(time.Millisecond))
		}
	}
	if failCnt > 0 {
		logErr(stderr, fmt.Sprintf("收集未全部成功：%d 成功，%d 失败", len(targets)-failCnt, failCnt))
		return 1
	}
	logInfo(stdout, fmt.Sprintf("收集完成 ✓  位置：%s", destDir))
	return 0
}

func (a *appContext) cmdDoctor(args []string, stdout, stderr io.Writer) int {
	invPath := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			fmt.Fprintln(stdout, "用法: kt doctor [-i 清单文件]")
			return 0
		case "-i", "--inventory":
			if i+1 >= len(args) {
				logErr(stderr, "-i 需要参数")
				return 1
			}
			i++
			invPath = args[i]
		default:
			logErr(stderr, fmt.Sprintf("未知选项：%s", args[i]))
			return 1
		}
	}

	if invPath == "" {
		invPath = a.defaultInventory()
	}

	logStep(stdout, fmt.Sprintf("kt v%s (rev %s) 控制机自检", appVersion, gitRev))
	fmt.Fprintln(stdout, "  [OK] 原生单二进制模式（无需 Python / ansible-core / sshpass）")

	failCnt := 0
	cfg, err := config.LoadConfig(a.rootDir)
	if err != nil {
		fmt.Fprintf(stderr, "  [FAIL] group_vars/all/*.yml Schema 校验失败：%v\n", err)
		failCnt++
	} else {
		fmt.Fprintf(stdout, "  [OK] 已加载并校验 %d 份 YAML 配置：%s\n", len(cfg.LoadedFiles), strings.Join(cfg.LoadedFiles, ", "))
	}

	if inv, err := config.LoadInventory(invPath); err != nil {
		fmt.Fprintf(stderr, "  [FAIL] 主机清单 %s：%v\n", invPath, err)
		failCnt++
	} else {
		fmt.Fprintf(stdout, "  [OK] 主机清单 %s（%d 台主机）\n", invPath, len(inv.Hosts))
	}

	vf := a.vaultFile()
	if raw, err := os.ReadFile(vf); err != nil {
		fmt.Fprintf(stderr, "  [WARN] 缺少加密台账 %s（执行 kt init 生成）\n", vf)
	} else if !vault.IsEncrypted(raw) {
		fmt.Fprintf(stderr, "  [FAIL] %s 是明文！请立即执行 kt vault encrypt\n", vf)
		failCnt++
	} else {
		fmt.Fprintf(stdout, "  [OK] 加密台账 %s（$ANSIBLE_VAULT）\n", vf)
		if os.Getenv("KT_VAULT_PASSWORD") != "" || os.Getenv("KT_VAULT_PASS_FILE") != "" || fileExists(filepath.Join(a.rootDir, ".vault_pass")) {
			pw, _ := vault.ResolvePassword(a.rootDir, "")
			if plain, err := vault.Decrypt(raw, pw); err != nil {
				fmt.Fprintf(stderr, "  [FAIL] 台账解密失败：%v\n", err)
				failCnt++
			} else {
				pr := vault.Preflight(plain)
				fmt.Fprintf(stdout, "  [OK] 台账预检：%s\n", strings.ReplaceAll(pr.Message, "\n", " | "))
			}
		}
	}

	if fileExists(filepath.Join(a.rootDir, "bin", "skopeo")) {
		fmt.Fprintln(stdout, "  [OK] skopeo：随包 bin/skopeo")
	} else if p, err := exec.LookPath("skopeo"); err == nil {
		fmt.Fprintf(stdout, "  [OK] skopeo：%s\n", p)
	} else {
		fmt.Fprintln(stdout, "  [INFO] 未检测到 skopeo（仅 images copy/sync 需要）")
	}

	if failCnt > 0 {
		logErr(stderr, fmt.Sprintf("自检发现 %d 项阻塞问题", failCnt))
		return 1
	}
	logInfo(stdout, "自检通过 ✓")
	return 0
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func ensureTrailingNL(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}
