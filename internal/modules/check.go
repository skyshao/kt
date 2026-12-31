package modules

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"kt/internal/config"
	"kt/internal/sshpool"
	"kt/internal/vault"
)

const sectionPrefix = "===KT_SECTION:"

// EffectiveRegistry is a normalized registry entry merged with vault credentials.
type EffectiveRegistry struct {
	Host       string
	Scheme     string
	SkipVerify bool
	HasCA      bool
	CAFile     string
	ClientCert string
	ClientKey  string
	Username   string
	Password   string
}

// ResolveEffectiveRegistries expands runtime_registries or legacy runtime_registry_host with vault creds.
func ResolveEffectiveRegistries(cfg *config.Config, ledger *vault.Ledger) []EffectiveRegistry {
	entries := cfg.RuntimeRegistries
	if len(entries) == 0 && cfg.RuntimeRegistryHost != "" {
		scheme := "https"
		tlsMode := "verify"
		if cfg.RuntimeRegistryPlainHTTP {
			scheme = "http"
			tlsMode = "skip_verify"
		}
		uv := true
		entries = []config.RegistryEntry{{
			Host:       cfg.RuntimeRegistryHost,
			Scheme:     scheme,
			SkipVerify: cfg.RuntimeRegistryPlainHTTP,
			TLSMode:    tlsMode,
			UseVault:   &uv,
		}}
	}

	out := make([]EffectiveRegistry, 0, len(entries))
	for _, r := range entries {
		scheme := r.Scheme
		if scheme == "" {
			scheme = "https"
		}
		useVault := true
		if r.UseVault != nil {
			useVault = *r.UseVault
		}
		u := r.Username
		p := r.Password
		if u == "" && useVault && ledger != nil {
			if vm, ok := ledger.RegistryCredentials[r.Host]; ok && vm.Username != "" {
				u = vm.Username
				p = vm.Password
			} else if ledger.RegistryUsername != "" {
				u = ledger.RegistryUsername
				p = ledger.RegistryPassword
			}
		}
		skip := r.SkipVerify || r.TLSMode == "skip_verify"
		hasCA := r.CAFile != "" || r.TLSMode == "ca"
		out = append(out, EffectiveRegistry{
			Host:       r.Host,
			Scheme:     scheme,
			SkipVerify: skip,
			HasCA:      hasCA,
			CAFile:     r.CAFile,
			ClientCert: r.ClientCert,
			ClientKey:  r.ClientKey,
			Username:   u,
			Password:   p,
		})
	}
	return out
}

