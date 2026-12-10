package modules

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"kt/internal/config"
	"kt/internal/sshpool"
	"kt/internal/tx"
	"kt/internal/vault"
)

// RenderContainerdV1 renders containerd 1.x config.toml matching roles/runtime/templates/containerd-v1.toml.j2.
func RenderContainerdV1(cfg *config.Config, runID string) string {
	root := cfg.RuntimeContainerdRoot
	if root == "" {
		root = "/var/lib/containerd"
	}
	state := cfg.RuntimeContainerdState
	if state == "" {
		state = "/run/containerd"
	}
	sandbox := cfg.RuntimeSandboxImage
	if sandbox == "" {
		sandbox = "registry.k8s.io/pause:3.10"
	}
	certs := cfg.RuntimeCertsDir
	if certs == "" {
		certs = "/etc/containerd/certs.d"
	}
	sysCgroup := "true"
	if cfg.RuntimeExpectedCgroupDriver != "" && cfg.RuntimeExpectedCgroupDriver != "systemd" {
		sysCgroup = "false"
	}
	return fmt.Sprintf(`# 由 kt 生成，请勿手工编辑
# 适用版本：containerd 1.x（1.6 / 1.7）  run_id=%s
version = 2

root = %q
state = %q

[grpc]
  max_recv_message_size = 16777216
  max_send_message_size = 16777216

[plugins."io.containerd.grpc.v1.cri"]
  sandbox_image = %q

  [plugins."io.containerd.grpc.v1.cri".containerd]
    default_runtime_name = "runc"

    [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
      runtime_type = "io.containerd.runc.v2"

      [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
        SystemdCgroup = %s

  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = %q
`, runID, root, state, sandbox, sysCgroup, certs)
}

// RenderContainerdV2 renders containerd 2.x config.toml matching roles/runtime/templates/containerd-v2.toml.j2.
func RenderContainerdV2(cfg *config.Config, runID string) string {
	root := cfg.RuntimeContainerdRoot
	if root == "" {
		root = "/var/lib/containerd"
	}
	state := cfg.RuntimeContainerdState
	if state == "" {
		state = "/run/containerd"
	}
	sandbox := cfg.RuntimeSandboxImage
	if sandbox == "" {
		sandbox = "registry.k8s.io/pause:3.10"
	}
	certs := cfg.RuntimeCertsDir
	if certs == "" {
		certs = "/etc/containerd/certs.d"
	}
	sysCgroup := "true"
	if cfg.RuntimeExpectedCgroupDriver != "" && cfg.RuntimeExpectedCgroupDriver != "systemd" {
		sysCgroup = "false"
	}
	return fmt.Sprintf(`# 由 kt 生成，请勿手工编辑
# 适用版本：containerd 2.x（2.0+）  run_id=%s
version = 3

root = %q
state = %q

[grpc]
  max_recv_message_size = 16777216
  max_send_message_size = 16777216

[plugins.'io.containerd.cri.v1.images']
  [plugins.'io.containerd.cri.v1.images'.pinned_images]
    sandbox = %q

  [plugins.'io.containerd.cri.v1.images'.registry]
    config_path = %q

[plugins.'io.containerd.cri.v1.runtime']
  [plugins.'io.containerd.cri.v1.runtime'.containerd]
    default_runtime_name = "runc"

    [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]
      runtime_type = "io.containerd.runc.v2"

      [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]
        SystemdCgroup = %s
`, runID, root, state, sandbox, certs, sysCgroup)
}

// RenderHostsTOML renders <certs_dir>/<host>/hosts.toml matching roles/runtime/templates/hosts.toml.j2.
func RenderHostsTOML(reg EffectiveRegistry, certsDir, runID string) string {
	if certsDir == "" {
		certsDir = "/etc/containerd/certs.d"
	}
	regDir := strings.TrimRight(certsDir, "/") + "/" + reg.Host

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# 由 kt 生成（run_id=%s）\n", runID))
	sb.WriteString("# containerd 会把 <certs.d>/<仓库域名>/hosts.toml 作为该仓库的客户端配置。\n")
	sb.WriteString(fmt.Sprintf("server = \"%s://%s\"\n\n", reg.Scheme, reg.Host))
	sb.WriteString(fmt.Sprintf("[host.\"%s://%s\"]\n", reg.Scheme, reg.Host))
	sb.WriteString("  capabilities = [\"pull\", \"resolve\", \"push\"]\n")
	if reg.Scheme == "https" && reg.SkipVerify {
		sb.WriteString("  skip_verify = true\n")
	} else if reg.Scheme == "https" && reg.HasCA {
		sb.WriteString(fmt.Sprintf("  ca = \"%s/ca.crt\"\n", regDir))
	}
	if reg.ClientCert != "" && reg.ClientKey != "" {
		sb.WriteString(fmt.Sprintf("  client = [[\"%s/client.crt\", \"%s/client.key\"]]\n", regDir, regDir))
	}
	if reg.Username != "" {
		tok := base64.StdEncoding.EncodeToString([]byte(reg.Username + ":" + reg.Password))
		sb.WriteString(fmt.Sprintf("  [host.\"%s://%s\".header]\n", reg.Scheme, reg.Host))
		sb.WriteString(fmt.Sprintf("    authorization = \"Basic %s\"\n", tok))
	}
	return sb.String()
}

