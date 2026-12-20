package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const appVersion = "0.4.0"

var gitRev = "dev"

type appContext struct {
	rootDir string
	runID   string
}

func newAppContext() *appContext {
	root := resolveRootDir()
	runID := os.Getenv("KT_RUN_ID")
	if runID == "" {
		runID = time.Now().Format("20060102-150405")
	}
	return &appContext{
		rootDir: root,
		runID:   runID,
	}
}

func resolveRootDir() string {
	if env := os.Getenv("KT_ROOT"); env != "" {
		if abs, err := filepath.Abs(env); err == nil {
			return abs
		}
		return env
	}
	cwd, err := os.Getwd()
	if err == nil && hasProjectMarkers(cwd) {
		return cwd
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		if hasProjectMarkers(dir) {
			return dir
		}
		parent := filepath.Dir(dir)
		if hasProjectMarkers(parent) {
			return parent
		}
	}
	if cwd != "" {
		return cwd
	}
	return "."
}

func hasProjectMarkers(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "group_vars", "all")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, "inventory")); err == nil {
		return true
	}
	return false
}

func (a *appContext) vaultFile() string {
	return filepath.Join(a.rootDir, "group_vars", "all", "vault.yml")
}

func (a *appContext) vaultExample() string {
	return filepath.Join(a.rootDir, "group_vars", "all", "vault.yml.example")
}

func (a *appContext) defaultInventory() string {
	if p := os.Getenv("KT_INVENTORY"); p != "" {
		return p
	}
	return filepath.Join(a.rootDir, "inventory", "hosts.yml")
}

func (a *appContext) prepareDirs() {
	for _, d := range []string{"logs", "reports", "backup"} {
		_ = os.MkdirAll(filepath.Join(a.rootDir, d), 0755)
	}
}

func (a *appContext) openLog(prefix string) (*os.File, string, error) {
	a.prepareDirs()
	logPath := filepath.Join(a.rootDir, "logs", fmt.Sprintf("%s-%s.log", prefix, a.runID))
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, "", err
	}
	return f, logPath, nil
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	app := newAppContext()
	if len(args) == 0 {
		printMainHelp(stdout)
		return 0
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "-h", "--help", "help":
		if len(rest) > 0 {
			return printSubHelp(rest[0], stdout, stderr)
		}
		printMainHelp(stdout)
		return 0
	case "-v", "--version", "version":
		fmt.Fprintf(stdout, "kt v%s (rev %s)\n", appVersion, gitRev)
		return 0
	case "init":
		return app.cmdInit(rest, stdout, stderr)
	case "list":
		return app.cmdList(rest, stdout, stderr)
	case "check":
		return app.cmdCheck(rest, stdout, stderr)
	case "apply":
		return app.cmdApply(rest, stdout, stderr)
	case "lb":
		return app.cmdLB(rest, stdout, stderr)
	case "disk":
		return app.cmdDisk(rest, stdout, stderr)
	case "backup":
		return app.cmdBackup(rest, stdout, stderr)
	case "run":
		return app.cmdRun(rest, stdout, stderr)
	case "sync":
		return app.cmdSync(rest, stdout, stderr)
	case "images":
		return app.cmdImages(rest, stdout, stderr)
	case "vault":
		return app.cmdVault(rest, stdout, stderr)
	case "ping":
		return app.cmdPing(rest, stdout, stderr)
	case "exec":
		return app.cmdExec(rest, stdout, stderr)
	case "cp":
		return app.cmdCp(rest, stdout, stderr)
	case "fetch":
		return app.cmdFetch(rest, stdout, stderr)
	case "doctor":
		return app.cmdDoctor(rest, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "[ERROR] 未知命令：%s（用 ./kt -h 查看帮助）\n", sub)
		return 1
	}
}

func printMainHelp(w io.Writer) {
	fmt.Fprintf(w, `kt v%s (rev %s) — 原生单二进制运维与交付引擎

用法: kt <子命令> [参数]

可用子命令:
  init       初始化主机清单与加密登录台账（vault.yml）
  list       列出内置与自定义检查/配置模块
  check      只读检查并生成报告与终端概览（支持 custom/checks/*.yml）
  apply      按需落盘配置并自动备份（time / runtime / lb）
  lb         高可用负载均衡运维（status / switch / uninstall）
  disk       磁盘盘点与安全初始化（ls / init）
  backup     备份查看与一键回滚（list / show / restore）
  run        执行 custom/tasks/*.yml 自定义批量任务
  sync       自适应批量目录同步（tree/p2p 树形扩散 + 自动降级 stream/hub）
  images     镜像管理（copy 默认多架构与清单并发 / load 临时 OCI Registry 直拉 + tar 降级）
  vault      加密登录台账管理（init / edit / view / status / check / rekey / encrypt / decrypt）
  ping       验证到目标节点的 SSH 登录连通性
  exec       批量执行远程命令（原生并发 SSH + 高危命令护栏）
  cp         批量分发文件/目录到目标节点
  fetch      批量从目标节点收集文件
  doctor     控制机配置、台账与环境自检
  version    输出版本信息

常用选项:
  -g, --group TARGET     目标主机模式（all / 组名 / 主机名 / 'all:!node2' / 'k8s_worker:&node*'）
  -i, --inventory FILE   指定主机清单（默认 inventory/hosts.yml）
  -f, --forks N          并发数（默认读取 group_vars/all/70-exec.yml）
  -h, --help             查看帮助
`, appVersion, gitRev)
}

func printSubHelp(sub string, stdout, stderr io.Writer) int {
	switch strings.ToLower(sub) {
	case "vault":
		printVaultUsage(stdout)
		return 0
	case "list":
		printListUsage(stdout)
		return 0
	case "check":
		printCheckUsage(stdout)
		return 0
	case "apply":
		printApplyUsage(stdout)
		return 0
	case "lb":
		printLBUsage(stdout)
		return 0
	case "disk":
		printDiskUsage(stdout)
		return 0
	case "backup":
		printBackupUsage(stdout)
		return 0
	case "run":
		printRunUsage(stdout)
		return 0
	case "sync":
		printSyncUsage(stdout)
		return 0
	case "images":
		printImagesUsage(stdout)
		return 0
	case "ping":
		printPingUsage(stdout)
		return 0
	case "exec":
		printExecUsage(stdout)
		return 0
	case "cp":
		printCpUsage(stdout)
		return 0
	case "fetch":
		printFetchUsage(stdout)
		return 0
	case "doctor":
		fmt.Fprintln(stdout, "用法: kt doctor [-i 清单文件]")
		return 0
	case "init":
		fmt.Fprintln(stdout, "用法: kt init")
		return 0
	default:
		fmt.Fprintf(stderr, "[ERROR] 未知帮助主题：%s\n", sub)
		return 1
	}
}

func logStep(w io.Writer, msg string) { fmt.Fprintf(w, "==> %s\n", msg) }
func logInfo(w io.Writer, msg string) { fmt.Fprintf(w, "[INFO ] %s\n", msg) }
func logWarn(w io.Writer, msg string) { fmt.Fprintf(w, "[WARN ] %s\n", msg) }
func logErr(w io.Writer, msg string)  { fmt.Fprintf(w, "[ERROR] %s\n", msg) }