// RunCheck executes all selected built-in and custom checks with 1 pooled SSH Exec per host.
func RunCheck(
	ctx context.Context,
	pool *sshpool.Pool,
	hosts []config.Host,
	targets []sshpool.Target,
	inv *config.Inventory,
	cfg *config.Config,
	ledger *vault.Ledger,
	rootDir string,
	selectedModules []string,
	customChecks []CustomProbeSpec,
	forks int,
) ([]HostReport, error) {
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}

	hasMod := make(map[string]bool)
	for _, m := range selectedModules {
		hasMod[m] = true
	}

	timeScript, err := LoadScript("time_probe.sh")
	if err != nil {
		return nil, err
	}
	runtimeScript, err := LoadScript("runtime_probe.sh")
	if err != nil {
		return nil, err
	}
	portsScript, err := LoadScript("ports_probe.sh")
	if err != nil {
		return nil, err
	}
	lbScript, err := LoadScript("lb_probe.sh")
	if err != nil {
		return nil, err
	}

	effRegs := ResolveEffectiveRegistries(cfg, ledger)

	hostByName := make(map[string]config.Host, len(hosts))
	for _, h := range hosts {
		hostByName[h.Name] = h
	}
	customByName := make(map[string]CustomProbeSpec, len(customChecks))
	for _, cc := range customChecks {
		customByName[cc.Name] = cc
	}

	results := sshpool.RunBatch(ctx, targets, forks, func(ctx context.Context, t sshpool.Target) (HostReport, error) {
		h := hostByName[t.Name]
		rep := HostReport{
			Name: t.Name,
			Addr: t.Addr,
		}

		script := buildCompositeProbeScript(h, inv, cfg, effRegs, hasMod, customChecks, timeScript, runtimeScript, portsScript, lbScript)
		res, execErr := pool.Exec(ctx, t, script, sshpool.ExecOpts{
			Become:  true,
			Shell:   "/bin/bash",
			Timeout: 60 * time.Second,
		})
		if execErr != nil && strings.TrimSpace(res.Stdout) == "" {
			rep.Err = fmt.Errorf("%s: 采集失败: %w (%s)", t.Name, execErr, strings.TrimSpace(res.Stderr))
			return rep, rep.Err
		}

		sections, rawSections := ParseSections(res.Stdout)
		rep.Sections = sections

		for _, mod := range selectedModules {
			switch mod {
			case "time":
				sec := sections["time"]
				findings, ti := EvaluateTime(h, sec, cfg, inv)
				rep.Findings = append(rep.Findings, findings...)
				rep.TimeInfo = ti
			case "runtime":
				sec := sections["runtime"]
				certsSec := sections["certs"]
				findings, ri := EvaluateRuntime(h, sec, certsSec, cfg, effRegs)
				rep.Findings = append(rep.Findings, findings...)
				rep.RuntimeInfo = ri
			case "ports":
				sec := sections["ports"]
				findings, pi := EvaluatePorts(h, sec, cfg)
				rep.Findings = append(rep.Findings, findings...)
				rep.PortsInfo = pi
			default:
				if cc, ok := customByName[mod]; ok {
					if cc.MatchHost == nil || cc.MatchHost(h) {
						key := "custom:" + cc.Name
						rep.Findings = append(rep.Findings, cc.Evaluate(h, rawSections[key], sections[key])...)
					}
				}
			}
		}
		return rep, nil
	})

	reports := make([]HostReport, len(results))
	for i, r := range results {
		reports[i] = r.Value
		if r.Err != nil && reports[i].Err == nil {
			reports[i].Err = r.Err
		}
	}
	if hasMod["lb"] {
		clusterHeld := collectClusterHeldVIPs(reports)
		for i := range reports {
			if reports[i].Err != nil {
				continue
			}
			h := hostByName[reports[i].Name]
			findings, lbi := EvaluateLB(h, reports[i].Sections["lb"], cfg, inv, clusterHeld)
			reports[i].Findings = append(reports[i].Findings, findings...)
			reports[i].LBInfo = lbi
		}
	}
	return reports, nil
}

