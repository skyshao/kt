package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"kt/internal/config"
	"kt/internal/sshpool"
	"kt/internal/tx"
)

// TaskStep defines one declarative action inside custom/tasks/<name>.yml.
type TaskStep struct {
	Name       string         `yaml:"name"`
	Action     string         `yaml:"action"` // shell | template | copy | fetch | lineinfile | json_merge | systemd | assert
	When       string         `yaml:"when"`   // always | changed | var==val | var!=val
	Register   string         `yaml:"register"`
	Cmd        string         `yaml:"cmd"`
	Src        string         `yaml:"src"`
	Dest       string         `yaml:"dest"`
	Content    string         `yaml:"content"`
	Mode       string         `yaml:"mode"`
	Owner      string         `yaml:"owner"`
	Line       string         `yaml:"line"`
	Regexp     string         `yaml:"regexp"`
	JSONPatch  map[string]any `yaml:"json_patch"`
	Service    string         `yaml:"service"`
	State      string         `yaml:"state"`   // started | stopped | restarted
	Enabled    *bool          `yaml:"enabled"` // optional systemd enable/disable
	AssertExpr string         `yaml:"expr"`    // expected non-empty or a==b / a!=b
	FailMsg    string         `yaml:"fail_msg"`
}

// CustomTask models a custom batch task under custom/tasks/<name>.yml.
type CustomTask struct {
	Name        string         `yaml:"name"`
	Title       string         `yaml:"title"`
	Summary     string         `yaml:"summary"`
	Scope       string         `yaml:"scope"`
	VarsFile    string         `yaml:"vars_file"`
	Become      *bool          `yaml:"become"`
	BackupFiles []string       `yaml:"backup_files"`
	Steps       []TaskStep     `yaml:"steps"`
	Vars        map[string]any `yaml:"-"`
	Source      string         `yaml:"-"`
}

// TaskHostOutcome captures execution details for one host.
type TaskHostOutcome struct {
	Host    string
	Changed bool
	Logs    []string
	Diffs   []string
}

var validTaskActions = map[string]bool{
	"shell": true, "template": true, "copy": true, "fetch": true,
	"lineinfile": true, "json_merge": true, "systemd": true, "assert": true,
}

// DangerChecker validates whether a shell command hits built-in or 70-exec.yml guardrails.
type DangerChecker func(cmd string) (bool, string)

// LoadCustomTasks scans <root>/custom/tasks/*.yml (ignoring *.example and *.bak).
func LoadCustomTasks(rootDir string) ([]CustomTask, error) {
	dir := filepath.Join(rootDir, "custom", "tasks")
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

	var out []CustomTask
	for _, fn := range files {
		full := filepath.Join(dir, fn)
		b, err := os.ReadFile(full)
		if err != nil {
			return nil, fmt.Errorf("读取自定义任务 %s 失败: %w", full, err)
		}
		var ct CustomTask
		if err := yaml.Unmarshal(b, &ct); err != nil {
			return nil, fmt.Errorf("解析自定义任务 %s 失败: %w", full, err)
		}
		if ct.Name == "" {
			ct.Name = strings.TrimSuffix(strings.TrimSuffix(fn, ".yml"), ".yaml")
		}
		if ct.Title == "" {
			ct.Title = ct.Name
		}
		for i, st := range ct.Steps {
			if !validTaskActions[st.Action] {
				return nil, fmt.Errorf("%s: steps[%d].action=%q 无效", full, i, st.Action)
			}
		}
		if ct.VarsFile != "" {
			vars, vErr := loadVarsFile(rootDir, ct.VarsFile)
			if vErr != nil {
				return nil, fmt.Errorf("%s: 加载 vars_file %s 失败: %w", full, ct.VarsFile, vErr)
			}
			ct.Vars = vars
		}
		ct.Source = full
		out = append(out, ct)
	}
	return out, nil
}

// FindCustomTask returns the named CustomTask from custom/tasks/.
func FindCustomTask(rootDir, name string) (*CustomTask, error) {
	tasks, err := LoadCustomTasks(rootDir)
	if err != nil {
		return nil, err
	}
	for i := range tasks {
		if tasks[i].Name == name {
			return &tasks[i], nil
		}
	}
	return nil, fmt.Errorf("未找到自定义任务 %q（请检查 custom/tasks/*.yml）", name)
}

