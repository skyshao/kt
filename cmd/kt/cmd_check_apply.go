package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
	"gopkg.in/yaml.v3"
	"kt/internal/config"
	"kt/internal/modules"
	"kt/internal/plugin"
	"kt/internal/sshpool"
)

func printListUsage(w io.Writer) {
	fmt.Fprintln(w, "用法: kt list [--long]")
}

func (a *appContext) cmdList(args []string, stdout, stderr io.Writer) int {
	longMode := false
	for _, arg := range args {
		switch arg {
		case "-h", "--help":
			printListUsage(stdout)
			return 0
		case "--long":
			longMode = true
		default:
			logErr(stderr, fmt.Sprintf("未知选项：%s", arg))
			return 1
		}
	}

	metas, _, err := a.collectModuleMetas()
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	for _, m := range metas {
		if !longMode {
			flags := []string{}
			if m.Check {
				flags = append(flags, "check")
			}
			if m.Apply {
				flags = append(flags, "apply")
			}
			tag := ""
			if m.Custom {
				tag = " [custom]"
			}
			fmt.Fprintf(stdout, "%-16s (%s)  %s%s\n", m.Name, strings.Join(flags, "/"), m.Title, tag)
		} else {
			fmt.Fprintf(stdout, "%-16s [%s] default=%v check=%v apply=%v — %s\n",
				m.Name, m.Title, m.Default, m.Check, m.Apply, m.Summary)
		}
	}
	return 0
}

func (a *appContext) collectModuleMetas() ([]modules.ModuleMeta, []plugin.CustomCheck, error) {
	metas := modules.BuiltinModules()
	customChecks, err := plugin.LoadCustomChecks(a.rootDir)
	if err != nil {
		return nil, nil, err
	}
	for _, cc := range customChecks {
		metas = append(metas, modules.ModuleMeta{
			Name:    cc.Name,
			Title:   cc.Title,
			Summary: cc.Summary,
			Check:   true,
			Apply:   false,
			Default: cc.IsDefault(),
			Risk:    "low",
			Custom:  true,
		})
	}
	return metas, customChecks, nil
}

func printCheckUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt check [模块1,模块2] [选项]

参数:
  -g, --group TARGET     目标主机（默认 all）
  -i, --inventory FILE   主机清单路径
  -f, --forks N          并发数
      --strict           存在阻塞项 (fail) 时返回非 0 退出码
      --no-report        不写 reports/ 报告文件与终端概览
      --list-hosts       只列出匹配的目标主机
