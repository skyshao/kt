package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func hygieneRepoRoot() string {
	return filepath.Join("..", "..")
}

func TestHygieneNoLegacyAnsibleFiles(t *testing.T) {
	root := hygieneRepoRoot()
	legacy := []string{
		"lib",
		"roles",
		"modules",
		"play-disk.yml",
		"play-report.yml",
	}
	for _, rel := range legacy {
		p := filepath.Join(root, rel)
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("遗留旧版 Ansible/Python 路径仍存在：%s (err=%v)", rel, err)
		}
	}
}

func TestHygieneLocalHTTPProbesBypassProxy(t *testing.T) {
	root := hygieneRepoRoot()
	patterns := []string{
		filepath.Join(root, "internal", "modules", "scripts", "*.sh"),
		filepath.Join(root, "internal", "modules", "*.go"),
		filepath.Join(root, "internal", "transfer", "*.go"),
	}
	curlCallRe := regexp.MustCompile(`\bcurl\s+-`)
	wgetCallRe := regexp.MustCompile(`\bwget\s+-`)

	var checked int
	for _, pat := range patterns {
		matches, err := filepath.Glob(pat)
		if err != nil {
			t.Fatalf("glob %s failed: %v", pat, err)
		}
		for _, path := range matches {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			checked++
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s failed: %v", path, err)
			}
			lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
			for i, raw := range lines {
				trim := strings.TrimSpace(raw)
				if trim == "" || strings.HasPrefix(trim, "#") || strings.HasPrefix(trim, "//") {
					continue
				}
				if curlCallRe.MatchString(trim) && !strings.Contains(trim, "--noproxy") {
					t.Errorf("%s:%d: curl 调用缺少 --noproxy 绕过代理：%s", path, i+1, trim)
				}
				if wgetCallRe.MatchString(trim) && !strings.Contains(trim, "http_proxy=") && !strings.Contains(trim, "--no-proxy") {
					t.Errorf("%s:%d: wget 调用缺少清空代理 env 或 --no-proxy：%s", path, i+1, trim)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("未扫描到任何脚本或 Go 源文件")
	}
}

func TestHygieneShellScriptsUseLF(t *testing.T) {
	root := hygieneRepoRoot()
	files := []string{
		filepath.Join(root, "kt"),
		filepath.Join(root, "Makefile"),
	}
	for _, pat := range []string{
		filepath.Join(root, "scripts", "*.sh"),
		filepath.Join(root, "internal", "modules", "scripts", "*.sh"),
	} {
		matches, err := filepath.Glob(pat)
		if err != nil {
			t.Fatalf("glob %s failed: %v", pat, err)
		}
		files = append(files, matches...)
	}
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s failed: %v", path, err)
		}
		if bytes.Contains(data, []byte("\r\n")) {
			t.Errorf("%s 含 CRLF 行尾，必须保持 LF", path)
		}
	}
}

func TestHygieneLBManagedResourcesConsistency(t *testing.T) {
	root := hygieneRepoRoot()
	renderPath := filepath.Join(root, "internal", "modules", "lb_render.go")
	probePath := filepath.Join(root, "internal", "modules", "scripts", "lb_probe.sh")

	renderBytes, err := os.ReadFile(renderPath)
	if err != nil {
		t.Fatalf("read %s failed: %v", renderPath, err)
	}
	probeBytes, err := os.ReadFile(probePath)
	if err != nil {
		t.Fatalf("read %s failed: %v", probePath, err)
	}
	renderSrc := string(renderBytes)
	probeSrc := string(probeBytes)

	for _, constName := range []string{"lbHAProxyUnitName", "lbKeepalivedUnitName"} {
		re := regexp.MustCompile(constName + `\s*=\s*"([^"]+)"`)
		m := re.FindStringSubmatch(renderSrc)
		if len(m) != 2 {
			t.Fatalf("在 %s 中未提取到常量 %s", renderPath, constName)
		}
		if !strings.Contains(probeSrc, m[1]) {
			t.Errorf("%s 未引用 %s 对应的 systemd unit：%s", probePath, constName, m[1])
		}
	}
	if !strings.Contains(probeSrc, "/etc/kt-lb") {
		t.Errorf("%s 缺少默认 LB 受管目录 /etc/kt-lb", probePath)
	}
}