func buildCompositeProbeScript(
	h config.Host,
	_ *config.Inventory,
	cfg *config.Config,
	effRegs []EffectiveRegistry,
	hasMod map[string]bool,
	customChecks []CustomProbeSpec,
	timeScript, runtimeScript, portsScript, lbScript string,
) string {
	var sb strings.Builder
	sb.WriteString("set +e\n")

	if hasMod["time"] {
		sb.WriteString("printf '%s\\n' '" + sectionPrefix + "time==='\n")
		sb.WriteString("(\n")
		sb.WriteString(stripShebang(timeScript))
		sb.WriteString("\n)\n")
	}

	if hasMod["runtime"] {
		sb.WriteString("printf '%s\\n' '" + sectionPrefix + "runtime==='\n")
		sb.WriteString("(\n")
		sb.WriteString(fmt.Sprintf("export KT_CERTS_DIR=%s\n", sshpool.ShellQuote(cfg.RuntimeCertsDir)))
		sb.WriteString(fmt.Sprintf("export KT_CONTAINERD_CONF=%s\n", sshpool.ShellQuote(cfg.RuntimeContainerdConf)))
		sb.WriteString(fmt.Sprintf("export KT_DOCKER_DAEMON_JSON=%s\n", sshpool.ShellQuote(cfg.RuntimeDockerDaemonJSON)))
		sb.WriteString(stripShebang(runtimeScript))
		sb.WriteString("\n)\n")

		if len(effRegs) > 0 {
			sb.WriteString("printf '%s\\n' '" + sectionPrefix + "certs==='\n")
			sb.WriteString(buildCertsProbeSnippet(cfg.RuntimeCertsDir, effRegs))
		}
	}

	if hasMod["ports"] {
		tcpPorts, udpPorts := splitHostPorts(h, cfg)
		allow := make([]string, 0, len(cfg.PortsAllowListening))
		for _, a := range cfg.PortsAllowListening {
			allow = append(allow, fmt.Sprintf("%v", a))
		}
		sb.WriteString("printf '%s\\n' '" + sectionPrefix + "ports==='\n")
		sb.WriteString("(\n")
		sb.WriteString(fmt.Sprintf("export KT_PORTS_TCP=%s\n", sshpool.ShellQuote(strings.Join(tcpPorts, " "))))
		sb.WriteString(fmt.Sprintf("export KT_PORTS_UDP=%s\n", sshpool.ShellQuote(strings.Join(udpPorts, " "))))
		sb.WriteString(fmt.Sprintf("export KT_PORTS_ALLOW=%s\n", sshpool.ShellQuote(strings.Join(allow, " "))))
		sb.WriteString(stripShebang(portsScript))
		sb.WriteString("\n)\n")
	}

	if hasMod["lb"] {
		sb.WriteString("printf '%s\\n' '" + sectionPrefix + "lb==='\n")
		sb.WriteString("(\n")
		sb.WriteString(buildLBProbeSnippet(h, cfg, lbScript))
		sb.WriteString("\n)\n")
	}

	for _, cc := range customChecks {
		if !hasMod[cc.Name] {
			continue
		}
		if cc.MatchHost != nil && !cc.MatchHost(h) {
			continue
		}
		sb.WriteString("printf '%s\\n' '" + sectionPrefix + "custom:" + cc.Name + "==='\n")
		sb.WriteString("(\n")
		sb.WriteString(stripShebang(cc.ProbeCmd))
		sb.WriteString("\n)\n")
	}

	return sb.String()
}

func buildCertsProbeSnippet(certsDir string, regs []EffectiveRegistry) string {
	var sb strings.Builder
	for _, r := range regs {
		ht := fmt.Sprintf("%s/%s/hosts.toml", strings.TrimRight(certsDir, "/"), r.Host)
		ca := fmt.Sprintf("%s/%s/ca.crt", strings.TrimRight(certsDir, "/"), r.Host)
		qHost := sshpool.ShellQuote(r.Host)
		qHT := sshpool.ShellQuote(ht)
		qCA := sshpool.ShellQuote(ca)
		wantAuth := "0"
		if r.Username != "" {
			wantAuth = "1"
		}
		tlsMode := "verify"
		if r.SkipVerify {
			tlsMode = "skip_verify"
		} else if r.HasCA {
			tlsMode = "ca"
		}
		sb.WriteString(fmt.Sprintf(`
if [ ! -f %s ]; then
  printf 'reg_%s=0|hosts.toml 缺失\n'
else
  _iss=""
  if [ %s = "http" ] && ! grep -qF %s %s 2>/dev/null; then
    _iss="${_iss:+${_iss}，}未配置 http:// 地址"
  fi
  if [ %s = "https" ] && [ %s = "skip_verify" ] && ! grep -qF 'skip_verify = true' %s 2>/dev/null; then
    _iss="${_iss:+${_iss}，}未配置 skip_verify = true"
  fi
  if [ %s = "https" ] && [ %s = "ca" ]; then
    if ! grep -qF 'ca =' %s 2>/dev/null; then
      _iss="${_iss:+${_iss}，}hosts.toml 未引用 ca 证书"
    elif [ ! -f %s ]; then
      _iss="${_iss:+${_iss}，}ca.crt 文件缺失"
    fi
  fi
  if [ %s = "1" ] && ! grep -qF 'authorization =' %s 2>/dev/null; then
    _iss="${_iss:+${_iss}，}未配置认证头"
  fi
  _auth=""
  if grep -qF 'authorization =' %s 2>/dev/null; then _auth=" + auth"; fi
  if [ -n "$_iss" ]; then
    printf 'reg_%s=0|%%s\n' "$_iss"
  else
    printf 'reg_%s=1|%s/%s%%s\n' "$_auth"
  fi
fi
`, qHT, r.Host,
			sshpool.ShellQuote(r.Scheme), sshpool.ShellQuote("http://"+r.Host), qHT,
			sshpool.ShellQuote(r.Scheme), sshpool.ShellQuote(tlsMode), qHT,
			sshpool.ShellQuote(r.Scheme), sshpool.ShellQuote(tlsMode), qHT, qCA,
			sshpool.ShellQuote(wantAuth), qHT,
			qHT,
			r.Host, r.Host, r.Scheme, tlsMode))
		_ = qHost
	}
	return sb.String()
}