`)
}

func (a *appContext) cmdCheck(args []string, stdout, stderr io.Writer) int {
	targetPat := "all"
	groupExplicit := false
	invPath := ""
	forks := 0
	strict := false
	strictSet := false
	noReport := false
	listOnly := false
	var modTokens []string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printCheckUsage(stdout)
			return 0
		case "-g", "--group":
			i++
			if i >= len(args) {
				logErr(stderr, "-g 需要参数")
				return 1
			}
			targetPat = args[i]
			groupExplicit = true
		case "-i", "--inventory":
			i++
			if i >= len(args) {
				logErr(stderr, "-i 需要参数")
				return 1
			}
			invPath = args[i]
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
		case "--strict":
			strict = true
			strictSet = true
		case "--no-report":
			noReport = true
		case "--list-hosts":
			listOnly = true
		default:
			if strings.HasPrefix(args[i], "-") {
				logErr(stderr, fmt.Sprintf("未知选项：%s（kt check -h 查看帮助）", args[i]))
				return 1
			}
			for _, part := range strings.Split(args[i], ",") {
				if p := strings.TrimSpace(part); p != "" {
					modTokens = append(modTokens, p)
				}
			}
		}
	}

	metas, customChecks, err := a.collectModuleMetas()
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	selected, modTitles, err := resolveCheckModules(metas, modTokens)
	if err != nil {
		logErr(stderr, err.Error())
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
	if !strictSet {
		strict = cfg.PrepStrict
	}
	if !groupExplicit && len(selected) == 1 && selected[0] == "lb" {
		targetPat = cfg.LBGroup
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

	customSpecs := make([]modules.CustomProbeSpec, 0, len(customChecks))
	for _, cc := range customChecks {
		sp, spErr := plugin.ToProbeSpec(cc, a.rootDir, cfg)
		if spErr != nil {
			logErr(stderr, spErr.Error())
			return 1
		}
		customSpecs = append(customSpecs, sp)
	}

	logStep(stdout, fmt.Sprintf("模式：check    模块：%s    主机：%d 台", strings.Join(selected, ","), len(targets)))
	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	reports, err := modules.RunCheck(context.Background(), pool, hosts, targets, inv, cfg, ledger, a.rootDir, selected, customSpecs, forks)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}

	hostErrs := 0
	for _, r := range reports {
		if r.Err != nil {
			hostErrs++
			logErr(stderr, r.Err.Error())
		}
	}

	var failCount int
	if !noReport {
		mdPath, _, fails, _, repErr := modules.WriteReport(a.rootDir, a.runID, "check", cfg.ReportTitle, reports, modTitles)
		if repErr != nil {
			logErr(stderr, fmt.Sprintf("生成报告失败：%v", repErr))
			return 1
		}
		failCount = fails
		relMD := filepath.ToSlash(filepath.Join("reports", filepath.Base(mdPath)))
		logStep(stdout, "结果概览")
		fmt.Fprint(stdout, modules.RenderOverview(reports, relMD, isTerminalStdout()))
	} else {
		for _, r := range reports {
			for _, f := range r.Findings {
				if f.Level == "fail" {
					failCount++
					fmt.Fprintf(stderr, "  ✗ %s [%s]: %s — %s\n", r.Name, f.Module, f.Item, f.Detail)
				}
			}
		}
	}

	if hostErrs > 0 {
		return 1
	}
	if strict && failCount > 0 {
		logErr(stderr, fmt.Sprintf("--strict 门禁未通过：存在 %d 项阻塞", failCount))
		return 1
	}
	logInfo(stdout, "check 完成 ✓")
	return 0
}

func resolveCheckModules(metas []modules.ModuleMeta, requested []string) ([]string, map[string]string, error) {
	byName := make(map[string]modules.ModuleMeta, len(metas))
	titles := make(map[string]string, len(metas))
	for _, m := range metas {
		byName[m.Name] = m
		titles[m.Name] = m.Title
	}
	if len(requested) == 0 {
		var out []string
		for _, m := range metas {
			if m.Check && m.Default {
				out = append(out, m.Name)
			}
		}
		return out, titles, nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, r := range requested {
		m, ok := byName[r]
		if !ok || !m.Check {
			return nil, nil, fmt.Errorf("未知检查模块：%s（用 kt list 查看）", r)
		}
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out, titles, nil
}

func printApplyUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt apply <模块1,模块2> [选项]

支持 apply 的模块: time, runtime, lb

参数:
  -g, --group TARGET     目标主机（默认 all）
  -i, --inventory FILE   主机清单路径
  -f, --forks N          并发数
  -e, --extra-vars K=V   临时覆盖 YAML 变量（可多次传入）
      --dry-run          演练模式：只输出差异与计划，不写盘
      --diff             输出变更前后差异
      --no-report        不写报告
      --list-hosts       只列出匹配的目标主机
`)
}