var (
	legacyRegSectionRe = regexp.MustCompile(`^\s*\[plugins\.["']io\.containerd\.(?:cri\.v1\.images|grpc\.v1\.cri)["']\.registry\.(?:mirrors|configs)\b`)
	anyTOMLSectionRe   = regexp.MustCompile(`^\s*\[`)
	configPathAnyRe    = regexp.MustCompile(`(?m)^(\s*config_path\s*=).*$`)
	regHeaderRe        = regexp.MustCompile(`(?m)^(\s*\[plugins\.["']io\.containerd\.(?:cri\.v1\.images|grpc\.v1\.cri)["']\.registry\]\s*)$`)
)

// PatchContainerdConfigPath strips conflicting legacy registry.mirrors/configs sections
// and ensures registry.config_path points to certsDir.
func PatchContainerdConfigPath(txt, certsDir, major string) (string, bool) {
	lines := strings.SplitAfter(strings.ReplaceAll(txt, "\r\n", "\n"), "\n")
	var kept []string
	skip := false
	for _, line := range lines {
		if anyTOMLSectionRe.MatchString(line) {
			skip = legacyRegSectionRe.MatchString(line)
		}
		if !skip {
			kept = append(kept, line)
		}
	}
	newTxt := strings.Join(kept, "")

	exactRe := regexp.MustCompile(`(?m)^\s*config_path\s*=\s*["']` + regexp.QuoteMeta(certsDir) + `["']`)
	if !exactRe.MatchString(newTxt) {
		if configPathAnyRe.MatchString(newTxt) {
			loc := configPathAnyRe.FindStringSubmatchIndex(newTxt)
			prefix := newTxt[loc[2]:loc[3]]
			newTxt = newTxt[:loc[0]] + prefix + ` "` + certsDir + `"` + newTxt[loc[1]:]
		} else if regHeaderRe.MatchString(newTxt) {
			loc := regHeaderRe.FindStringSubmatchIndex(newTxt)
			hdr := newTxt[loc[2]:loc[3]]
			newTxt = newTxt[:loc[0]] + hdr + "\n  config_path = \"" + certsDir + "\"" + newTxt[loc[1]:]
		} else {
			sec := `[plugins."io.containerd.grpc.v1.cri".registry]`
			if major == "2" {
				sec = `[plugins.'io.containerd.cri.v1.images'.registry]`
			}
			newTxt = strings.TrimRight(newTxt, "\r\n") + fmt.Sprintf("\n\n%s\n  config_path = %q\n", sec, certsDir)
		}
	}

	return newTxt, newTxt != txt
}

