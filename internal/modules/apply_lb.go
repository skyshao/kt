package modules

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"kt/internal/config"
	"kt/internal/sshpool"
	"kt/internal/tx"
)

// LBNodeStatus represents live LB state collected from one LB cluster node.
type LBNodeStatus struct {
	Host           string           `json:"host"`
	Addr           string           `json:"addr"`
	Runtime        string           `json:"runtime"`
	HAProxyUnit    string           `json:"haproxy_unit"`
	HAProxyHealthz string           `json:"haproxy_healthz"`
	KeepalivedUnit string           `json:"keepalived_unit"`
	DrainFlags     []string         `json:"drain_flags,omitempty"`
	HeldVIPs       []string         `json:"held_vips,omitempty"`
	DetectedIface  string           `json:"detected_iface,omitempty"`
	Stats          []HAProxyStatRow `json:"stats,omitempty"`
	Err            string           `json:"error,omitempty"`
}

// LBVIPStatus summarizes cluster-wide ownership of one VIP.
type LBVIPStatus struct {
	Name    string   `json:"name"`
	Address string   `json:"address"`
	VRID    int      `json:"vrid"`
	Holders []string `json:"holders"`
	State   string   `json:"state"` // OK | NO-HOLDER | SPLIT-BRAIN
}

// LBClusterStatus aggregates live LB node and VIP states.
type LBClusterStatus struct {
	GeneratedAt string         `json:"generated_at"`
	Group       string         `json:"group"`
	Nodes       []LBNodeStatus `json:"nodes"`
	VIPs        []LBVIPStatus  `json:"vips"`
}

// LBSwitchOpts configures kt lb switch.
type LBSwitchOpts struct {
	Mode    string // drain | restore | promote
	Host    string
	VIPRef  string
	Timeout time.Duration
	Force   bool
	DryRun  bool
	Forks   int
}

// LBSwitchResult captures the outcome of kt lb switch.
type LBSwitchResult struct {
	Mode     string
	Host     string
	VIPs     []string
	Messages []string
	Status   *LBClusterStatus
}

// LBUninstallOutcome captures uninstall outcome for one node.
type LBUninstallOutcome struct {
	Host  string
	Notes []string
}

// EvaluateLB turns lb_probe.sh output into check findings and LBInfo summary.
func EvaluateLB(
	h config.Host,
	probe map[string]string,
	cfg *config.Config,
	_ *config.Inventory,
	clusterHeldVIPs map[string][]string,
) ([]Finding, LBInfo) {
	if probe == nil {
		probe = map[string]string{}
	}
	var fs []Finding
	add := func(level, item, detail string) {
		fs = append(fs, Finding{Module: "lb", Host: h.Name, Level: level, Item: item, Detail: detail})
	}

	if !cfg.LBEnabled {
		add("info", "LB 开关", "lb_enabled=false（如需检查/部署，请在 group_vars/all/80-lb.yml 中设置 lb_enabled: true 并配置 lb_vip）")
		return fs, LBInfo{}
	}

	vips, vErr := cfg.ResolveLBVIPs()
	if vErr != nil {
		add("fail", "LB 配置", vErr.Error())
		return fs, LBInfo{}
	}
	if len(vips) == 0 {
		add("fail", "LB VIP", "未配置 lb_vip 或 lb_vips")
	} else {
		var desc []string
		for _, v := range vips {
			desc = append(desc, fmt.Sprintf("%s=%s(vrid=%d)", v.Name, v.Address, v.VRID))
		}
		add("ok", "LB VIP 配置", strings.Join(desc, ", "))
	}

	rt, _, rtErr := selectLBRuntime(cfg, probe)
	if rtErr != nil {
		add("fail", "容器运行时", rtErr.Error())
	} else {
		add("ok", "容器运行时", fmt.Sprintf("%s（namespace=%s）", rt, cfg.LBContainerdNS))
		haKey, kaKey := "ctr_haproxy_image", "ctr_keepalived_image"
		loadHint := fmt.Sprintf("kt images load <tar> -g %s --namespace %s", cfg.LBGroup, cfg.LBContainerdNS)
		if rt == "docker" {
			haKey, kaKey = "docker_haproxy_image", "docker_keepalived_image"
			loadHint = fmt.Sprintf("kt images load <tar> -g %s --runtime docker", cfg.LBGroup)
		}
		haOK := probe[haKey] == "yes"
		kaOK := probe[kaKey] == "yes"
		if haOK && kaOK {
			add("ok", "LB 镜像", fmt.Sprintf("HAProxy (%s) 与 Keepalived (%s) 已就绪", NormalizeImageRef(cfg.LBHAProxyImage), NormalizeImageRef(cfg.LBKeepalivedImage)))
		} else {
			var missing []string
			if !haOK {
				missing = append(missing, NormalizeImageRef(cfg.LBHAProxyImage))
			}
			if !kaOK {
				missing = append(missing, NormalizeImageRef(cfg.LBKeepalivedImage))
			}
			add("fail", "LB 镜像", fmt.Sprintf("缺少镜像：%s（请先执行 %s）", strings.Join(missing, ", "), loadHint))
		}
	}

	detIface := probe["detected_iface"]
	detPfx := probe["detected_prefix"]
	if detPfx == "" {
		detPfx = "24"
	}
	if cfg.LBInterface != "" {
		add("ok", "VIP 网卡", fmt.Sprintf("已指定 %s（探测默认：%s/%s）", cfg.LBInterface, detIface, detPfx))
	} else if detIface != "" {
		add("ok", "VIP 网卡", fmt.Sprintf("自动识别 %s/%s", detIface, detPfx))
	} else {
		add("fail", "VIP 网卡", "未能按 ansible_host 自动识别网卡名，请在 80-lb.yml 中显式设置 lb_interface")
	}

	if probe["ip_nonlocal_bind"] == "1" {
		add("ok", "ip_nonlocal_bind", "1")
	} else {
		add("warn", "ip_nonlocal_bind", fmt.Sprintf("当前=%s（kt apply lb 将自动写入 %s）", emptyDash(probe["ip_nonlocal_bind"]), lbSysctlPath))
	}

	if pc := strings.TrimSpace(probe["port_conflicts"]); pc != "" {
		add("fail", "监听端口冲突", fmt.Sprintf("已被非 haproxy 进程占用：%s", pc))
	} else {
		add("ok", "监听端口冲突", "无冲突")
	}

	if ac := strings.TrimSpace(probe["arping_conflicts"]); ac != "" {
		var realConflicts []string
		var clusterOwned []string
		for _, tok := range strings.Split(ac, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			vname := tok
			if idx := strings.Index(tok, "("); idx > 0 {
				vname = tok[:idx]
			}
			holders := clusterHeldVIPs[vname]
			if len(holders) > 0 {
				clusterOwned = append(clusterOwned, fmt.Sprintf("%s->%s", vname, strings.Join(holders, "/")))
			} else {
				realConflicts = append(realConflicts, tok)
			}
		}
		if len(realConflicts) > 0 {
			add("fail", "VIP 地址冲突", fmt.Sprintf("局域网内存在非本集群主机占用 VIP：%s", strings.Join(realConflicts, ", ")))
		} else if len(clusterOwned) > 0 {
			add("ok", "VIP 地址冲突", fmt.Sprintf("VIP 由本集群其他节点持有：%s", strings.Join(clusterOwned, ", ")))
		}
	} else if len(vips) > 0 {
		add("ok", "VIP 地址冲突", "未检测到 ARP 冲突")
	}

	haAct := probe["haproxy_unit_active"]
	kaAct := probe["keepalived_unit_active"]
	hz := probe["haproxy_healthz"]
	held := probe["held_vips"]
	drain := probe["drain_flags"]
	if haAct == "active" && kaAct == "active" && hz == "ok" {
		detail := fmt.Sprintf("haproxy=active(%s), keepalived=active", hz)
		if held != "" {
			detail += ", held=" + held
		}
		if drain != "" {
			detail += ", drain=" + drain
		}
		add("ok", "LB 服务状态", detail)
	} else if haAct == "active" || kaAct == "active" {
		add("warn", "LB 服务状态", fmt.Sprintf("部分异常：haproxy=%s(healthz=%s), keepalived=%s", haAct, hz, kaAct))
	} else {
		add("info", "LB 服务状态", "尚未部署（执行 kt apply lb 部署）")
	}

	if drain != "" {
		add("warn", "维护排空标记", fmt.Sprintf("当前节点存在 drain 标记：%s（恢复请执行 kt lb switch %s --restore）", drain, h.Name))
	}

	return fs, LBInfo{
		Runtime:    rt,
		HAProxy:    fmt.Sprintf("%s/%s", emptyDash(haAct), emptyDash(hz)),
		Keepalived: emptyDash(kaAct),
		VIPs:       emptyDash(held),
		Drain:      emptyDash(drain),
	}
}

