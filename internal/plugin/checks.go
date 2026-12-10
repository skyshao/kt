// Package plugin loads and executes user-defined YAML checks (custom/checks/*.yml)
// and batch tasks (custom/tasks/*.yml) on top of kt's native SSH/tx engine.
package plugin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
	"kt/internal/config"
	"kt/internal/modules"
)

// CustomProbe defines how a custom check collects data on target hosts.
type CustomProbe struct {
	Cmd    string `yaml:"cmd"`
	Script string `yaml:"script"`
	Format string `yaml:"format"` // kv (default) | json
}

// CheckRule defines one assertion against collected probe data.
type CheckRule struct {
	Item       string `yaml:"item"`
	Field      string `yaml:"field"`
	Op         string `yaml:"op"`
	Expect     string `yaml:"expect"`
	OKLevel    string `yaml:"ok_level"`
	FailLevel  string `yaml:"fail_level"`
	DetailOK   string `yaml:"detail_ok"`
	DetailFail string `yaml:"detail_fail"`
}

// CustomCheck models one custom/checks/<name>.yml file.
type CustomCheck struct {
	Name      string         `yaml:"name"`
	Title     string         `yaml:"title"`
	Summary   string         `yaml:"summary"`
	Default   *bool          `yaml:"default"`
	Scope     string         `yaml:"scope"`
	VarsFile  string         `yaml:"vars_file"`
	Probe     CustomProbe    `yaml:"probe"`
	Rules     []CheckRule    `yaml:"rules"`
	Vars      map[string]any `yaml:"-"`
	Source    string         `yaml:"-"`
}

var validOps = map[string]bool{
	"eq": true, "ne": true, "gt": true, "lt": true, "ge": true, "le": true,
	"contains": true, "not_contains": true, "regex": true,
	"semver_ge": true, "exists": true, "empty": true,
}

// IsDefault reports whether this custom check runs in bare `./kt check`.
func (c CustomCheck) IsDefault() bool {
	if c.Default == nil {
		return true
	}
	return *c.Default
}

// LoadCustomChecks scans <root>/custom/checks/*.yml (ignoring *.example and *.bak).
func LoadCustomChecks(rootDir string) ([]CustomCheck, error) {
	dir := filepath.Join(rootDir, "custom", "checks")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.HasSuffix(n, ".example") || strings.HasSuffix(n, ".bak") {
			continue
		}
		if strings.HasSuffix(n, ".yml") || strings.HasSuffix(n, ".yaml") {
			files = append(files, n)
		}
	}
	sort.Strings(files)

	var out []CustomCheck
	for _, fn := range files {
		full := filepath.Join(dir, fn)
		b, err := os.ReadFile(full)
		if err != nil {
			return nil, fmt.Errorf("读取自定义检查 %s 失败: %w", full, err)
		}
		var cc CustomCheck
		if err := yaml.Unmarshal(b, &cc); err != nil {
			return nil, fmt.Errorf("解析自定义检查 %s 失败: %w", full, err)
		}
		if cc.Name == "" {
			cc.Name = strings.TrimSuffix(strings.TrimSuffix(fn, ".yml"), ".yaml")
		}
		if cc.Title == "" {
			cc.Title = cc.Name
		}
		if cc.Scope == "" {
			cc.Scope = "all"
		}
		if cc.Probe.Format == "" {
			cc.Probe.Format = "kv"
		}
		if cc.Probe.Cmd == "" && cc.Probe.Script == "" {
			return nil, fmt.Errorf("%s: probe.cmd 与 probe.script 不能同时为空", full)
		}
		if cc.Probe.Format != "kv" && cc.Probe.Format != "json" {
			return nil, fmt.Errorf("%s: probe.format=%q 无效（仅支持 kv / json）", full, cc.Probe.Format)
		}
		for i, r := range cc.Rules {
			if !validOps[r.Op] {
				return nil, fmt.Errorf("%s: rules[%d].op=%q 无效", full, i, r.Op)
			}
		}
		if cc.VarsFile != "" {
			vars, vErr := loadVarsFile(rootDir, cc.VarsFile)
			if vErr != nil {
				return nil, fmt.Errorf("%s: 加载 vars_file %s 失败: %w", full, cc.VarsFile, vErr)
			}
			cc.Vars = vars
		}
		cc.Source = full
		out = append(out, cc)
	}
	return out, nil
}