// ParseSections splits merged stdout by ===KT_SECTION:<name>=== markers and parses key=value lines.
func ParseSections(stdout string) (map[string]map[string]string, map[string]string) {
	parsed := make(map[string]map[string]string)
	raw := make(map[string]string)

	var cur string
	var curRaw strings.Builder
	flush := func() {
		if cur != "" {
			raw[cur] = curRaw.String()
		}
	}

	for _, line := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, sectionPrefix) && strings.HasSuffix(line, "===") {
			flush()
			cur = strings.TrimSuffix(strings.TrimPrefix(line, sectionPrefix), "===")
			if _, ok := parsed[cur]; !ok {
				parsed[cur] = make(map[string]string)
			}
			curRaw.Reset()
			continue
		}
		if cur == "" {
			continue
		}
		curRaw.WriteString(line)
		curRaw.WriteByte('\n')
		if idx := strings.IndexByte(line, '='); idx > 0 {
			k := strings.TrimSpace(line[:idx])
			v := strings.TrimSpace(line[idx+1:])
			parsed[cur][k] = v
		}
	}
	flush()
	return parsed, raw
}

func stripShebang(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if strings.HasPrefix(s, "#!") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			return s[nl+1:]
		}
	}
	return s
}

var floatRe = regexp.MustCompile(`^-?[0-9.]+([eE][-+]?[0-9]+)?$`)

// ResolveLocalNTPServer resolves the local NTP server host and IP (ntp_server > k8s_master > all > self).
func ResolveLocalNTPServer(h config.Host, inv *config.Inventory) (hostName, ip string) {
	var candidates []string
	if inv != nil {
		candidates = append(candidates, inv.GroupHosts("ntp_server")...)
		candidates = append(candidates, inv.GroupHosts("k8s_master")...)
		candidates = append(candidates, inv.GroupHosts("all")...)
	}
	candidates = append(candidates, h.Name)
	hostName = candidates[0]
	ip = hostName
	if inv != nil {
		if target, ok := inv.LookupHost(hostName); ok && target.Addr != "" {
			ip = target.Addr
		}
	}
	return hostName, ip
}