func lbProbeEnv(h config.Host, cfg *config.Config, vips []config.EffectiveLBVIP, fetchStats bool) map[string]string {
	fs := "0"
	if fetchStats {
		fs = "1"
	}
	return map[string]string{
		"KT_LB_SELF_IP":          h.Addr,
		"KT_LB_DATA_DIR":         cfg.LBDataDir,
		"KT_LB_NS":               cfg.LBContainerdNS,
		"KT_LB_HAPROXY_IMAGE":    NormalizeImageRef(cfg.LBHAProxyImage),
		"KT_LB_KEEPALIVED_IMAGE": NormalizeImageRef(cfg.LBKeepalivedImage),
		"KT_LB_VIPS":             lbVIPProbeArg(vips),
		"KT_LB_PORTS":            strings.Join(lbListenPorts(cfg), " "),
		"KT_LB_STATS_BIND":       cfg.LBStatsBind,
		"KT_LB_STATS_PORT":       strconv.Itoa(cfg.LBStatsPort),
		"KT_LB_FETCH_STATS":      fs,
	}
}

func buildLBProbeSnippet(h config.Host, cfg *config.Config, lbScript string) string {
	vips, _ := cfg.ResolveLBVIPs()
	env := lbProbeEnv(h, cfg, vips, false)
	var keys []string
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(fmt.Sprintf("export %s=%s\n", k, sshpool.ShellQuote(env[k])))
	}
	sb.WriteString(stripShebang(lbScript))
	return sb.String()
}

func collectClusterHeldVIPs(reports []HostReport) map[string][]string {
	held := make(map[string][]string)
	for _, r := range reports {
		sec := r.Sections["lb"]
		if sec == nil {
			continue
		}
		raw := strings.TrimSpace(sec["held_vips"])
		if raw == "" {
			continue
		}
		for _, vname := range strings.Split(raw, ",") {
			vname = strings.TrimSpace(vname)
			if vname != "" {
				held[vname] = append(held[vname], r.Name)
			}
		}
	}
	return held
}