// RunCustomTask executes a CustomTask across target hosts with backup, guardrails, and dry-run/diff.
func RunCustomTask(
	ctx context.Context,
	pool *sshpool.Pool,
	hosts []config.Host,
	targets []sshpool.Target,
	cfg *config.Config,
	task CustomTask,
	rootDir, runID string,
	overrides map[string]any,
	forks int,
	dryRun, showDiff, iKnow bool,
	dangerFn DangerChecker,
) ([]TaskHostOutcome, error) {
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}
	useBecome := true
	if task.Become != nil {
		useBecome = *task.Become
	}

	hostByName := make(map[string]config.Host, len(hosts))
	for _, h := range hosts {
		hostByName[h.Name] = h
	}

	results := sshpool.RunBatch(ctx, targets, forks, func(ctx context.Context, t sshpool.Target) (TaskHostOutcome, error) {
		h := hostByName[t.Name]
		out := TaskHostOutcome{Host: t.Name}
		vars := buildTaskVars(cfg, task, h, runID, overrides)

		// Collect all write-target paths for upfront backup
		if !dryRun {
			bPaths := collectBackupTargets(task, vars)
			if len(bPaths) > 0 {
				if _, _, bErr := tx.BackupFiles(ctx, pool, t, rootDir, task.Name, runID, bPaths); bErr != nil {
					return out, bErr
				}
			}
		}

		anyChanged := false
		for _, step := range task.Steps {
			if !evalWhen(step.When, anyChanged, vars) {
				out.Logs = append(out.Logs, fmt.Sprintf("[SKIP] %s (when=%s)", step.Name, step.When))
				continue
			}

			changed, regVal, diffStr, err := execTaskStep(ctx, pool, t, step, vars, rootDir, runID, useBecome, dryRun, showDiff, iKnow, dangerFn)
			if err != nil {
				return out, fmt.Errorf("%s [%s]: %w", t.Name, step.Name, err)
			}
			if changed {
				anyChanged = true
				out.Changed = true
			}
			if diffStr != "" {
				out.Diffs = append(out.Diffs, diffStr)
			}
			if step.Register != "" {
				vars[step.Register] = regVal
			}
			tag := "OK"
			if changed {
				tag = "CHANGED"
			}
			out.Logs = append(out.Logs, fmt.Sprintf("[%s] %s", tag, step.Name))
		}
		return out, nil
	})

	outcomes := make([]TaskHostOutcome, len(results))
	var firstErr error
	for i, r := range results {
		outcomes[i] = r.Value
		if r.Err != nil && firstErr == nil {
			firstErr = r.Err
		}
	}
	return outcomes, firstErr
}

func buildTaskVars(cfg *config.Config, task CustomTask, h config.Host, runID string, overrides map[string]any) map[string]any {
	v := make(map[string]any)
	if cfg != nil {
		for k, val := range cfg.Raw {
			v[k] = val
		}
	}
	for k, val := range task.Vars {
		v[k] = val
	}
	for k, val := range h.Vars {
		v[k] = val
	}
	for k, val := range overrides {
		v[k] = val
	}
	v["host"] = h.Name
	v["addr"] = h.Addr
	v["run_id"] = runID
	return v
}

func collectBackupTargets(task CustomTask, vars map[string]any) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(renderTmpl(p, vars))
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range task.BackupFiles {
		add(p)
	}
	for _, st := range task.Steps {
		switch st.Action {
		case "template", "copy", "lineinfile", "json_merge":
			add(st.Dest)
		}
	}
	return out
}

func evalWhen(when string, anyChanged bool, vars map[string]any) bool {
	w := strings.TrimSpace(when)
	if w == "" || w == "always" {
		return true
	}
	if w == "changed" {
		return anyChanged
	}
	if strings.Contains(w, "==") {
		parts := strings.SplitN(w, "==", 2)
		lhs := resolveVarToken(strings.TrimSpace(parts[0]), vars)
		rhs := strings.Trim(strings.TrimSpace(parts[1]), `"'`)
		return lhs == rhs
	}
	if strings.Contains(w, "!=") {
		parts := strings.SplitN(w, "!=", 2)
		lhs := resolveVarToken(strings.TrimSpace(parts[0]), vars)
		rhs := strings.Trim(strings.TrimSpace(parts[1]), `"'`)
		return lhs != rhs
	}
	return resolveVarToken(w, vars) == "true"
}

func resolveVarToken(tok string, vars map[string]any) string {
	if strings.Contains(tok, "{{") {
		return renderTmpl(tok, vars)
	}
	if val, ok := vars[tok]; ok {
		return fmt.Sprintf("%v", val)
	}
	return ""
}