func TestHygieneCtrV2Compatibility(t *testing.T) {
	root := hygieneRepoRoot()
	for _, rel := range []string{
		filepath.Join("internal", "modules", "lb_render.go"),
		filepath.Join("internal", "modules", "apply_lb.go"),
	} {
		p := filepath.Join(root, rel)
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s failed: %v", p, err)
		}
		if bytes.Contains(data, []byte("--rlimit-nofile")) {
			t.Errorf("%s 包含不兼容 containerd 2.x 的 ctr 参数 --rlimit-nofile（应改用 --cap-add CAP_SYS_RESOURCE + systemd LimitNOFILE）", rel)
		}
		if rel == filepath.Join("internal", "modules", "lb_render.go") && !bytes.Contains(data, []byte("--cap-add CAP_SYS_RESOURCE")) {
			t.Errorf("%s 缺少 --cap-add CAP_SYS_RESOURCE（containerd 2.x 下 HAProxy 需该能力提升 FD limit）", rel)
		}
	}
}

func TestHygieneOfflineNTPConventions(t *testing.T) {
	root := hygieneRepoRoot()
	applyPath := filepath.Join(root, "internal", "modules", "apply_time.go")
	probePath := filepath.Join(root, "internal", "modules", "scripts", "time_probe.sh")

	applyBytes, err := os.ReadFile(applyPath)
	if err != nil {
		t.Fatalf("read %s failed: %v", applyPath, err)
	}
	probeBytes, err := os.ReadFile(probePath)
	if err != nil {
		t.Fatalf("read %s failed: %v", probePath, err)
	}

	applySrc := string(applyBytes)
	for _, want := range []string{"minpoll 4 maxpoll 6", "chronyc burst"} {
		if !strings.Contains(applySrc, want) {
			t.Errorf("%s 缺少离线 NTP 收敛配置：%s", applyPath, want)
		}
	}

	probeSrc := string(probeBytes)
	for _, want := range []string{"chronyc -n -c tracking", "chrony_leap"} {
		if !strings.Contains(probeSrc, want) {
			t.Errorf("%s 缺少机读 NTP 校验字段：%s", probePath, want)
		}
	}
}

func TestHygieneCLISubcommandAndHelpSymmetry(t *testing.T) {
	root := hygieneRepoRoot()
	mainPath := filepath.Join(root, "cmd", "kt", "main.go")
	readmePath := filepath.Join(root, "README.md")

	mainBytes, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatalf("read %s failed: %v", mainPath, err)
	}
	src := string(mainBytes)

	idx := strings.Index(src, "switch sub {")
	if idx < 0 {
		t.Fatalf("在 %s 中未找到 switch sub {", mainPath)
	}
	block := src[idx:]
	if defIdx := strings.Index(block, "default:"); defIdx > 0 {
		block = block[:defIdx]
	}

	var helpBuf bytes.Buffer
	printMainHelp(&helpBuf)
	helpText := helpBuf.String()

	skip := map[string]bool{
		"-h": true, "--help": true, "help": true,
		"-v": true, "--version": true, "version": true,
	}
	caseRe := regexp.MustCompile(`(?m)^\s*case\s+([^\n:]+):`)
	litRe := regexp.MustCompile(`"([^"]+)"`)

	var count int
	for _, cm := range caseRe.FindAllStringSubmatch(block, -1) {
		for _, lm := range litRe.FindAllStringSubmatch(cm[1], -1) {
			cmd := lm[1]
			if skip[cmd] {
				continue
			}
			count++
			if !strings.Contains(helpText, cmd) {
				t.Errorf("顶层子命令 %q 未出现在 printMainHelp 输出中", cmd)
			}
		}
	}
	if count == 0 {
		t.Fatalf("在 %s 的 switch sub 中未解析到任何子命令", mainPath)
	}

	readmeBytes, err := os.ReadFile(readmePath)
	if err != nil {
		t.Fatalf("read %s failed: %v", readmePath, err)
	}
	readme := string(readmeBytes)
	for _, mod := range []string{"time", "runtime", "ports", "lb"} {
		if !strings.Contains(readme, "`"+mod+"`") {
			t.Errorf("README.md 未记录核心模块 `%s`", mod)
		}
	}
}

func TestHygieneGitignoreGuards(t *testing.T) {
	root := hygieneRepoRoot()
	giPath := filepath.Join(root, ".gitignore")
	data, err := os.ReadFile(giPath)
	if err != nil {
		t.Fatalf("read %s failed: %v", giPath, err)
	}
	present := make(map[string]bool)
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		present[strings.TrimSpace(line)] = true
	}
	required := []string{
		"inventory/hosts.yml",
		"group_vars/all/vault.yml",
		"backup/*",
		"reports/*",
		"logs/*",
		"!dist/kt-linux-*",
		"!dist/SHA256SUMS.txt",
	}
	for _, rule := range required {
		if !present[rule] {
			t.Errorf(".gitignore 缺少关键保护规则：%s", rule)
		}
	}
}