// MergeDockerDaemonJSON merges kt docker settings into existing daemon.json while preserving unrelated fields.
func MergeDockerDaemonJSON(curText string, cfg *config.Config) (string, bool, error) {
	cur := make(map[string]any)
	trimmed := strings.TrimSpace(curText)
	if trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &cur); err != nil {
			return "", false, fmt.Errorf("解析现有 daemon.json 失败: %w", err)
		}
	}

	rawOrig, _ := json.Marshal(cur)
	next := make(map[string]any)
	_ = json.Unmarshal(rawOrig, &next)

	driver := cfg.RuntimeExpectedCgroupDriver
	if driver == "" {
		driver = "systemd"
	}
	var execOpts []string
	if oldEO, ok := next["exec-opts"].([]any); ok {
		for _, item := range oldEO {
			s := fmt.Sprintf("%v", item)
			if !strings.HasPrefix(s, "native.cgroupdriver=") {
				execOpts = append(execOpts, s)
			}
		}
	}
	execOpts = append(execOpts, "native.cgroupdriver="+driver)
	next["exec-opts"] = execOpts

	if cfg.RuntimeDockerDataRoot != "" {
		next["data-root"] = cfg.RuntimeDockerDataRoot
	}

	insecure := append([]string{}, cfg.RuntimeDockerInsecure...)
	if cfg.RuntimeRegistryHost != "" && cfg.RuntimeRegistryPlainHTTP {
		if !containsString(insecure, cfg.RuntimeRegistryHost) {
			insecure = append(insecure, cfg.RuntimeRegistryHost)
		}
	}
	if len(insecure) > 0 {
		var merged []string
		if oldIns, ok := next["insecure-registries"].([]any); ok {
			for _, item := range oldIns {
				merged = append(merged, fmt.Sprintf("%v", item))
			}
		}
		for _, r := range insecure {
			if !containsString(merged, r) {
				merged = append(merged, r)
			}
		}
		next["insecure-registries"] = merged
	}

	if len(cfg.RuntimeDockerMirrors) > 0 {
		next["registry-mirrors"] = cfg.RuntimeDockerMirrors
	}

	if cfg.RuntimeDockerLogMaxSize != "" || cfg.RuntimeDockerLogMaxFile != "" {
		if _, ok := next["log-driver"]; !ok {
			next["log-driver"] = "json-file"
		}
		lo := make(map[string]any)
		if oldLO, ok := next["log-opts"].(map[string]any); ok {
			for k, v := range oldLO {
				lo[k] = v
			}
		}
		if cfg.RuntimeDockerLogMaxSize != "" {
			lo["max-size"] = cfg.RuntimeDockerLogMaxSize
		}
		if cfg.RuntimeDockerLogMaxFile != "" {
			lo["max-file"] = cfg.RuntimeDockerLogMaxFile
		}
		next["log-opts"] = lo
	}

	rawNext, _ := json.Marshal(next)
	if string(rawOrig) == string(rawNext) && trimmed != "" {
		return curText, false, nil
	}
	pretty, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return "", false, err
	}
	return string(pretty) + "\n", true, nil
}

func containsString(slice []string, val string) bool {
	for _, s := range slice {
		if s == val {
			return true
		}
	}
	return false
}