func execTaskStep(
	ctx context.Context,
	pool *sshpool.Pool,
	t sshpool.Target,
	st TaskStep,
	vars map[string]any,
	rootDir, runID string,
	become, dryRun, showDiff, iKnow bool,
	dangerFn DangerChecker,
) (changed bool, regVal string, diffStr string, err error) {
	switch st.Action {
	case "shell":
		cmd := renderTmpl(st.Cmd, vars)
		if !iKnow && dangerFn != nil {
			if hit, reason := dangerFn(cmd); hit {
				return false, "", "", fmt.Errorf("检测到高危命令（%s），拒绝执行（确认无误请加 --i-know）", reason)
			}
		}
		if dryRun {
			return false, "", fmt.Sprintf("[DRY-RUN shell] %s\n", cmd), nil
		}
		res, eErr := pool.Exec(ctx, t, cmd, sshpool.ExecOpts{Become: become, Timeout: 60 * time.Second})
		if eErr != nil {
			return false, res.Stdout, "", fmt.Errorf("%w (%s)", eErr, strings.TrimSpace(res.Stderr))
		}
		return true, strings.TrimSpace(res.Stdout), "", nil

	case "template":
		dest := renderTmpl(st.Dest, vars)
		raw := st.Content
		if raw == "" && st.Src != "" {
			sp := renderTmpl(st.Src, vars)
			if !filepath.IsAbs(sp) {
				sp = filepath.Join(rootDir, filepath.FromSlash(sp))
			}
			b, rErr := os.ReadFile(sp)
			if rErr != nil {
				return false, "", "", rErr
			}
			raw = string(b)
		}
		rendered := renderTmpl(raw, vars)
		mode := parseOctalMode(st.Mode, 0644)
		res, aErr := tx.ApplyFiles(ctx, pool, t, []tx.FileSpec{{
			Path:    dest,
			Content: []byte(rendered),
			Mode:    mode,
			Owner:   renderTmpl(st.Owner, vars),
		}}, dryRun, showDiff)
		if aErr != nil {
			return false, "", "", aErr
		}
		var d string
		if len(res.Files) > 0 {
			d = res.Files[0].Diff
		}
		return res.Changed, dest, d, nil

	case "copy":
		src := renderTmpl(st.Src, vars)
		if !filepath.IsAbs(src) {
			src = filepath.Join(rootDir, filepath.FromSlash(src))
		}
		dest := renderTmpl(st.Dest, vars)
		if dryRun {
			return true, dest, fmt.Sprintf("[DRY-RUN copy] %s -> %s\n", src, dest), nil
		}
		if cErr := pool.CopyPath(ctx, t, src, dest, sshpool.CopyOpts{
			Become: become,
			Mode:   parseOctalMode(st.Mode, 0),
			Owner:  renderTmpl(st.Owner, vars),
			Backup: true,
		}); cErr != nil {
			return false, "", "", cErr
		}
		return true, dest, "", nil

	case "fetch":
		src := renderTmpl(st.Src, vars)
		destDir := renderTmpl(st.Dest, vars)
		if destDir == "" {
			destDir = filepath.Join(rootDir, "reports", "fetched", runID)
		}
		dst := filepath.Join(destDir, t.Name, filepath.Base(src))
		if dryRun {
			return false, dst, "", nil
		}
		if fErr := pool.FetchFile(ctx, t, src, dst, sshpool.FetchOpts{Become: become}); fErr != nil {
			return false, "", "", fErr
		}
		return false, dst, "", nil

	case "lineinfile":
		dest := renderTmpl(st.Dest, vars)
		lineVal := renderTmpl(st.Line, vars)
		rePat := renderTmpl(st.Regexp, vars)
		curRes, _ := pool.Exec(ctx, t, fmt.Sprintf("if [ -f %s ]; then cat %s; fi", sshpool.ShellQuote(dest), sshpool.ShellQuote(dest)), sshpool.ExecOpts{Become: become})
		next, chg := applyLineInFile(curRes.Stdout, lineVal, rePat)
		if !chg {
			return false, dest, "", nil
		}
		res, aErr := tx.ApplyFiles(ctx, pool, t, []tx.FileSpec{{
			Path:    dest,
			Content: []byte(next),
			Mode:    parseOctalMode(st.Mode, 0644),
		}}, dryRun, showDiff)
		if aErr != nil {
			return false, "", "", aErr
		}
		var d string
		if len(res.Files) > 0 {
			d = res.Files[0].Diff
		}
		return res.Changed, dest, d, nil

	case "json_merge":
		dest := renderTmpl(st.Dest, vars)
		curRes, _ := pool.Exec(ctx, t, fmt.Sprintf("if [ -f %s ]; then cat %s; fi", sshpool.ShellQuote(dest), sshpool.ShellQuote(dest)), sshpool.ExecOpts{Become: become})
		patch := renderAnyMap(st.JSONPatch, vars)
		next, chg, mErr := mergeJSONPatch(curRes.Stdout, patch)
		if mErr != nil {
			return false, "", "", mErr
		}
		if !chg {
			return false, dest, "", nil
		}
		res, aErr := tx.ApplyFiles(ctx, pool, t, []tx.FileSpec{{
			Path:    dest,
			Content: []byte(next),
			Mode:    parseOctalMode(st.Mode, 0644),
		}}, dryRun, showDiff)
		if aErr != nil {
			return false, "", "", aErr
		}
		var d string
		if len(res.Files) > 0 {
			d = res.Files[0].Diff
		}
		return res.Changed, dest, d, nil

	case "systemd":
		svc := renderTmpl(st.Service, vars)
		state := renderTmpl(st.State, vars)
		if dryRun {
			return state != "", svc, fmt.Sprintf("[DRY-RUN systemd] %s state=%s\n", svc, state), nil
		}
		var cmds []string
		if st.Enabled != nil {
			if *st.Enabled {
				cmds = append(cmds, "systemctl enable "+sshpool.ShellQuote(svc))
			} else {
				cmds = append(cmds, "systemctl disable "+sshpool.ShellQuote(svc))
			}
		}
		switch state {
		case "started":
			cmds = append(cmds, "systemctl start "+sshpool.ShellQuote(svc))
		case "stopped":
			cmds = append(cmds, "systemctl stop "+sshpool.ShellQuote(svc))
		case "restarted":
			cmds = append(cmds, "systemctl restart "+sshpool.ShellQuote(svc))
		}
		if len(cmds) > 0 {
			res, sErr := pool.Exec(ctx, t, strings.Join(cmds, " && "), sshpool.ExecOpts{Become: become, Timeout: 45 * time.Second})
			if sErr != nil {
				return false, "", "", fmt.Errorf("%w (%s)", sErr, strings.TrimSpace(res.Stderr))
			}
		}
		return true, svc, "", nil

	case "assert":
		ok := evalWhen(st.AssertExpr, true, vars)
		if !ok {
			msg := renderTmpl(st.FailMsg, vars)
			if msg == "" {
				msg = fmt.Sprintf("assert 失败: %s", st.AssertExpr)
			}
			return false, "", "", fmt.Errorf("%s", msg)
		}
		return false, "true", "", nil
	}
	return false, "", "", fmt.Errorf("未知动作 %q", st.Action)
}