// EvaluateTime evaluates time_probe.sh output in Go memory.
func EvaluateTime(h config.Host, probe map[string]string, cfg *config.Config, inv *config.Inventory) ([]Finding, TimeInfo) {
	if probe == nil {
		probe = map[string]string{}
	}
	get := func(k, def string) string {
		if v, ok := probe[k]; ok && v != "" {
			return v
		}
		return def
	}

	var fs []Finding
	add := func(level, item, detail string) {
		fs = append(fs, Finding{Module: "time", Host: h.Name, Level: level, Item: item, Detail: detail})
	}

	tz := get("timezone", "unknown")
	tzLvl := "warn"
	tzSuffix := fmt.Sprintf("  ← 期望 %s，可用 apply time 修正", cfg.Timezone)
	if probe["timezone"] == cfg.Timezone {
		tzLvl = "ok"
		tzSuffix = ""
	}
	add(tzLvl, "时区", fmt.Sprintf("%s（本地时间 %s）%s", tz, get("local_clock", "?"), tzSuffix))

	family := get("ntp_family", "none")
	svc := get("ntp_service", "none")
	ntpLvl := "ok"
	svcPart := ""
	if svc != "none" {
		svcPart = " / " + svc
	}
	ntpSuffix := ""
	if family == "none" {
		ntpLvl = "fail"
		ntpSuffix = "  ← 未发现 chrony / ntpd / systemd-timesyncd，请先安装 chrony"
	}
	add(ntpLvl, "NTP 实现", fmt.Sprintf("%s%s（active=%s，enabled=%s）%s",
		family, svcPart, get("ntp_active", "?"), get("ntp_enabled", "?"), ntpSuffix))

	synced := get("ntp_synced", "unknown")
	syncLvl := "fail"
	syncDetailExtra := ""
	syncSuffix := "  ← 未同步；时钟漂移会导致 etcd 选举抖动与证书异常"
	if synced == "yes" || synced == "true" || synced == "1" {
		syncLvl = "ok"
		syncSuffix = ""
	} else if family == "chrony" && strings.EqualFold(probe["chrony_leap"], "Normal") &&
		probe["chrony_ref"] != "" && probe["chrony_ref"] != "00000000" && probe["chrony_ref"] != "7F7F0101" {
		syncLvl = "ok"
		syncDetailExtra = fmt.Sprintf("（chrony Leap=Normal, Ref=%s）", probe["chrony_ref"])
		syncSuffix = ""
	} else {
		if family == "chrony" && probe["chrony_leap"] != "" {
			syncDetailExtra = fmt.Sprintf("（chrony Leap=%s）", probe["chrony_leap"])
		}
		if probe["ntp_active"] == "active" {
			syncLvl = "warn"
		}
	}
	add(syncLvl, "同步状态", fmt.Sprintf("NTPSynchronized=%s%s%s", synced, syncDetailExtra, syncSuffix))

	rawOff := get("ntp_offset_sec", "unknown")
	offLvl := "warn"
	offSuffix := fmt.Sprintf("  ← 无法获取偏移，请确认 %s 是否运行正常", get("ntp_service", "NTP"))
	if floatRe.MatchString(rawOff) {
		offSuffix = ""
		if v, err := strconv.ParseFloat(rawOff, 64); err == nil {
			absV := math.Abs(v)
			if absV > cfg.TimeMaxOffsetSec {
				offLvl = "fail"
			} else if absV > cfg.TimeMaxOffsetWarnSec {
				offLvl = "warn"
			} else {
				offLvl = "ok"
			}
		}
	}
	add(offLvl, "时钟偏移", fmt.Sprintf("%s 秒（告警阈值 %gs，阻塞阈值 %gs）%s",
		rawOff, cfg.TimeMaxOffsetWarnSec, cfg.TimeMaxOffsetSec, offSuffix))

	confSrvs := probe["ntp_conf_servers"]
	actSrvs := get("ntp_sources", "未知")
	srcLvl := "warn"
	if confSrvs != "" || probe["ntp_sources"] != "" {
		srcLvl = "ok"
	}
	confShown := confSrvs
	srcSuffix := ""
	if confShown == "" {
		confShown = "无"
		srcSuffix = fmt.Sprintf("  ← 未配置上游，请检查 %s", get("ntp_conf", "NTP 配置"))
	}
	add(srcLvl, "上游时间源", fmt.Sprintf("配置 [%s]，实际 [%s]%s", confShown, actSrvs, srcSuffix))

	if cfg.TimeNTPMode == "local" {
		srvHost, srvIP := ResolveLocalNTPServer(h, inv)
		hasNTPGrp := inv != nil && len(inv.GroupHosts("ntp_server")) > 0
		lvl := "warn"
		detail := fmt.Sprintf("%s（%s）  ← 清单无 ntp_server 组，默认取主节点", srvHost, srvIP)
		if h.Name == srvHost && family == "timesyncd" {
			lvl = "fail"
			detail = fmt.Sprintf("%s（%s）  ← 本机为 systemd-timesyncd，仅支持客户端，不能作 local 服务端，请改用 chrony 或 ntpd", srvHost, srvIP)
		} else if hasNTPGrp {
			lvl = "ok"
			detail = fmt.Sprintf("%s（%s）", srvHost, srvIP)
		}
		add(lvl, "内网时间源", detail)
	}

	ti := TimeInfo{
		Timezone: probe["timezone"],
		Family:   family,
		Service:  svc,
		Synced:   probe["ntp_synced"],
		Offset:   probe["ntp_offset_sec"],
		Conf:     probe["ntp_conf"],
	}
	return fs, ti
}