// RunApplyRuntime executes runtime probe -> backup -> atomic deploy of containerd/certs.d/docker configs.
func RunApplyRuntime(
	ctx context.Context,
	pool *sshpool.Pool,
	hosts []config.Host,
	targets []sshpool.Target,
	cfg *config.Config,
	ledger *vault.Ledger,
	rootDir, runID string,
	forks int,
	dryRun, showDiff bool,
) ([]ApplyHostOutcome, error) {
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}
	runtimeScript, err := LoadScript(rootDir, "roles/runtime/files/runtime_probe.sh", "runtime_probe.sh")
	if err != nil {
		return nil, err
	}
	effRegs := ResolveEffectiveRegistries(cfg, ledger)
	wantCerts := wantCertsD(cfg, effRegs)

	hostByName := make(map[string]config.Host, len(hosts))
	for _, h := range hosts {
		hostByName[h.Name] = h
	}

	results := sshpool.RunBatch(ctx, targets, forks, func(ctx context.Context, t sshpool.Target) (ApplyHostOutcome, error) {
		h := hostByName[t.Name]
		out := ApplyHostOutcome{Host: t.Name}

		// 1. Probe runtime state
		res, err := pool.Exec(ctx, t, stripShebang(runtimeScript), sshpool.ExecOpts{
			Become:  true,
			Shell:   "/bin/bash",
			Env: map[string]string{
				"KT_CERTS_DIR":          cfg.RuntimeCertsDir,
				"KT_CONTAINERD_CONF":    cfg.RuntimeContainerdConf,
				"KT_DOCKER_DAEMON_JSON": cfg.RuntimeDockerDaemonJSON,
			},
			Timeout: 30 * time.Second,
		})
		if err != nil && strings.TrimSpace(res.Stdout) == "" {
			return out, fmt.Errorf("%s: 采集运行时失败: %w (%s)", t.Name, err, strings.TrimSpace(res.Stderr))
		}
		sections, _ := ParseSections(sectionPrefix + "runtime===\n" + res.Stdout)
		probe := sections["runtime"]
		findings, ri := EvaluateRuntime(h, probe, nil, cfg, effRegs)
		out.Report = HostReport{Name: t.Name, Addr: t.Addr, Findings: findings, RuntimeInfo: ri}

		rtType := cfg.RuntimeType
		if rtType == "" {
			rtType = "auto"
		}
		doContainerd := (rtType == "auto" || rtType == "containerd") && probe["containerd_bin"] != "none" && probe["containerd_bin"] != ""
		doDocker := (rtType == "auto" || rtType == "docker") && probe["docker_bin"] != "none" && probe["docker_bin"] != ""

		if !cfg.RuntimeApplyContainerdConfig && !wantCerts && !cfg.RuntimeApplyDockerConfig {
			out.Notes = append(out.Notes, "未开启任何写开关（runtime_apply_containerd_config=false、runtime_apply_docker_config=false 且无 certs.d 仓库）")
			return out, nil
		}

		// 2. Determine all target files and backup list
		var backupPaths []string
		var specs []tx.FileSpec
		ctrChanged := false
		dockerChanged := false

		ctrConfPath := cfg.RuntimeContainerdConf
		if ctrConfPath == "" {
			ctrConfPath = "/etc/containerd/config.toml"
		}
		certsBase := cfg.RuntimeCertsDir
		if certsBase == "" {
			certsBase = "/etc/containerd/certs.d"
		}
		dockerConfPath := cfg.RuntimeDockerDaemonJSON
		if dockerConfPath == "" {
			dockerConfPath = "/etc/docker/daemon.json"
		}

		needConfPatch := doContainerd && !cfg.RuntimeApplyContainerdConfig && wantCerts && len(effRegs) > 0 && cfg.RuntimeContainerdEnsureConfig
		if doContainerd && (cfg.RuntimeApplyContainerdConfig || needConfPatch) {
			backupPaths = append(backupPaths, ctrConfPath)
		}
		if wantCerts && len(effRegs) > 0 {
			for _, r := range effRegs {
				backupPaths = append(backupPaths, strings.TrimRight(certsBase, "/")+"/"+r.Host+"/hosts.toml")
			}
		}
		if doDocker && cfg.RuntimeApplyDockerConfig {
			backupPaths = append(backupPaths, dockerConfPath)
		}

		if !dryRun && len(backupPaths) > 0 {
			if _, _, bErr := tx.BackupFiles(ctx, pool, t, rootDir, "runtime", runID, backupPaths); bErr != nil {
				return out, bErr
			}
		}

		// 3. Build FileSpecs for containerd config.toml / certs.d / docker daemon.json
		if doContainerd && (cfg.RuntimeApplyContainerdConfig || (needConfPatch && probe["containerd_conf"] == "none")) {
			maj := probe["containerd_major"]
			tplName := cfg.RuntimeContainerdTemplates[maj]
			if tplName == "" {
				return out, fmt.Errorf("%s containerd %s（主版本 %s）在 runtime_containerd_templates 中未找到模板映射", t.Name, probe["containerd_ver"], maj)
			}
			var rendered string
			if strings.Contains(tplName, "v2") || maj == "2" {
				rendered = RenderContainerdV2(cfg, runID)
			} else {
				rendered = RenderContainerdV1(cfg, runID)
			}
			specs = append(specs, tx.FileSpec{
				Path:    ctrConfPath,
				Content: []byte(rendered),
				Mode:    0644,
			})
		} else if needConfPatch && probe["containerd_conf"] != "none" {
			curRes, rErr := pool.Exec(ctx, t, "cat "+sshpool.ShellQuote(ctrConfPath), sshpool.ExecOpts{Become: true})
			if rErr != nil {
				return out, fmt.Errorf("%s: 读取 %s 失败: %w", t.Name, ctrConfPath, rErr)
			}
			patched, changed := PatchContainerdConfigPath(curRes.Stdout, certsBase, probe["containerd_major"])
			if changed {
				specs = append(specs, tx.FileSpec{
					Path:    ctrConfPath,
					Content: []byte(patched),
					Mode:    0644,
				})
			}
		}

		if wantCerts && len(effRegs) > 0 {
			for _, r := range effRegs {
				rDir := strings.TrimRight(certsBase, "/") + "/" + r.Host
				if r.CAFile != "" && !r.SkipVerify {
					caData, cErr := readLocalAsset(rootDir, r.CAFile)
					if cErr != nil {
						return out, fmt.Errorf("%s: 读取仓库 %s CA 证书 %s 失败: %w", t.Name, r.Host, r.CAFile, cErr)
					}
					specs = append(specs, tx.FileSpec{Path: rDir + "/ca.crt", Content: caData, Mode: 0644})
				}
				if r.ClientCert != "" && r.ClientKey != "" {
					certData, cErr := readLocalAsset(rootDir, r.ClientCert)
					if cErr != nil {
						return out, fmt.Errorf("%s: 读取客户端证书 %s 失败: %w", t.Name, r.ClientCert, cErr)
					}
					keyData, kErr := readLocalAsset(rootDir, r.ClientKey)
					if kErr != nil {
						return out, fmt.Errorf("%s: 读取客户端私钥 %s 失败: %w", t.Name, r.ClientKey, kErr)
					}
					specs = append(specs,
						tx.FileSpec{Path: rDir + "/client.crt", Content: certData, Mode: 0644},
						tx.FileSpec{Path: rDir + "/client.key", Content: keyData, Mode: 0600},
					)
				}
				ht := RenderHostsTOML(r, certsBase, runID)
				specs = append(specs, tx.FileSpec{Path: rDir + "/hosts.toml", Content: []byte(ht), Mode: 0644})
			}
		}

		if doDocker && cfg.RuntimeApplyDockerConfig {
			curRes, _ := pool.Exec(ctx, t, fmt.Sprintf("if [ -f %s ]; then cat %s; fi", sshpool.ShellQuote(dockerConfPath), sshpool.ShellQuote(dockerConfPath)), sshpool.ExecOpts{Become: true})
			merged, changed, mErr := MergeDockerDaemonJSON(curRes.Stdout, cfg)
			if mErr != nil {
				return out, fmt.Errorf("%s: %w", t.Name, mErr)
			}
			if changed {
				specs = append(specs, tx.FileSpec{Path: dockerConfPath, Content: []byte(merged), Mode: 0644})
			}
		}

		// 4. Apply all changed files in 1 atomic SSH transaction
		applyRes, err := tx.ApplyFiles(ctx, pool, t, specs, dryRun, showDiff)
		if err != nil {
			return out, err
		}
		for _, fc := range applyRes.Files {
			if fc.Changed {
				out.Changed = true
				out.Notes = append(out.Notes, "写入 "+fc.Path)
				if fc.Diff != "" {
					out.Diffs = append(out.Diffs, fc.Diff)
				}
				if fc.Path == ctrConfPath {
					ctrChanged = true
				}
				if fc.Path == dockerConfPath {
					dockerChanged = true
				}
			}
		}

		if dryRun {
			return out, nil
		}

		// 5. Restart affected services only when their config changed
		var svcs []string
		if ctrChanged {
			svcs = append(svcs, "containerd")
		}
		if dockerChanged {
			svcs = append(svcs, "docker")
		}
		if len(svcs) > 0 {
			var rCmd strings.Builder
			rCmd.WriteString("set -e\n")
			for _, s := range svcs {
				rCmd.WriteString(fmt.Sprintf("systemctl enable %s >/dev/null 2>&1 || true\n", s))
				rCmd.WriteString(fmt.Sprintf("systemctl restart %s\n", s))
			}
			if rRes, rErr := pool.Exec(ctx, t, rCmd.String(), sshpool.ExecOpts{Become: true, Timeout: 45 * time.Second}); rErr != nil {
				return out, fmt.Errorf("%s: 重启服务 %v 失败: %w (%s)", t.Name, svcs, rErr, strings.TrimSpace(rRes.Stderr))
			}
			out.Notes = append(out.Notes, "重启服务: "+strings.Join(svcs, ", "))
		}
		return out, nil
	})

	outcomes := make([]ApplyHostOutcome, len(results))
	var firstErr error
	for i, r := range results {
		outcomes[i] = r.Value
		if r.Err != nil && firstErr == nil {
			firstErr = r.Err
		}
	}
	return outcomes, firstErr
}

func wantCertsD(cfg *config.Config, effRegs []EffectiveRegistry) bool {
	if s, ok := cfg.RuntimeApplyCertsD.(string); ok && s == "auto" {
		return len(effRegs) > 0
	}
	if b, ok := cfg.RuntimeApplyCertsD.(bool); ok {
		return b
	}
	return len(effRegs) > 0
}

func readLocalAsset(rootDir, p string) ([]byte, error) {
	if filepath.IsAbs(p) {
		return os.ReadFile(p)
	}
	return os.ReadFile(filepath.Join(rootDir, p))
}