func (a *appContext) cmdApply(args []string, stdout, stderr io.Writer) int {
	targetPat := "all"
	groupExplicit := false
	invPath := ""
	forks := 0
	dryRun := false
	showDiff := false
	noReport := false
	listOnly := false
	var extraVars []string
	var modTokens []string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printApplyUsage(stdout)
			return 0
		case "-g", "--group":
			i++
			targetPat = args[i]
			groupExplicit = true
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
		case "-e", "--extra-vars":
			i++
			if i >= len(args) {
				logErr(stderr, "-e 需要 k=v 参数")
				return 1
			}
			extraVars = append(extraVars, args[i])
		case "--dry-run":
			dryRun = true
		case "--diff":
			showDiff = true
		case "--no-report":
			noReport = true
		case "--list-hosts":
			listOnly = true
		default:
			if strings.HasPrefix(args[i], "-") {
				logErr(stderr, fmt.Sprintf("未知选项：%s（kt apply -h 查看帮助）", args[i]))
				return 1
			}
			for _, part := range strings.Split(args[i], ",") {
				if p := strings.TrimSpace(part); p != "" {
					modTokens = append(modTokens, p)
				}
			}
		}
	}

	if len(modTokens) == 0 {
		logErr(stderr, "apply 需要指定模块，例如：kt apply time 或 kt apply time,runtime")
		return 1
	}

	for _, m := range modTokens {
		if m != "time" && m != "runtime" && m != "lb" {
			logErr(stderr, fmt.Sprintf("模块 %s 不支持 apply（请用 kt check %s 或 kt run）", m, m))
			return 1
		}
	}

	cfg, inv, ledger, err := a.loadRuntimeBundle(invPath, listOnly)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if _, err := applyExtraVarsToConfig(cfg, extraVars); err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}
	if !groupExplicit && len(modTokens) == 1 && modTokens[0] == "lb" {
		targetPat = cfg.LBGroup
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

	logStep(stdout, fmt.Sprintf("模式：apply    模块：%s    主机：%d 台", strings.Join(modTokens, ","), len(targets)))
	if dryRun {
		logWarn(stderr, "演练模式：只检查与计算差异，不落盘")
	}

	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	reportMap := make(map[string]*modules.HostReport, len(hosts))
	for _, h := range hosts {
		reportMap[h.Name] = &modules.HostReport{Name: h.Name, Addr: h.Addr}
	}

	for _, mod := range modTokens {
		var outs []modules.ApplyHostOutcome
		var applyErr error
		switch mod {
		case "time":
			outs, applyErr = modules.RunApplyTime(context.Background(), pool, hosts, targets, inv, cfg, a.rootDir, a.runID, forks, dryRun, showDiff)
		case "runtime":
			outs, applyErr = modules.RunApplyRuntime(context.Background(), pool, hosts, targets, cfg, ledger, a.rootDir, a.runID, forks, dryRun, showDiff)
		case "lb":
			outs, applyErr = modules.RunApplyLB(context.Background(), pool, hosts, targets, inv, cfg, a.rootDir, a.runID, forks, dryRun, showDiff)
		}

		for _, o := range outs {
			status := "UNCHANGED"
			if o.Changed {
				status = "CHANGED"
			}
			noteStr := strings.Join(o.Notes, "; ")
			if noteStr != "" {
				fmt.Fprintf(stdout, "  [%s] %s (%s): %s\n", status, o.Host, mod, noteStr)
			} else {
				fmt.Fprintf(stdout, "  [%s] %s (%s)\n", status, o.Host, mod)
			}
			for _, d := range o.Diffs {
				fmt.Fprint(stdout, d)
			}
			if hr, ok := reportMap[o.Host]; ok {
				hr.Findings = append(hr.Findings, o.Report.Findings...)
				if mod == "time" {
					hr.TimeInfo = o.Report.TimeInfo
				}
				if mod == "runtime" {
					hr.RuntimeInfo = o.Report.RuntimeInfo
				}
				if mod == "lb" {
					hr.LBInfo = o.Report.LBInfo
				}
			}
		}
		if applyErr != nil {
			logErr(stderr, applyErr.Error())
			return 1
		}
	}

	if !noReport && !dryRun {
		allReps := make([]modules.HostReport, 0, len(hosts))
		for _, h := range hosts {
			allReps = append(allReps, *reportMap[h.Name])
		}
		_, _, _, _, _ = modules.WriteReport(a.rootDir, a.runID, "apply", cfg.ReportTitle, allReps, map[string]string{
			"time": "时区与时间同步", "runtime": "容器运行时", "lb": "高可用负载均衡",
		})
	}

	logInfo(stdout, "apply 完成 ✓")
	if !dryRun {
		fmt.Fprintf(stdout, "  备份目录：backup/<服务>/<主机>/%s/（还原用 kt backup restore）\n", a.runID)
	}
	return 0
}

func applyExtraVarsToConfig(cfg *config.Config, extraVars []string) (map[string]any, error) {
	overrides := make(map[string]any)
	for _, kv := range extraVars {
		parts := strings.SplitN(kv, "=", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
			return nil, fmt.Errorf("-e 参数格式错误（期望 key=value）：%s", kv)
		}
		k := strings.TrimSpace(parts[0])
		var parsed any
		if err := yaml.Unmarshal([]byte(parts[1]), &parsed); err != nil {
			parsed = parts[1]
		}
		overrides[k] = parsed
		cfg.Raw[k] = parsed
	}
	if len(overrides) > 0 {
		rawBytes, err := yaml.Marshal(overrides)
		if err == nil {
			if err := yaml.Unmarshal(rawBytes, cfg); err != nil {
				return nil, err
			}
			if err := cfg.Validate(); err != nil {
				return nil, err
			}
		}
	}
	return overrides, nil
}

func isTerminalStdout() bool {
	return term.IsTerminal(int(os.Stdout.Fd()))
}