// RunApplyLB deploys or hot-reloads containerized HAProxy + Keepalived across target hosts.
func RunApplyLB(
	ctx context.Context,
	pool *sshpool.Pool,
	hosts []config.Host,
	targets []sshpool.Target,
	inv *config.Inventory,
	cfg *config.Config,
	rootDir, runID string,
	forks int,
	dryRun, showDiff bool,
) ([]ApplyHostOutcome, error) {
	if !cfg.LBEnabled {
		return nil, fmt.Errorf("80-lb.yml: lb_enabled=false（请先在 group_vars/all/80-lb.yml 设置 lb_enabled: true 并配置 lb_vip）")
	}
	if err := ValidateLBWithInventory(cfg, inv, hosts); err != nil {
		return nil, err
	}
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}

	clusterHosts, err := inv.MatchHosts(cfg.LBGroup)
	if err != nil {
		return nil, err
	}
	effVIPs, err := cfg.ResolveLBVIPs()
	if err != nil {
		return nil, err
	}

	// Pre-load and validate all L7 TLS certificates on control machine before touching nodes.
	dataDir := strings.TrimRight(cfg.LBDataDir, "/")
	certsDir := path.Join(dataDir, "haproxy", "certs")
	certContents := make(map[string][]byte)
	certPaths := make(map[string][]string)
	for _, svc := range cfg.LBL7Services {
		if !svc.HTTPS || svc.TLS == nil {
			continue
		}
		pemBytes, pemErr := BuildL7CertPEM(rootDir, *svc.TLS)
		if pemErr != nil {
			return nil, fmt.Errorf("L7 HTTPS 服务 %s 证书准备失败: %w", svc.Name, pemErr)
		}
		hostCertPath := path.Join(certsDir, sanitizeLBName(svc.Name)+".pem")
		ctrCertPath := path.Join("/usr/local/etc/haproxy/certs", sanitizeLBName(svc.Name)+".pem")
		certContents[hostCertPath] = pemBytes
		certPaths[svc.Name] = []string{ctrCertPath}
	}

	lbScript, err := LoadScript("lb_probe.sh")
	if err != nil {
		return nil, err
	}
	hostByName := make(map[string]config.Host, len(hosts))
	for _, h := range hosts {
		hostByName[h.Name] = h
	}

	haUnitPath := "/etc/systemd/system/" + lbHAProxyUnitName
	kaUnitPath := "/etc/systemd/system/" + lbKeepalivedUnitName
	haCfgPath := path.Join(dataDir, "haproxy", "haproxy.cfg")
	kaCfgPath := path.Join(dataDir, "keepalived", "keepalived.conf")
	chkScriptPath := path.Join(dataDir, "keepalived", "check_haproxy.sh")
	chkScriptContent := []byte(RenderCheckHAProxyScript(cfg))
	sysctlContent := []byte(RenderSysctlLBConf())

	results := sshpool.RunBatch(ctx, targets, forks, func(ctx context.Context, t sshpool.Target) (ApplyHostOutcome, error) {
		h := hostByName[t.Name]
		out := ApplyHostOutcome{Host: t.Name}

		// 1. Probe host runtime, NIC, images, and current service state
		res, pErr := pool.Exec(ctx, t, stripShebang(lbScript), sshpool.ExecOpts{
			Become:  true,
			Shell:   "/bin/bash",
			Env:     lbProbeEnv(h, cfg, effVIPs, false),
			Timeout: 30 * time.Second,
		})
		if pErr != nil && strings.TrimSpace(res.Stdout) == "" {
			return out, fmt.Errorf("%s: 采集 LB 环境失败: %w (%s)", t.Name, pErr, strings.TrimSpace(res.Stderr))
		}
		sections, _ := ParseSections(sectionPrefix + "lb===\n" + res.Stdout)
		probe := sections["lb"]

		rt, binPath, rtErr := selectLBRuntime(cfg, probe)
		if rtErr != nil {
			return out, fmt.Errorf("%s: %w", t.Name, rtErr)
		}

		// Verify images exist before mutating remote state (allow dry-run to preview configs)
		if !dryRun {
			haKey, kaKey := "ctr_haproxy_image", "ctr_keepalived_image"
			loadHint := fmt.Sprintf("kt images load <tar> -g %s --namespace %s", cfg.LBGroup, cfg.LBContainerdNS)
			if rt == "docker" {
				haKey, kaKey = "docker_haproxy_image", "docker_keepalived_image"
				loadHint = fmt.Sprintf("kt images load <tar> -g %s --runtime docker", cfg.LBGroup)
			}
			var missing []string
			if probe[haKey] != "yes" {
				missing = append(missing, NormalizeImageRef(cfg.LBHAProxyImage))
			}
			if probe[kaKey] != "yes" {
				missing = append(missing, NormalizeImageRef(cfg.LBKeepalivedImage))
			}
			if len(missing) > 0 {
				return out, fmt.Errorf("%s: 缺少 LB 镜像 %s（请先执行 %s）", t.Name, strings.Join(missing, ", "), loadHint)
			}
		}

		detIface := probe["detected_iface"]
		detPfx, _ := strconv.Atoi(probe["detected_prefix"])
		resolvedVIPs, rvErr := ResolveHostLBVIPs(cfg, detIface, detPfx)
		if rvErr != nil {
			return out, fmt.Errorf("%s: %w", t.Name, rvErr)
		}
		for _, rv := range resolvedVIPs {
			if rv.Interface == "" {
				return out, fmt.Errorf("%s: 无法自动识别 VIP %s 的网卡名，请设置 lb_interface", t.Name, rv.Name)
			}
		}

		// 2. Render all configs and units
		haCfgStr, haErr := RenderHAProxyCfg(h, cfg, inv, effVIPs, certPaths, runID)
		if haErr != nil {
			return out, fmt.Errorf("%s: %w", t.Name, haErr)
		}
		kaCfgStr := RenderKeepalivedConf(h, clusterHosts, cfg, resolvedVIPs, runID)
		haUnitStr := RenderHAProxySystemdUnit(rt, binPath, cfg)
		kaUnitStr := RenderKeepalivedSystemdUnit(rt, binPath, cfg)

		specs := []tx.FileSpec{
			{Path: lbSysctlPath, Content: sysctlContent, Mode: 0644},
			{Path: haCfgPath, Content: []byte(haCfgStr), Mode: 0644},
			{Path: kaCfgPath, Content: []byte(kaCfgStr), Mode: 0600},
			{Path: chkScriptPath, Content: chkScriptContent, Mode: 0755},
			{Path: haUnitPath, Content: []byte(haUnitStr), Mode: 0644},
			{Path: kaUnitPath, Content: []byte(kaUnitStr), Mode: 0644},
		}
		var certKeys []string
		for cp := range certContents {
			certKeys = append(certKeys, cp)
		}
		sort.Strings(certKeys)
		for _, cp := range certKeys {
			specs = append(specs, tx.FileSpec{Path: cp, Content: certContents[cp], Mode: 0600})
		}

		if dryRun {
			applyRes, aErr := tx.ApplyFiles(ctx, pool, t, specs, true, showDiff)
			if aErr != nil {
				return out, aErr
			}
			for _, fc := range applyRes.Files {
				if fc.Changed {
					out.Changed = true
					out.Notes = append(out.Notes, "计划写入 "+fc.Path)
					if fc.Diff != "" {
						out.Diffs = append(out.Diffs, fc.Diff)
					}
				}
			}
			return out, nil
		}

		// 3. Backup existing remote files before applying
		var backupPaths []string
		for _, sp := range specs {
			backupPaths = append(backupPaths, sp.Path)
		}
		if _, _, bErr := tx.BackupFiles(ctx, pool, t, rootDir, "lb", runID, backupPaths); bErr != nil {
			return out, bErr
		}

		// 4. Atomic apply
		applyRes, aErr := tx.ApplyFiles(ctx, pool, t, specs, false, showDiff)
		if aErr != nil {
			return out, aErr
		}
		sysctlChanged := false
		haCfgChanged := false
		kaCfgChanged := false
		haUnitChanged := false
		kaUnitChanged := false
		for _, fc := range applyRes.Files {
			if !fc.Changed {
				continue
			}
			out.Changed = true
			out.Notes = append(out.Notes, "写入 "+fc.Path)
			if fc.Diff != "" {
				out.Diffs = append(out.Diffs, fc.Diff)
			}
			switch fc.Path {
			case lbSysctlPath:
				sysctlChanged = true
			case haCfgPath:
				haCfgChanged = true
			case kaCfgPath, chkScriptPath:
				kaCfgChanged = true
			case haUnitPath:
				haUnitChanged = true
			case kaUnitPath:
				kaUnitChanged = true
			default:
				if strings.HasPrefix(fc.Path, certsDir+"/") {
					haCfgChanged = true
				}
			}
		}

		// 5. Apply sysctl & daemon-reload if needed
		if sysctlChanged || probe["ip_nonlocal_bind"] != "1" {
			cmd := fmt.Sprintf("sysctl -p %s >/dev/null", sshpool.ShellQuote(lbSysctlPath))
			if sRes, sErr := pool.Exec(ctx, t, cmd, sshpool.ExecOpts{Become: true, Timeout: 15 * time.Second}); sErr != nil {
				return out, fmt.Errorf("%s: 应用 sysctl 失败: %w (%s)", t.Name, sErr, strings.TrimSpace(sRes.Stderr))
			}
			out.Notes = append(out.Notes, "生效 sysctl")
		}

		if haUnitChanged || kaUnitChanged {
			if dRes, dErr := pool.Exec(ctx, t, "systemctl daemon-reload", sshpool.ExecOpts{Become: true, Timeout: 20 * time.Second}); dErr != nil {
				return out, fmt.Errorf("%s: daemon-reload 失败: %w (%s)", t.Name, dErr, strings.TrimSpace(dRes.Stderr))
			}
		}

		// 6. Validate HAProxy config inside container BEFORE reloading/starting!
		if haCfgChanged || haUnitChanged || probe["haproxy_unit_active"] != "active" {
			chkCmd := buildHAProxySyntaxCheckCmd(rt, binPath, cfg, runID)
			if cRes, cErr := pool.Exec(ctx, t, chkCmd, sshpool.ExecOpts{Become: true, Timeout: 30 * time.Second}); cErr != nil {
				return out, fmt.Errorf("%s: HAProxy 配置预检失败（未重启线上服务）: %s %s", t.Name, strings.TrimSpace(cRes.Stderr), strings.TrimSpace(cRes.Stdout))
			}
			out.Notes = append(out.Notes, "haproxy -c 预检通过")
		}

		// 7. Start / restart / hot-reload HAProxy
		haAction := ""
		if probe["haproxy_unit_active"] != "active" || haUnitChanged {
			haAction = "restart"
		} else if haCfgChanged {
			haAction = "reload"
		}
		if haAction != "" {
			var cmd strings.Builder
			cmd.WriteString("set -e\n")
			cmd.WriteString(fmt.Sprintf("systemctl enable %s >/dev/null 2>&1 || true\n", lbHAProxyUnitName))
			if haAction == "reload" {
				cmd.WriteString(fmt.Sprintf("systemctl reload %s || systemctl restart %s\n", lbHAProxyUnitName, lbHAProxyUnitName))
			} else {
				cmd.WriteString(fmt.Sprintf("systemctl restart %s\n", lbHAProxyUnitName))
			}
			cmd.WriteString(buildWaitHealthzCmd(cfg))
			if rRes, rErr := pool.Exec(ctx, t, cmd.String(), sshpool.ExecOpts{Become: true, Timeout: 45 * time.Second}); rErr != nil {
				return out, fmt.Errorf("%s: %s %s 失败: %w (%s)", t.Name, haAction, lbHAProxyUnitName, rErr, strings.TrimSpace(rRes.Stderr))
			}
			out.Notes = append(out.Notes, fmt.Sprintf("HAProxy %s ✓", haAction))
		}

		// 8. Start / restart / reload Keepalived ONLY when Keepalived config/script/unit changed or inactive
		kaAction := ""
		if probe["keepalived_unit_active"] != "active" || kaUnitChanged {
			kaAction = "restart"
		} else if kaCfgChanged {
			kaAction = "reload"
		}
		if kaAction != "" {
			var cmd strings.Builder
			cmd.WriteString("set -e\n")
			cmd.WriteString(fmt.Sprintf("systemctl enable %s >/dev/null 2>&1 || true\n", lbKeepalivedUnitName))
			if kaAction == "reload" {
				cmd.WriteString(fmt.Sprintf("systemctl reload %s || systemctl restart %s\n", lbKeepalivedUnitName, lbKeepalivedUnitName))
			} else {
				cmd.WriteString(fmt.Sprintf("systemctl restart %s\n", lbKeepalivedUnitName))
			}
			if rRes, rErr := pool.Exec(ctx, t, cmd.String(), sshpool.ExecOpts{Become: true, Timeout: 45 * time.Second}); rErr != nil {
				return out, fmt.Errorf("%s: %s %s 失败: %w (%s)", t.Name, kaAction, lbKeepalivedUnitName, rErr, strings.TrimSpace(rRes.Stderr))
			}
			out.Notes = append(out.Notes, fmt.Sprintf("Keepalived %s ✓", kaAction))
		}

		// Record minimal finding summary
		out.Report = HostReport{
			Name: t.Name,
			Addr: t.Addr,
			LBInfo: LBInfo{
				Runtime:    rt,
				HAProxy:    "active/ok",
				Keepalived: "active",
				VIPs:       probe["held_vips"],
			},
			Findings: []Finding{{
				Module: "lb",
				Host:   t.Name,
				Level:  "ok",
				Item:   "LB 部署",
				Detail: strings.Join(out.Notes, "; "),
			}},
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

func buildHAProxySyntaxCheckCmd(runtime, binPath string, cfg *config.Config, runID string) string {
	dataDir := strings.TrimRight(cfg.LBDataDir, "/")
	img := NormalizeImageRef(cfg.LBHAProxyImage)
	if runtime == "docker" {
		return fmt.Sprintf("%s run --rm --user 0 -v %s/haproxy:/usr/local/etc/haproxy:ro %s haproxy -c -f /usr/local/etc/haproxy/haproxy.cfg",
			sshpool.ShellQuote(binPath), dataDir, sshpool.ShellQuote(img))
	}
	tmpID := sanitizeLBName("kt-lb-chk-" + runID + "-" + strconv.FormatInt(time.Now().UnixNano(), 10))
	return fmt.Sprintf("%s -n %s run --rm --user 0 --mount type=bind,src=%s/haproxy,dst=/usr/local/etc/haproxy,options=rbind:ro %s %s haproxy -c -f /usr/local/etc/haproxy/haproxy.cfg",
		sshpool.ShellQuote(binPath), sshpool.ShellQuote(cfg.LBContainerdNS), dataDir, sshpool.ShellQuote(img), tmpID)
}

func buildWaitHealthzCmd(cfg *config.Config) string {
	bind := strings.TrimSpace(cfg.LBStatsBind)
	if bind == "" {
		bind = "127.0.0.1"
	}
	port := cfg.LBStatsPort
	if port <= 0 {
		port = 8404
	}
	return fmt.Sprintf(`ok=0
for _i in 1 2 3 4 5; do
  if command -v curl >/dev/null 2>&1; then
    curl -fsS --max-time 1 http://%s:%d/healthz >/dev/null 2>&1 && { ok=1; break; }
  elif command -v wget >/dev/null 2>&1; then
    wget -qO- -T 1 http://%s:%d/healthz >/dev/null 2>&1 && { ok=1; break; }
  elif [ -x /bin/bash ]; then
    /bin/bash -c 'exec 3<>/dev/tcp/%s/%d; printf "GET /healthz HTTP/1.0\r\nHost: %s\r\n\r\n" >&3; head -n 1 <&3 | grep -qi "200 OK"' >/dev/null 2>&1 && { ok=1; break; }
  fi
  sleep 1
done
[ "$ok" = "1" ] || { echo "HAProxy /healthz 在 5s 内未就绪" >&2; exit 1; }
`, bind, port, bind, port, bind, port, bind)
}

// RunLBStatus probes all LB hosts with stats CSV enabled and computes VIP ownership states.
func RunLBStatus(
	ctx context.Context,
	pool *sshpool.Pool,
	hosts []config.Host,
	targets []sshpool.Target,
	cfg *config.Config,
	forks int,
) (*LBClusterStatus, error) {
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}
	lbScript, err := LoadScript("lb_probe.sh")
	if err != nil {
		return nil, err
	}
	vips, _ := cfg.ResolveLBVIPs()
	hostByName := make(map[string]config.Host, len(hosts))
	for _, h := range hosts {
		hostByName[h.Name] = h
	}

	results := sshpool.RunBatch(ctx, targets, forks, func(ctx context.Context, t sshpool.Target) (LBNodeStatus, error) {
		h := hostByName[t.Name]
		ns := LBNodeStatus{Host: t.Name, Addr: t.Addr}
		res, execErr := pool.Exec(ctx, t, stripShebang(lbScript), sshpool.ExecOpts{
			Become:  true,
			Shell:   "/bin/bash",
			Env:     lbProbeEnv(h, cfg, vips, true),
			Timeout: 30 * time.Second,
		})
		if execErr != nil && strings.TrimSpace(res.Stdout) == "" {
			ns.Err = execErr.Error()
			return ns, nil
		}
		csvRaw := extractLBStatsCSV(res.Stdout)
		metaRaw := res.Stdout
		if idx := strings.Index(metaRaw, "===KT_LB_STATS_BEGIN==="); idx >= 0 {
			metaRaw = metaRaw[:idx]
		}
		sections, _ := ParseSections(sectionPrefix + "lb===\n" + metaRaw)
		probe := sections["lb"]
		rt, _, _ := selectLBRuntime(cfg, probe)
		ns.Runtime = rt
		ns.HAProxyUnit = probe["haproxy_unit_active"]
		ns.HAProxyHealthz = probe["haproxy_healthz"]
		ns.KeepalivedUnit = probe["keepalived_unit_active"]
		ns.DetectedIface = probe["detected_iface"]
		if d := strings.TrimSpace(probe["drain_flags"]); d != "" {
			ns.DrainFlags = strings.Split(d, ",")
		}
		if hv := strings.TrimSpace(probe["held_vips"]); hv != "" {
			ns.HeldVIPs = strings.Split(hv, ",")
		}
		if csvRaw != "" {
			ns.Stats = ParseHAProxyCSVStats(csvRaw)
		}
		return ns, nil
	})

	nodes := make([]LBNodeStatus, len(results))
	holders := make(map[string][]string)
	for i, r := range results {
		nodes[i] = r.Value
		for _, vname := range r.Value.HeldVIPs {
			holders[vname] = append(holders[vname], r.Value.Host)
		}
	}

	var vipStatuses []LBVIPStatus
	for _, v := range vips {
		hs := holders[v.Name]
		state := "OK"
		if len(hs) == 0 {
			state = "NO-HOLDER"
		} else if len(hs) > 1 {
			state = "SPLIT-BRAIN"
		}
		vipStatuses = append(vipStatuses, LBVIPStatus{
			Name:    v.Name,
			Address: v.Address,
			VRID:    v.VRID,
			Holders: hs,
			State:   state,
		})
	}

	return &LBClusterStatus{
		GeneratedAt: time.Now().Format("2006-01-02 15:04:05"),
		Group:       cfg.LBGroup,
		Nodes:       nodes,
		VIPs:        vipStatuses,
	}, nil
}

// RenderLBStatusTable formats LBClusterStatus for terminal display.
func RenderLBStatusTable(st *LBClusterStatus, color bool) string {
	wrap := func(code, text string) string {
		if !color {
			return text
		}
		return "\033[" + code + "m" + text + "\033[0m"
	}

	var sb strings.Builder
	sb.WriteString(wrap("1", "VIP 归属：") + "\n")
	if len(st.VIPs) == 0 {
		sb.WriteString("  （未配置 lb_vip / lb_vips）\n")
	} else {
		for _, v := range st.VIPs {
			holderStr := "无"
			if len(v.Holders) > 0 {
				holderStr = strings.Join(v.Holders, ", ")
			}
			stateStr := wrap("32", v.State)
			if v.State != "OK" {
				stateStr = wrap("31", v.State)
			}
			sb.WriteString(fmt.Sprintf("  %-12s %-16s vrid=%-3d  状态=%s  持有节点=%s\n",
				v.Name, v.Address, v.VRID, stateStr, holderStr))
		}
	}

	sb.WriteString("\n" + wrap("1", "LB 节点状态：") + "\n")
	head := fmt.Sprintf("  %s  %s  %s  %s  %s  %s  %s",
		padDisplay("主机", 14), padDisplay("地址", 15), padDisplay("运行时", 10),
		padDisplay("HAProxy", 12), padDisplay("Keepalived", 10), padDisplay("Drain", 8), "持有VIP")
	sb.WriteString(wrap("1", head) + "\n")
	for _, n := range st.Nodes {
		if n.Err != "" {
			sb.WriteString(fmt.Sprintf("  %s  %s  %s\n",
				padDisplay(n.Host, 14), padDisplay(n.Addr, 15), wrap("31", "ERROR: "+n.Err)))
			continue
		}
		ha := fmt.Sprintf("%s/%s", emptyDash(n.HAProxyUnit), emptyDash(n.HAProxyHealthz))
		drain := "—"
		if len(n.DrainFlags) > 0 {
			drain = wrap("33", strings.Join(n.DrainFlags, ","))
		}
		held := "—"
		if len(n.HeldVIPs) > 0 {
			held = wrap("32", strings.Join(n.HeldVIPs, ","))
		}
		sb.WriteString(fmt.Sprintf("  %s  %s  %s  %s  %s  %s  %s\n",
			padDisplay(n.Host, 14), padDisplay(n.Addr, 15), padDisplay(emptyDash(n.Runtime), 10),
			padDisplay(ha, 12), padDisplay(emptyDash(n.KeepalivedUnit), 10), padDisplay(drain, 8), held))
	}

	// Print backend server health from the first node that returned stats (preferring a VIP holder)
	var sampleNode *LBNodeStatus
	for i := range st.Nodes {
		if len(st.Nodes[i].Stats) > 0 && len(st.Nodes[i].HeldVIPs) > 0 {
			sampleNode = &st.Nodes[i]
			break
		}
	}
	if sampleNode == nil {
		for i := range st.Nodes {
			if len(st.Nodes[i].Stats) > 0 {
				sampleNode = &st.Nodes[i]
				break
			}
		}
	}
	if sampleNode != nil {
		var servers []HAProxyStatRow
		for _, r := range sampleNode.Stats {
			if r.SvName != "FRONTEND" && r.SvName != "BACKEND" {
				servers = append(servers, r)
			}
		}
		if len(servers) > 0 {
			sb.WriteString(fmt.Sprintf("\n%s\n", wrap("1", fmt.Sprintf("后端健康状态（采样节点：%s）：", sampleNode.Host))))
			sb.WriteString(fmt.Sprintf("  %s  %s  %s  %s  %s\n",
				padDisplay("服务/后端池", 24), padDisplay("节点", 16), padDisplay("状态", 8), padDisplay("并发", 6), "探测"))
			for _, r := range servers {
				stTxt := r.Status
				if strings.HasPrefix(r.Status, "UP") {
					stTxt = wrap("32", r.Status)
				} else if strings.HasPrefix(r.Status, "DOWN") || strings.HasPrefix(r.Status, "MAINT") {
					stTxt = wrap("31", r.Status)
				}
				chk := r.Chk
				if r.ChkDur != "" {
					chk += "(" + r.ChkDur + "ms)"
				}
				sb.WriteString(fmt.Sprintf("  %s  %s  %s  %s  %s\n",
					padDisplay(r.PxName, 24), padDisplay(r.SvName, 16), padDisplay(stTxt, 8), padDisplay(emptyDash(r.SCur), 6), emptyDash(chk)))
			}
		}
	}
	return sb.String()
}

// RunLBSwitch drains, restores, or promotes VIP ownership cleanly via Keepalived drain flags.
func RunLBSwitch(
	ctx context.Context,
	pool *sshpool.Pool,
	hosts []config.Host,
	targets []sshpool.Target,
	cfg *config.Config,
	opts LBSwitchOpts,
) (*LBSwitchResult, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = 15 * time.Second
	}
	if opts.Forks <= 0 {
		opts.Forks = cfg.ExecDefaultForks
	}

	vips, err := cfg.ResolveLBVIPs()
	if err != nil {
		return nil, err
	}
	if len(vips) == 0 {
		return nil, fmt.Errorf("未配置任何 VIP（lb_vip / lb_vips）")
	}

	targetByName := make(map[string]sshpool.Target, len(targets))
	for _, t := range targets {
		targetByName[t.Name] = t
	}
	tTarget, ok := targetByName[opts.Host]
	if !ok {
		return nil, fmt.Errorf("目标节点 %s 不在 LB 组 (%s) 中", opts.Host, cfg.LBGroup)
	}

	var selVIPs []config.EffectiveLBVIP
	if strings.TrimSpace(opts.VIPRef) == "" {
		selVIPs = vips
	} else {
		for _, v := range vips {
			if v.Name == opts.VIPRef || v.Address == opts.VIPRef {
				selVIPs = append(selVIPs, v)
				break
			}
		}
		if len(selVIPs) == 0 {
			return nil, fmt.Errorf("未找到名为或地址为 %q 的 VIP", opts.VIPRef)
		}
	}
	var selNames []string
	for _, v := range selVIPs {
		selNames = append(selNames, v.Name)
	}

	drainDir := path.Join(strings.TrimRight(cfg.LBDataDir, "/"), "keepalived")
	drainFiles := func(all bool) []string {
		if all && strings.TrimSpace(opts.VIPRef) == "" {
			return []string{path.Join(drainDir, "drain.all")}
		}
		var fs []string
		for _, v := range selVIPs {
			fs = append(fs, path.Join(drainDir, "drain."+v.Name))
		}
		return fs
	}

	isNodeHealthyForVIP := func(n LBNodeStatus, vipName string) bool {
		if n.Err != "" || n.HAProxyHealthz != "ok" || n.KeepalivedUnit != "active" {
			return false
		}
		for _, df := range n.DrainFlags {
			if df == "all" || df == vipName {
				return false
			}
		}
		return true
	}

	st, err := RunLBStatus(ctx, pool, hosts, targets, cfg, opts.Forks)
	if err != nil {
		return nil, err
	}
	nodeByName := make(map[string]LBNodeStatus, len(st.Nodes))
	for _, n := range st.Nodes {
		nodeByName[n.Host] = n
	}

	res := &LBSwitchResult{Mode: opts.Mode, Host: opts.Host, VIPs: selNames, Status: st}

	switch opts.Mode {
	case "drain":
		if !opts.Force {
			for _, vn := range selNames {
				hasPeer := false
				for _, n := range st.Nodes {
					if n.Host == opts.Host {
						continue
					}
					if isNodeHealthyForVIP(n, vn) {
						hasPeer = true
						break
					}
				}
				if !hasPeer {
					return nil, fmt.Errorf("拒绝切走 VIP %s：除 %s 外没有其他健康的备用 LB 节点（确需强制执行请加 --force）", vn, opts.Host)
				}
			}
		}
		files := drainFiles(true)
		if opts.DryRun {
			res.Messages = append(res.Messages, fmt.Sprintf("[DRY-RUN] 将在 %s 创建排空标记：%s", opts.Host, strings.Join(files, ", ")))
			return res, nil
		}
		if err := touchRemoteFiles(ctx, pool, tTarget, files); err != nil {
			return nil, fmt.Errorf("%s: 写入排空标记失败: %w", opts.Host, err)
		}
		res.Messages = append(res.Messages, fmt.Sprintf("已在 %s 写入排空标记，等待 VIP 迁移（最长 %s）...", opts.Host, opts.Timeout))

		deadline := time.Now().Add(opts.Timeout)
		for {
			cur, _ := RunLBStatus(ctx, pool, hosts, targets, cfg, opts.Forks)
			res.Status = cur
			if allVIPsOffHost(cur, opts.Host, selNames) {
				res.Messages = append(res.Messages, fmt.Sprintf("VIP [%s] 已平滑切离 %s ✓", strings.Join(selNames, ", "), opts.Host))
				return res, nil
			}
			if time.Now().After(deadline) {
				return res, fmt.Errorf("等待 %s 后 VIP [%s] 仍未完全切离 %s（请检查 Keepalived 状态）", opts.Timeout, strings.Join(selNames, ", "), opts.Host)
			}
			time.Sleep(1 * time.Second)
		}

	case "restore":
		var rmCmd string
		if strings.TrimSpace(opts.VIPRef) == "" {
			rmCmd = fmt.Sprintf("rm -f %s/drain.*", sshpool.ShellQuote(drainDir))
		} else {
			var args []string
			for _, f := range drainFiles(false) {
				args = append(args, sshpool.ShellQuote(f))
			}
			rmCmd = "rm -f " + strings.Join(args, " ")
		}
		if opts.DryRun {
			res.Messages = append(res.Messages, fmt.Sprintf("[DRY-RUN] 将在 %s 执行：%s", opts.Host, rmCmd))
			return res, nil
		}
		if rRes, rErr := pool.Exec(ctx, tTarget, rmCmd, sshpool.ExecOpts{Become: true, Timeout: 15 * time.Second}); rErr != nil {
			return nil, fmt.Errorf("%s: 清除排空标记失败: %w (%s)", opts.Host, rErr, strings.TrimSpace(rRes.Stderr))
		}
		cur, _ := RunLBStatus(ctx, pool, hosts, targets, cfg, opts.Forks)
		res.Status = cur
		res.Messages = append(res.Messages, fmt.Sprintf("已恢复 %s 参与 VIP 选举 ✓（nopreempt 模式下不会抢占当前 MASTER）", opts.Host))
		return res, nil

	case "promote":
		targetNode := nodeByName[opts.Host]
		if !opts.Force && (targetNode.Err != "" || targetNode.HAProxyHealthz != "ok" || targetNode.KeepalivedUnit != "active") {
			return nil, fmt.Errorf("拒绝将 VIP 切至 %s：目标节点不健康（haproxy_healthz=%s, keepalived=%s, err=%s）",
				opts.Host, targetNode.HAProxyHealthz, targetNode.KeepalivedUnit, targetNode.Err)
		}
		files := drainFiles(true)
		var others []sshpool.Target
		for _, t := range targets {
			if t.Name != opts.Host {
				others = append(others, t)
			}
		}
		if opts.DryRun {
			res.Messages = append(res.Messages, fmt.Sprintf("[DRY-RUN] 将清除 %s 的排空标记，临时排空其他 %d 台节点直到 VIP [%s] 落到 %s，随后恢复其他节点标记",
				opts.Host, len(others), strings.Join(selNames, ", "), opts.Host))
			return res, nil
		}

		// Ensure target itself is not drained
		rmTargetCmd := fmt.Sprintf("rm -f %s/drain.*", sshpool.ShellQuote(drainDir))
		if strings.TrimSpace(opts.VIPRef) != "" {
			var qfs []string
			for _, f := range files {
				qfs = append(qfs, sshpool.ShellQuote(f))
			}
			rmTargetCmd = "rm -f " + strings.Join(qfs, " ")
		}
		_, _ = pool.Exec(ctx, tTarget, rmTargetCmd, sshpool.ExecOpts{Become: true, Timeout: 15 * time.Second})

		// Always clean up temporary drain flags on peers
		defer func() {
			var qfs []string
			for _, f := range files {
				qfs = append(qfs, sshpool.ShellQuote(f))
			}
			rmPeerCmd := "rm -f " + strings.Join(qfs, " ")
			sshpool.RunBatch(context.Background(), others, opts.Forks, func(ctx context.Context, t sshpool.Target) (string, error) {
				_, _ = pool.Exec(ctx, t, rmPeerCmd, sshpool.ExecOpts{Become: true, Timeout: 15 * time.Second})
				return "", nil
			})
		}()

		touchRes := sshpool.RunBatch(ctx, others, opts.Forks, func(ctx context.Context, t sshpool.Target) (string, error) {
			return "", touchRemoteFiles(ctx, pool, t, files)
		})
		for _, r := range touchRes {
			if r.Err != nil {
				return nil, fmt.Errorf("%s: 临时排空失败: %w", r.Target.Name, r.Err)
			}
		}

		deadline := time.Now().Add(opts.Timeout)
		for {
			cur, _ := RunLBStatus(ctx, pool, hosts, targets, cfg, opts.Forks)
			res.Status = cur
			if allVIPsOnHost(cur, opts.Host, selNames) {
				res.Messages = append(res.Messages, fmt.Sprintf("VIP [%s] 已平滑切换至 %s ✓（已自动清除其余节点临时排空标记）", strings.Join(selNames, ", "), opts.Host))
				return res, nil
			}
			if time.Now().After(deadline) {
				return res, fmt.Errorf("等待 %s 后 VIP [%s] 仍未全部落到 %s（已自动清除其余节点临时排空标记）", opts.Timeout, strings.Join(selNames, ", "), opts.Host)
			}
			time.Sleep(1 * time.Second)
		}

	default:
		return nil, fmt.Errorf("未知 switch 模式：%s", opts.Mode)
	}
}

func touchRemoteFiles(ctx context.Context, pool *sshpool.Pool, t sshpool.Target, files []string) error {
	if len(files) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString("set -e\n")
	for _, f := range files {
		sb.WriteString(fmt.Sprintf("mkdir -p %s\n", sshpool.ShellQuote(path.Dir(f))))
		sb.WriteString(fmt.Sprintf("touch %s\n", sshpool.ShellQuote(f)))
	}
	res, err := pool.Exec(ctx, t, sb.String(), sshpool.ExecOpts{Become: true, Timeout: 15 * time.Second})
	if err != nil {
		return fmt.Errorf("%w (%s)", err, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func allVIPsOffHost(st *LBClusterStatus, host string, vipNames []string) bool {
	if st == nil {
		return false
	}
	for _, vn := range vipNames {
		found := false
		for _, v := range st.VIPs {
			if v.Name != vn {
				continue
			}
			found = true
			for _, h := range v.Holders {
				if h == host {
					return false
				}
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func allVIPsOnHost(st *LBClusterStatus, host string, vipNames []string) bool {
	if st == nil {
		return false
	}
	for _, vn := range vipNames {
		matched := false
		for _, v := range st.VIPs {
			if v.Name != vn {
				continue
			}
			if len(v.Holders) == 1 && v.Holders[0] == host {
				matched = true
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// RunLBUninstall safely stops, disables, and removes kt-lb units/containers (and optionally purges dataDir).
func RunLBUninstall(
	ctx context.Context,
	pool *sshpool.Pool,
	targets []sshpool.Target,
	cfg *config.Config,
	rootDir, runID string,
	forks int,
	purge, dryRun bool,
) ([]LBUninstallOutcome, error) {
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}
	dataDir := strings.TrimRight(strings.TrimSpace(cfg.LBDataDir), "/")
	if purge {
		if dataDir == "" || !strings.HasPrefix(dataDir, "/") || dataDir == "/" {
			return nil, fmt.Errorf("拒绝执行 --purge：lb_data_dir=%q 不安全", cfg.LBDataDir)
		}
		for _, prot := range cfg.DiskProtectedMountDirs {
			if dataDir == prot {
				return nil, fmt.Errorf("拒绝执行 --purge：lb_data_dir=%q 属于系统保护目录", dataDir)
			}
		}
	}

	haUnitPath := "/etc/systemd/system/" + lbHAProxyUnitName
	kaUnitPath := "/etc/systemd/system/" + lbKeepalivedUnitName
	haCfgPath := path.Join(dataDir, "haproxy", "haproxy.cfg")
	kaCfgPath := path.Join(dataDir, "keepalived", "keepalived.conf")
	chkScriptPath := path.Join(dataDir, "keepalived", "check_haproxy.sh")

	if dryRun {
		var outs []LBUninstallOutcome
		for _, t := range targets {
			notes := []string{
				"停止并禁用 " + lbKeepalivedUnitName,
				"停止并禁用 " + lbHAProxyUnitName,
				"清理容器与 systemd unit 文件",
			}
			if purge {
				notes = append(notes, "删除目录 "+dataDir+" 与 "+lbSysctlPath)
			}
			outs = append(outs, LBUninstallOutcome{Host: t.Name, Notes: notes})
		}
		return outs, nil
	}

	results := sshpool.RunBatch(ctx, targets, forks, func(ctx context.Context, t sshpool.Target) (LBUninstallOutcome, error) {
		out := LBUninstallOutcome{Host: t.Name}
		// 1. Backup existing configs/units before uninstall
		_, _, _ = tx.BackupFiles(ctx, pool, t, rootDir, "lb", runID, []string{
			haUnitPath, kaUnitPath, haCfgPath, kaCfgPath, chkScriptPath, lbSysctlPath,
		})

		// 2. Stop Keepalived first (graceful VIP release), then HAProxy
		var sb strings.Builder
		sb.WriteString("set +e\n")
		sb.WriteString(fmt.Sprintf("systemctl stop %s >/dev/null 2>&1 || true\n", lbKeepalivedUnitName))
		sb.WriteString(fmt.Sprintf("systemctl disable %s >/dev/null 2>&1 || true\n", lbKeepalivedUnitName))
		sb.WriteString(fmt.Sprintf("systemctl stop %s >/dev/null 2>&1 || true\n", lbHAProxyUnitName))
		sb.WriteString(fmt.Sprintf("systemctl disable %s >/dev/null 2>&1 || true\n", lbHAProxyUnitName))
		sb.WriteString("if command -v ctr >/dev/null 2>&1; then\n")
		sb.WriteString(fmt.Sprintf("  ctr -n %s task kill -s SIGTERM %s >/dev/null 2>&1 || true\n", sshpool.ShellQuote(cfg.LBContainerdNS), lbKeepalivedCTRName))
		sb.WriteString(fmt.Sprintf("  ctr -n %s task kill -s SIGTERM %s >/dev/null 2>&1 || true\n", sshpool.ShellQuote(cfg.LBContainerdNS), lbHAProxyCTRName))
		sb.WriteString(fmt.Sprintf("  ctr -n %s task rm -f %s >/dev/null 2>&1 || true\n", sshpool.ShellQuote(cfg.LBContainerdNS), lbKeepalivedCTRName))
		sb.WriteString(fmt.Sprintf("  ctr -n %s task rm -f %s >/dev/null 2>&1 || true\n", sshpool.ShellQuote(cfg.LBContainerdNS), lbHAProxyCTRName))
		sb.WriteString(fmt.Sprintf("  ctr -n %s container rm %s %s >/dev/null 2>&1 || true\n", sshpool.ShellQuote(cfg.LBContainerdNS), lbKeepalivedCTRName, lbHAProxyCTRName))
		sb.WriteString("fi\n")
		sb.WriteString("if command -v docker >/dev/null 2>&1; then\n")
		sb.WriteString(fmt.Sprintf("  docker rm -f %s %s >/dev/null 2>&1 || true\n", lbKeepalivedCTRName, lbHAProxyCTRName))
		sb.WriteString("fi\n")
		sb.WriteString(fmt.Sprintf("rm -f %s %s\n", sshpool.ShellQuote(kaUnitPath), sshpool.ShellQuote(haUnitPath)))
		sb.WriteString("systemctl daemon-reload >/dev/null 2>&1 || true\n")
		if purge {
			sb.WriteString(fmt.Sprintf("rm -rf %s\n", sshpool.ShellQuote(dataDir)))
			sb.WriteString(fmt.Sprintf("rm -f %s\n", sshpool.ShellQuote(lbSysctlPath)))
		}
		res, execErr := pool.Exec(ctx, t, sb.String(), sshpool.ExecOpts{Become: true, Timeout: 45 * time.Second})
		if execErr != nil {
			return out, fmt.Errorf("%s: 卸载失败: %w (%s)", t.Name, execErr, strings.TrimSpace(res.Stderr))
		}
		out.Notes = append(out.Notes, "已停止服务并清理 systemd units/容器")
		if purge {
			out.Notes = append(out.Notes, "已清除 "+dataDir+" 与 "+lbSysctlPath)
		}
		return out, nil
	})

	outs := make([]LBUninstallOutcome, len(results))
	var firstErr error
	for i, r := range results {
		outs[i] = r.Value
		if r.Err != nil && firstErr == nil {
			firstErr = r.Err
		}
	}
	return outs, firstErr
}
