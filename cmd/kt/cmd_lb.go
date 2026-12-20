package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"kt/internal/modules"
	"kt/internal/sshpool"
)

func printLBUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt lb <子命令> [参数]

子命令:
  status    [选项]                         查看 VIP 归属、节点服务状态与 HAProxy 后端健康
  switch    <主机> [选项]                  维护前平滑排空指定节点的 VIP（或 --restore 恢复选举）
  switch    --to <主机> [选项]             将 VIP 平滑切换至指定健康节点
  uninstall [选项]                         安全停止并清理 LB 容器与 systemd unit（默认保留配置）

示例:
  kt lb status
  kt lb status --json
  kt lb switch master1                     # 维护 master1 前切走 VIP
  kt lb switch master1 --restore           # 维护完成后恢复选举（nopreempt 不抢占）
  kt lb switch --to master2 --vip primary  # 指定切主到 master2
  kt lb uninstall --dry-run
  kt lb uninstall --yes                    # 停止并卸载（配置自动备份到 backup/lb/）
  kt lb uninstall --purge --yes            # 连同 /etc/kt-lb 与 sysctl 一并清理
`)
}

func (a *appContext) cmdLB(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printLBUsage(stdout)
		return 1
	}
	switch args[0] {
	case "-h", "--help", "help":
		printLBUsage(stdout)
		return 0
	case "status":
		return a.cmdLBStatus(args[1:], stdout, stderr)
	case "switch":
		return a.cmdLBSwitch(args[1:], stdout, stderr)
	case "uninstall":
		return a.cmdLBUninstall(args[1:], stdout, stderr)
	default:
		logErr(stderr, fmt.Sprintf("未知 lb 子命令：%s（仅支持 status / switch / uninstall）", args[0]))
		return 1
	}
}

func (a *appContext) cmdLBStatus(args []string, stdout, stderr io.Writer) int {
	targetPat := ""
	invPath := ""
	forks := 0
	asJSON := false
	listOnly := false

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			fmt.Fprintln(stdout, "用法: kt lb status [-g TARGET] [-i FILE] [-f N] [--json] [--list-hosts]")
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
		case "--json":
			asJSON = true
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
	if targetPat == "" {
		targetPat = cfg.LBGroup
	}
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}

	hosts, err := inv.MatchHosts(targetPat)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if len(hosts) == 0 {
		logErr(stderr, fmt.Sprintf("目标主机列表为空（-g %s）", targetPat))
		return 1
	}
	if listOnly {
		fmt.Fprintf(stdout, "  hosts (%d):\n", len(hosts))
		for _, h := range hosts {
			fmt.Fprintf(stdout, "    %s\n", h.Name)
		}
		return 0
	}

	targets, err := resolveTargets(inv, ledger, targetPat)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	st, err := modules.RunLBStatus(context.Background(), pool, hosts, targets, cfg, forks)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	if asJSON {
		b, mErr := json.MarshalIndent(st, "", "  ")
		if mErr != nil {
			logErr(stderr, mErr.Error())
			return 1
		}
		fmt.Fprintln(stdout, string(b))
		return 0
	}

	logStep(stdout, fmt.Sprintf("LB 运行状态（组：%s，节点：%d 台）", targetPat, len(hosts)))
	fmt.Fprint(stdout, modules.RenderLBStatusTable(st, isTerminalStdout()))

	for _, v := range st.VIPs {
		if v.State == "SPLIT-BRAIN" {
			logErr(stderr, fmt.Sprintf("检测到 VIP %s (%s) 脑裂，同时落在：%s", v.Name, v.Address, strings.Join(v.Holders, ", ")))
			return 1
		}
	}
	return 0
}

func (a *appContext) cmdLBSwitch(args []string, stdout, stderr io.Writer) int {
	targetPat := ""
	invPath := ""
	forks := 0
	drainHost := ""
	toHost := ""
	restore := false
	vipRef := ""
	timeoutSec := 15
	force := false
	dryRun := false

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			fmt.Fprintln(stdout, "用法: kt lb switch <主机> [--restore] [--vip NAME|IP] [--timeout SEC] [--force] [--dry-run] [-g GROUP] [-i FILE]")
			fmt.Fprintln(stdout, "      kt lb switch --to <主机> [--vip NAME|IP] [--timeout SEC] [--force] [--dry-run] [-g GROUP] [-i FILE]")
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
		case "--to":
			if i+1 >= len(args) {
				logErr(stderr, "--to 需要目标主机名")
				return 1
			}
			i++
			toHost = args[i]
		case "--restore":
			restore = true
		case "--vip":
			if i+1 >= len(args) {
				logErr(stderr, "--vip 需要 VIP 名称或 IP")
				return 1
			}
			i++
			vipRef = args[i]
		case "--timeout":
			if i+1 >= len(args) {
				logErr(stderr, "--timeout 需要秒数")
				return 1
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				logErr(stderr, fmt.Sprintf("--timeout 必须是正整数：%s", args[i]))
				return 1
			}
			timeoutSec = n
		case "--force":
			force = true
		case "--dry-run":
			dryRun = true
		default:
			if strings.HasPrefix(args[i], "-") {
				logErr(stderr, fmt.Sprintf("未知选项：%s", args[i]))
				return 1
			}
			if drainHost == "" {
				drainHost = args[i]
			} else {
				logErr(stderr, fmt.Sprintf("多余参数：%s", args[i]))
				return 1
			}
		}
	}

	if toHost != "" && (drainHost != "" || restore) {
		logErr(stderr, "--to 不能与位置参数 <主机> 或 --restore 同时使用")
		return 1
	}
	if toHost == "" && drainHost == "" {
		logErr(stderr, "请指定要切走 VIP 的主机名，或使用 --to <主机> 指定目标切主节点")
		return 1
	}

	mode := "drain"
	host := drainHost
	if restore {
		mode = "restore"
	} else if toHost != "" {
		mode = "promote"
		host = toHost
	}

	cfg, inv, ledger, err := a.loadRuntimeBundle(invPath, false)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if targetPat == "" {
		targetPat = cfg.LBGroup
	}
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}

	hosts, err := inv.MatchHosts(targetPat)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	targets, err := resolveTargets(inv, ledger, targetPat)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	logStep(stdout, fmt.Sprintf("LB 切换（模式=%s, 主机=%s, VIP=%s）", mode, host, emptyOrAll(vipRef)))
	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	res, err := modules.RunLBSwitch(context.Background(), pool, hosts, targets, cfg, modules.LBSwitchOpts{
		Mode:    mode,
		Host:    host,
		VIPRef:  vipRef,
		Timeout: time.Duration(timeoutSec) * time.Second,
		Force:   force,
		DryRun:  dryRun,
		Forks:   forks,
	})
	if res != nil {
		for _, m := range res.Messages {
			logInfo(stdout, m)
		}
		if res.Status != nil && !dryRun {
			fmt.Fprintln(stdout)
			fmt.Fprint(stdout, modules.RenderLBStatusTable(res.Status, isTerminalStdout()))
		}
	}
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	return 0
}

func (a *appContext) cmdLBUninstall(args []string, stdout, stderr io.Writer) int {
	targetPat := ""
	invPath := ""
	forks := 0
	purge := false
	dryRun := false
	yes := false
	listOnly := false

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			fmt.Fprintln(stdout, "用法: kt lb uninstall [-g TARGET] [-i FILE] [-f N] [--purge] [--dry-run] [--yes] [--list-hosts]")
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
		case "--purge":
			purge = true
		case "--dry-run":
			dryRun = true
		case "--yes":
			yes = true
		case "--list-hosts":
			listOnly = true
		default:
			logErr(stderr, fmt.Sprintf("未知选项：%s", args[i]))
			return 1
		}
	}

	cfg, inv, ledger, err := a.loadRuntimeBundle(invPath, listOnly || dryRun)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if targetPat == "" {
		targetPat = cfg.LBGroup
	}
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}

	hosts, err := inv.MatchHosts(targetPat)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if len(hosts) == 0 {
		logErr(stderr, fmt.Sprintf("目标主机列表为空（-g %s）", targetPat))
		return 1
	}
	if listOnly {
		fmt.Fprintf(stdout, "  hosts (%d):\n", len(hosts))
		for _, h := range hosts {
			fmt.Fprintf(stdout, "    %s\n", h.Name)
		}
		return 0
	}

	if !dryRun && !yes {
		logWarn(stderr, fmt.Sprintf("即将停止并卸载 %d 台节点上的 kt-lb 服务（purge=%v）；确认请追加 --yes", len(hosts), purge))
		return 1
	}

	var targets []sshpool.Target
	if dryRun {
		targets = make([]sshpool.Target, len(hosts))
		for i, h := range hosts {
			targets[i] = sshpool.Target{Name: h.Name, Addr: h.Addr}
		}
	} else {
		targets, err = resolveTargets(inv, ledger, targetPat)
		if err != nil {
			logErr(stderr, err.Error())
			return 1
		}
	}

	logStep(stdout, fmt.Sprintf("卸载 LB（组：%s，主机：%d 台，purge=%v）", targetPat, len(targets), purge))
	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	outs, uErr := modules.RunLBUninstall(context.Background(), pool, targets, cfg, a.rootDir, a.runID, forks, purge, dryRun)
	for _, o := range outs {
		fmt.Fprintf(stdout, "  [OK] %s: %s\n", o.Host, strings.Join(o.Notes, "; "))
	}
	if uErr != nil {
		logErr(stderr, uErr.Error())
		return 1
	}
	if !dryRun {
		logInfo(stdout, fmt.Sprintf("卸载完成 ✓（原配置已备份至 backup/lb/<主机>/%s/）", a.runID))
	}
	return 0
}

func emptyOrAll(s string) string {
	if strings.TrimSpace(s) == "" {
		return "全部"
	}
	return s
}