// EvaluateRuntime evaluates runtime_probe.sh and certs.d probe output.
func EvaluateRuntime(h config.Host, probe map[string]string, certsSec map[string]string, cfg *config.Config, effRegs []EffectiveRegistry) ([]Finding, RuntimeInfo) {
	if probe == nil {
		probe = map[string]string{}
	}
	get := func(k, def string) string {
		if v, ok := probe[k]; ok && v != "" {
			return v
		}
		return def
	}

	var fs []Finding
	add := func(level, item, detail string) {
		fs = append(fs, Finding{Module: "runtime", Host: h.Name, Level: level, Item: item, Detail: detail})
	}

	cg := get("cgroup_version", "unknown")
	cgSuffix := ""
	if cg == "v2" {
		cgSuffix = "  ← cgroup v2 下必须使用 systemd driver"
	}
	add("info", "cgroup 版本", cg+cgSuffix)

	ctrBin := get("containerd_bin", "none")
	ctrVer := get("containerd_ver", "none")
	ctrMaj := get("containerd_major", "none")
	minVer := cfg.RuntimeMinVersionContainerd
	if minVer == "" {
		minVer = "1.6"
	}

	if ctrBin == "none" {
		add("info", "containerd", "未安装")
	} else {
		lvl := "ok"
		verWarn := ""
		if compareSemver(get("containerd_ver", "0.0"), minVer) < 0 {
			lvl = "warn"
			verWarn = "  ← 低于最低建议版本 " + minVer
		}
		tpl := cfg.RuntimeContainerdTemplates[ctrMaj]
		if tpl == "" {
			tpl = "未定义"
		}
		add(lvl, "containerd", fmt.Sprintf("版本 %s（%s.x），服务 %s，模板映射 %s%s",
			get("containerd_ver", "?"), get("containerd_major", "?"), get("containerd_active", "?"), tpl, verWarn))

		criStyle := get("cri_style", "absent")
		mismatch := (ctrMaj == "2" && criStyle == "v1") || (ctrMaj == "1" && criStyle == "v2")
		criLvl := "info"
		criSuffix := ""
		if mismatch {
			criLvl = "warn"
			criSuffix = fmt.Sprintf("  ← 配置风格与当前 %s.x 版本不匹配，可用 apply runtime 按版本模板重建", get("containerd_major", "?"))
		} else if criStyle == "v1" || criStyle == "v2" {
			criLvl = "ok"
		}
		add(criLvl, "containerd 配置结构", fmt.Sprintf("style=%s（config version=%s）%s",
			criStyle, get("containerd_conf_version", "absent"), criSuffix))

		sc := get("systemd_cgroup", "absent")
		scLvl := "warn"
		scSuffix := ""
		if sc == "true" {
			scLvl = "ok"
		} else if sc == "false" {
			scLvl = "fail"
			scSuffix = "  ← 与 kubelet systemd driver 冲突，需改为 true"
		} else if sc == "absent" {
			scSuffix = "  ← 未显式配置，建议通过 apply runtime 统一写入"
		}
		add(scLvl, "SystemdCgroup", sc+scSuffix)

		// Registry certs.d & sandbox
		allCertsOK := true
		var certSummaries []string
		for _, r := range effRegs {
			rawVal := ""
			if certsSec != nil {
				rawVal = certsSec["reg_"+r.Host]
			}
			if rawVal == "" {
				allCertsOK = false
				certSummaries = append(certSummaries, r.Host+": 未采集")
				continue
			}
			parts := strings.SplitN(rawVal, "|", 2)
			msg := ""
			if len(parts) == 2 {
				msg = parts[1]
			}
			if parts[0] != "1" {
				allCertsOK = false
			}
			certSummaries = append(certSummaries, fmt.Sprintf("%s: %s", r.Host, msg))
		}

		confStatus := "present"
		if get("containerd_conf", "none") == "none" {
			confStatus = "absent"
		}
		cfgPath := probe["config_path"]
		cfgPathShown := cfgPath
		if cfgPathShown == "" {
			cfgPathShown = "未设置"
		}
		sb := probe["sandbox_image"]
		sbShown := sb
		if sbShown == "" {
			sbShown = "未配置"
		}

		regLvl := "ok"
		if (len(effRegs) > 0 && cfgPath != cfg.RuntimeCertsDir) || !allCertsOK ||
			(cfg.RuntimeSandboxImage != "" && sb != cfg.RuntimeSandboxImage) {
			regLvl = "warn"
		}
		certsPart := fmt.Sprintf("certs.d=%s", get("certs_d", "no"))
		if len(effRegs) > 0 {
			certsPart = fmt.Sprintf("certs=[%s]", strings.Join(certSummaries, "; "))
		}
		add(regLvl, "仓库信任与 sandbox", fmt.Sprintf("config.toml=%s，config_path=%s，%s，sandbox=%s",
			confStatus, cfgPathShown, certsPart, sbShown))
	}

	dockerBin := get("docker_bin", "none")
	expDriver := cfg.RuntimeExpectedCgroupDriver
	if expDriver == "" {
		expDriver = "systemd"
	}
	if dockerBin == "none" {
		add("info", "docker", "未安装")
	} else {
		dAct := get("docker_active", "?")
		dDrv := get("docker_cgroup_driver", "?")
		dLvl := "fail"
		dSuffix := ""
		if dAct != "active" {
			dLvl = "warn"
		} else if dDrv == expDriver {
			dLvl = "ok"
		} else {
			dSuffix = fmt.Sprintf("  ← 与期望 %s 不一致，可开启 runtime_apply_docker_config 后执行 apply runtime", expDriver)
		}
		add(dLvl, "docker", fmt.Sprintf("版本 %s，服务 %s，运行态 driver=%s，daemon.json=%s（conf driver=%s）%s",
			get("docker_ver", "?"), dAct, dDrv, get("docker_daemon_json", "absent"), get("docker_conf_cgroup", "unset"), dSuffix))
	}

	kBin := get("kubelet_bin", "none")
	kCfg := get("kubeconfig", "no")
	if kBin != "none" || kCfg == "yes" {
		add("warn", "存量节点识别", fmt.Sprintf("已存在 kubelet（服务 %s，kubelet.conf=%s）  ← 重装前请确认归属",
			get("kubelet_active", "?"), kCfg))
	} else {
		add("ok", "存量节点识别", "未发现 kubelet，属于全新节点")
	}

	ri := RuntimeInfo{
		cgroup:        probe["cgroup_version"],
		Containerd:    ctrVer,
		ContainerdMaj: ctrMaj,
		SystemdCgroup: probe["systemd_cgroup"],
		CRIStyle:      probe["cri_style"],
		Docker:        get("docker_ver", "none"),
		DockerCgroup:  probe["docker_cgroup_driver"],
	}
	return fs, ri
}

