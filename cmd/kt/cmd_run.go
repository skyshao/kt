package main

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"kt/internal/plugin"
	"kt/internal/sshpool"
)

func printRunUsage(w io.Writer) {
	fmt.Fprint(w, `用法: kt run --list
      kt run <任务名> [选项]

执行 custom/tasks/*.yml 中定义的自定义批量任务（支持变量、改前备份、高危护栏）。

参数:
  -g, --group TARGET     目标主机（默认读取任务 scope 或 all）
  -i, --inventory FILE   主机清单路径
  -f, --forks N          并发数
  -e, --extra-vars K=V   覆盖变量（可多次传入）
      --dry-run          演练模式
      --diff             显示文件变更差异
      --i-know           允许 shell 步骤执行高危命令
      --list-hosts       只列出目标主机
`)
}

func (a *appContext) cmdRun(args []string, stdout, stderr io.Writer) int {
	taskName := ""
	targetPat := ""
	invPath := ""
	forks := 0
	dryRun := false
	showDiff := false
	iKnow := false
	listTasks := false
	listHosts := false
	var extraVars []string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-h", "--help":
			printRunUsage(stdout)
			return 0
		case "--list":
			listTasks = true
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
		case "-e", "--extra-vars":
			i++
			extraVars = append(extraVars, args[i])
		case "--dry-run":
			dryRun = true
		case "--diff":
			showDiff = true
		case "--i-know":
			iKnow = true
		case "--list-hosts":
			listHosts = true
		default:
			if strings.HasPrefix(args[i], "-") {
				logErr(stderr, fmt.Sprintf("未知选项：%s（kt run -h 查看帮助）", args[i]))
				return 1
			}
			if taskName == "" {
				taskName = args[i]
			} else {
				logErr(stderr, fmt.Sprintf("多余参数：%s", args[i]))
				return 1
			}
		}
	}

	if listTasks {
		tasks, err := plugin.LoadCustomTasks(a.rootDir)
		if err != nil {
			logErr(stderr, err.Error())
			return 1
		}
		if len(tasks) == 0 {
			logInfo(stdout, "custom/tasks/ 下暂无可用自定义任务（可将 *.yml.example 去掉 .example 启用）")
			return 0
		}
		for _, t := range tasks {
			fmt.Fprintf(stdout, "%-20s %s — %s\n", t.Name, t.Title, t.Summary)
		}
		return 0
	}

	if taskName == "" {
		printRunUsage(stdout)
		return 1
	}

	task, err := plugin.FindCustomTask(a.rootDir, taskName)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	if targetPat == "" {
		if task.Scope != "" {
			targetPat = task.Scope
		} else {
			targetPat = "all"
		}
	}

	cfg, inv, ledger, err := a.loadRuntimeBundle(invPath, listHosts)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
	}
	overrides, err := applyExtraVarsToConfig(cfg, extraVars)
	if err != nil {
		logErr(stderr, err.Error())
		return 1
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
	if listHosts {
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

	logStep(stdout, fmt.Sprintf("运行自定义任务：%s（%s）| 目标：%s (%d 台)", task.Name, task.Title, targetPat, len(targets)))
	pool := sshpool.NewPool(10 * time.Second)
	defer pool.Close()

	dangerFn := func(cmd string) (bool, string) {
		return checkDangerCommand(cmd, cfg.ExecExtraDangerPatterns)
	}
	outs, runErr := plugin.RunCustomTask(context.Background(), pool, hosts, targets, cfg, *task, a.rootDir, a.runID, overrides, forks, dryRun, showDiff, iKnow, dangerFn)
	for _, o := range outs {
		fmt.Fprintf(stdout, "--- %s (changed=%v) ---\n", o.Host, o.Changed)
		for _, l := range o.Logs {
			fmt.Fprintln(stdout, "  "+l)
		}
		for _, d := range o.Diffs {
			fmt.Fprint(stdout, d)
		}
	}
	if runErr != nil {
		logErr(stderr, runErr.Error())
		return 1
	}
	logInfo(stdout, "自定义任务执行完成 ✓")
	return 0
}