func applyLineInFile(cur, line, rePat string) (string, bool) {
	norm := strings.ReplaceAll(cur, "\r\n", "\n")
	lines := strings.Split(strings.TrimSuffix(norm, "\n"), "\n")
	if norm == "" {
		lines = nil
	}

	var re *regexp.Regexp
	if rePat != "" {
		re, _ = regexp.Compile(rePat)
	}

	replaced := false
	for i, l := range lines {
		if l == line {
			return cur, false
		}
		if re != nil && re.MatchString(l) {
			lines[i] = line
			replaced = true
			break
		}
	}
	if !replaced {
		lines = append(lines, line)
	}
	next := strings.Join(lines, "\n") + "\n"
	return next, next != norm
}

func renderAnyMap(m map[string]any, vars map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch val := v.(type) {
		case string:
			out[k] = renderTmpl(val, vars)
		case map[string]any:
			out[k] = renderAnyMap(val, vars)
		default:
			out[k] = val
		}
	}
	return out
}

func mergeJSONPatch(curText string, patch map[string]any) (string, bool, error) {
	cur := make(map[string]any)
	trimmed := strings.TrimSpace(curText)
	if trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &cur); err != nil {
			return "", false, fmt.Errorf("解析远端 JSON 失败: %w", err)
		}
	}
	before, _ := json.Marshal(cur)
	next := make(map[string]any)
	_ = json.Unmarshal(before, &next)
	deepMergeMap(next, patch)
	after, _ := json.Marshal(next)
	if string(before) == string(after) && trimmed != "" {
		return curText, false, nil
	}
	pretty, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return "", false, err
	}
	return string(pretty) + "\n", true, nil
}

func deepMergeMap(dst, src map[string]any) {
	for k, v := range src {
		if subSrc, ok := v.(map[string]any); ok {
			if subDst, exists := dst[k].(map[string]any); exists {
				deepMergeMap(subDst, subSrc)
				continue
			}
		}
		dst[k] = v
	}
}

func parseOctalMode(s string, def os.FileMode) os.FileMode {
	if s == "" {
		return def
	}
	v, err := strconv.ParseUint(strings.TrimSpace(s), 8, 32)
	if err != nil {
		return def
	}
	return os.FileMode(v)
}