func splitHostPorts(h config.Host, cfg *config.Config) (tcpPorts, udpPorts []string) {
	scopes := map[string]bool{"all": true}
	for _, g := range h.Groups {
		if g == "k8s_master" {
			scopes["master"] = true
		}
		if g == "k8s_worker" {
			scopes["worker"] = true
		}
	}
	allEntries := append(append([]config.PortRule{}, cfg.PortsRequired...), cfg.PortsExtra...)
	seenTCP := make(map[string]bool)
	seenUDP := make(map[string]bool)
	for _, e := range allEntries {
		if !scopes[e.Scope] {
			continue
		}
		pStr := fmt.Sprintf("%v", e.Port)
		proto := strings.ToLower(e.Proto)
		if proto == "" || proto == "tcp" {
			if !seenTCP[pStr] {
				seenTCP[pStr] = true
				tcpPorts = append(tcpPorts, pStr)
			}
		} else if proto == "udp" {
			if !seenUDP[pStr] {
				seenUDP[pStr] = true
				udpPorts = append(udpPorts, pStr)
			}
		}
	}
	return tcpPorts, udpPorts
}

// EvaluatePorts evaluates ports_probe.sh output.
func EvaluatePorts(h config.Host, probe map[string]string, cfg *config.Config) ([]Finding, PortsInfo) {
	if probe == nil {
		probe = map[string]string{}
	}
	var fs []Finding
	add := func(level, item, detail string) {
		fs = append(fs, Finding{Module: "ports", Host: h.Name, Level: level, Item: item, Detail: detail})
	}

	tcpPorts, udpPorts := splitHostPorts(h, cfg)
	conflict := probe["conflict_ports"]
	if conflict == "" {
		add("ok", "端口占用", fmt.Sprintf("全部空闲（关注 TCP %d 项 / UDP %d 项）", len(tcpPorts), len(udpPorts)))
	} else {
		add("warn", "端口占用", fmt.Sprintf("已被占用：%s  ← 全新节点应释放；如需放行可加入 ports_allow_listening", conflict))
	}

	ipRange := probe["ip_local_port_range"]
	if ipRange == "" {
		ipRange = "32768-60999"
	}
	npStart, npEnd := 30000, 32767
	if len(cfg.PortsNodeportRange) >= 2 {
		npStart, npEnd = cfg.PortsNodeportRange[0], cfg.PortsNodeportRange[1]
	}
	rangeParts := strings.Split(ipRange, "-")
	rs, _ := strconv.Atoi(rangeParts[0])
	re := rs
	if len(rangeParts) > 1 {
		re, _ = strconv.Atoi(rangeParts[len(rangeParts)-1])
	}
	overlap := rs <= npEnd && re >= npStart
	if overlap {
		add("fail", "NodePort 冲突", fmt.Sprintf("本地端口范围 %s，NodePort %d-%d  ← 两者重叠，会导致 NodePort 偶发连接失败", ipRange, npStart, npEnd))
	} else {
		add("ok", "NodePort 冲突", fmt.Sprintf("本地端口范围 %s，NodePort %d-%d  ← 无重叠", ipRange, npStart, npEnd))
	}

	fw := probe["firewall"]
	if fw == "" {
		fw = "inactive"
	}
	if cfg.PortsCheckFirewall {
		if fw == "firewalld" || fw == "ufw" {
			fwPorts := probe["fw_ports"]
			if fwPorts == "" {
				fwPorts = "无"
			}
			fwSvcs := probe["fw_services"]
			if fwSvcs == "" {
				fwSvcs = "无"
			}
			add("warn", "防火墙", fmt.Sprintf("%s，已放行端口 [%s]，服务 [%s]  ← 需确认 K8s 端口已放行", fw, fwPorts, fwSvcs))
		} else {
			add("ok", "防火墙", fw)
		}
	}

	pi := PortsInfo{
		Conflict:  conflict,
		Firewall:  fw,
		FWPorts:   probe["fw_ports"],
		PortRange: probe["ip_local_port_range"],
	}
	return fs, pi
}

// CompareSemver compares two dotted numeric version strings (e.g. "1.7.14" vs "1.6").
func CompareSemver(a, b string) int {
	return compareSemver(a, b)
}

func compareSemver(a, b string) int {
	pa := parseVerParts(a)
	pb := parseVerParts(b)
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(pa) {
			va = pa[i]
		}
		if i < len(pb) {
			vb = pb[i]
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return 0
}

func parseVerParts(s string) []int {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if idx := strings.IndexAny(s, "-+"); idx >= 0 {
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			out = append(out, 0)
		} else {
			out = append(out, n)
		}
	}
	return out
}