// ToProbeSpec adapts a CustomCheck into modules.CustomProbeSpec for single-SSH merged probing.
func ToProbeSpec(cc CustomCheck, rootDir string, cfg *config.Config) (modules.CustomProbeSpec, error) {
	cmd := cc.Probe.Cmd
	if cmd == "" && cc.Probe.Script != "" {
		sp := cc.Probe.Script
		if !filepath.IsAbs(sp) {
			sp = filepath.Join(rootDir, filepath.FromSlash(sp))
		}
		b, err := os.ReadFile(sp)
		if err != nil {
			return modules.CustomProbeSpec{}, fmt.Errorf("读取自定义探针脚本 %s 失败: %w", sp, err)
		}
		cmd = string(b)
	}

	mergedVars := make(map[string]any)
	if cfg != nil {
		for k, v := range cfg.Raw {
			mergedVars[k] = v
		}
	}
	for k, v := range cc.Vars {
		mergedVars[k] = v
	}

	return modules.CustomProbeSpec{
		Name:  cc.Name,
		Title: cc.Title,
		MatchHost: func(h config.Host) bool {
			return MatchesScope(h, cc.Scope)
		},
		ProbeCmd: cmd,
		Evaluate: func(h config.Host, rawSection string, kv map[string]string) []modules.Finding {
			data := make(map[string]string)
			for k, v := range kv {
				data[k] = v
			}
			if cc.Probe.Format == "json" && strings.TrimSpace(rawSection) != "" {
				var jm map[string]any
				if err := json.Unmarshal([]byte(strings.TrimSpace(rawSection)), &jm); err == nil {
					for k, v := range jm {
						data[k] = fmt.Sprintf("%v", v)
					}
				}
			}
			return EvaluateCustomCheck(cc, h, data, mergedVars)
		},
	}, nil
}

// MatchesScope checks whether host h belongs to scope ("all", hostname, or group).
func MatchesScope(h config.Host, scope string) bool {
	if scope == "" || scope == "all" {
		return true
	}
	for _, token := range strings.Split(scope, ",") {
		t := strings.TrimSpace(token)
		if t == h.Name || t == "all" {
			return true
		}
		for _, g := range h.Groups {
			if g == t {
				return true
			}
		}
	}
	return false
}

// EvaluateCustomCheck evaluates all rules of a CustomCheck against probe data and template vars.
func EvaluateCustomCheck(cc CustomCheck, h config.Host, probeData map[string]string, vars map[string]any) []modules.Finding {
	ctxMap := make(map[string]any, len(vars)+len(probeData)+2)
	for k, v := range vars {
		ctxMap[k] = v
	}
	for k, v := range probeData {
		ctxMap[k] = v
	}
	ctxMap["host"] = h.Name
	ctxMap["addr"] = h.Addr

	var findings []modules.Finding
	for _, r := range cc.Rules {
		val, exists := probeData[r.Field]
		expect := renderTmpl(r.Expect, ctxMap)
		passed := EvaluateRule(r.Op, val, exists, expect)

		okLvl := r.OKLevel
		if okLvl == "" {
			okLvl = "ok"
		}
		failLvl := r.FailLevel
		if failLvl == "" {
			failLvl = "fail"
		}

		lvl := okLvl
		detail := renderTmpl(r.DetailOK, ctxMap)
		if detail == "" {
			detail = fmt.Sprintf("%s=%s", r.Field, val)
		}
		if !passed {
			lvl = failLvl
			detail = renderTmpl(r.DetailFail, ctxMap)
			if detail == "" {
				detail = fmt.Sprintf("%s=%q（期望 %s %q）", r.Field, val, r.Op, expect)
			}
		}

		findings = append(findings, modules.Finding{
			Module: cc.Name,
			Host:   h.Name,
			Level:  lvl,
			Item:   r.Item,
			Detail: detail,
		})
	}
	return findings
}

// EvaluateRule evaluates a single rule predicate.
func EvaluateRule(op, val string, exists bool, expect string) bool {
	switch op {
	case "exists":
		return exists && val != ""
	case "empty":
		return !exists || strings.TrimSpace(val) == ""
	case "eq":
		return val == expect
	case "ne":
		return val != expect
	case "contains":
		return strings.Contains(val, expect)
	case "not_contains":
		return !strings.Contains(val, expect)
	case "regex":
		re, err := regexp.Compile(expect)
		if err != nil {
			return false
		}
		return re.MatchString(val)
	case "semver_ge":
		return modules.CompareSemver(val, expect) >= 0
	case "gt", "lt", "ge", "le":
		a, err1 := strconv.ParseFloat(strings.TrimSpace(val), 64)
		b, err2 := strconv.ParseFloat(strings.TrimSpace(expect), 64)
		if err1 != nil || err2 != nil {
			return false
		}
		switch op {
		case "gt":
			return a > b
		case "lt":
			return a < b
		case "ge":
			return a >= b
		case "le":
			return a <= b
		}
	}
	return false
}

func renderTmpl(text string, data map[string]any) string {
	if text == "" || !strings.Contains(text, "{{") {
		return text
	}
	tmpl, err := template.New("kt").Option("missingkey=zero").Parse(text)
	if err != nil {
		return text
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return text
	}
	return buf.String()
}

func loadVarsFile(rootDir, rel string) (map[string]any, error) {
	p := rel
	if !filepath.IsAbs(p) {
		p = filepath.Join(rootDir, filepath.FromSlash(rel))
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any)
	if err := yaml.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}
