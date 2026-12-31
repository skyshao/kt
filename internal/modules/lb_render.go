package modules

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"kt/internal/config"
)

const (
	lbHAProxyUnitName    = "kt-lb-haproxy.service"
	lbKeepalivedUnitName = "kt-lb-keepalived.service"
	lbHAProxyCTRName     = "kt-lb-haproxy"
	lbKeepalivedCTRName  = "kt-lb-keepalived"
	lbSysctlPath         = "/etc/sysctl.d/99-kt-lb.conf"
)

// lbManagedPaths centralizes all host paths, systemd units, and container names owned by kt lb.
type lbManagedPaths struct {
	DataDir            string
	HAProxyUnit        string
	KeepalivedUnit     string
	HAProxyUnitPath    string
	KeepalivedUnitPath string
	HAProxyCfgPath     string
	KeepalivedCfgPath  string
	CheckScriptPath    string
	CertsDir           string
	SysctlPath         string
	HAProxyCTR         string
	KeepalivedCTR      string
}

func resolveLBManagedPaths(dataDir string) lbManagedPaths {
	dir := strings.TrimRight(strings.TrimSpace(dataDir), "/")
	if dir == "" {
		dir = "/etc/kt-lb"
	}
	return lbManagedPaths{
		DataDir:            dir,
		HAProxyUnit:        lbHAProxyUnitName,
		KeepalivedUnit:     lbKeepalivedUnitName,
		HAProxyUnitPath:    "/etc/systemd/system/" + lbHAProxyUnitName,
		KeepalivedUnitPath: "/etc/systemd/system/" + lbKeepalivedUnitName,
		HAProxyCfgPath:     path.Join(dir, "haproxy", "haproxy.cfg"),
		KeepalivedCfgPath:  path.Join(dir, "keepalived", "keepalived.conf"),
		CheckScriptPath:    path.Join(dir, "keepalived", "check_haproxy.sh"),
		CertsDir:           path.Join(dir, "haproxy", "certs"),
		SysctlPath:         lbSysctlPath,
		HAProxyCTR:         lbHAProxyCTRName,
		KeepalivedCTR:      lbKeepalivedCTRName,
	}
}

func (p lbManagedPaths) CoreFiles() []string {
	return []string{
		p.HAProxyUnitPath,
		p.KeepalivedUnitPath,
		p.HAProxyCfgPath,
		p.KeepalivedCfgPath,
		p.CheckScriptPath,
		p.SysctlPath,
	}
}

// ResolvedLBVIP is an EffectiveLBVIP with host-specific Interface and Prefix populated.
type ResolvedLBVIP struct {
	Name         string
	Address      string
	Prefix       int
	Interface    string
	VRID         int
	AuthPass     string
	TrackHAProxy bool
}

// HAProxyStatRow holds one parsed row from HAProxy's /stats;csv endpoint.
type HAProxyStatRow struct {
	PxName string `json:"pxname"`
	SvName string `json:"svname"`
	Status string `json:"status"`
	SCur   string `json:"scur"`
	STot   string `json:"stot"`
	Bin    string `json:"bin"`
	Bout   string `json:"bout"`
	Chk    string `json:"check_status"`
	ChkDur string `json:"check_duration"`
	Weight string `json:"weight"`
}

var (
	lbSanitizeRe   = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
	lbK8sReservedP = map[int]string{
		6443:  "kube-apiserver",
		2379:  "etcd-client",
		2380:  "etcd-peer",
		10250: "kubelet",
		10257: "kube-controller-manager",
		10259: "kube-scheduler",
	}
)

// NormalizeImageRef expands short Docker Hub image names into canonical full refs
// required by containerd's ctr CLI (e.g. haproxy:2.9-alpine -> docker.io/library/haproxy:2.9-alpine).
func NormalizeImageRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) == 1 {
		return "docker.io/library/" + ref
	}
	first := parts[0]
	if first == "localhost" || strings.ContainsAny(first, ".:") {
		return ref
	}
	return "docker.io/" + ref
}

// ResolveHostLBVIPs fills missing Interface and Prefix fields using host probe results.
func ResolveHostLBVIPs(cfg *config.Config, detectedIface string, detectedPrefix int) ([]ResolvedLBVIP, error) {
	vips, err := cfg.ResolveLBVIPs()
	if err != nil {
		return nil, err
	}
	if detectedPrefix <= 0 || detectedPrefix > 32 {
		detectedPrefix = 24
	}
	out := make([]ResolvedLBVIP, 0, len(vips))
	for _, v := range vips {
		iface := v.Interface
		if iface == "" {
			iface = detectedIface
		}
		pfx := v.Prefix
		if pfx <= 0 {
			pfx = detectedPrefix
		}
		out = append(out, ResolvedLBVIP{
			Name:         v.Name,
			Address:      v.Address,
			Prefix:       pfx,
			Interface:    iface,
			VRID:         v.VRID,
			AuthPass:     v.AuthPass,
			TrackHAProxy: v.TrackHAProxy,
		})
	}
	return out, nil
}

// ResolveHostLBPriority returns the Keepalived VRRP priority for host h within clusterHosts.
func ResolveHostLBPriority(h config.Host, clusterHosts []config.Host, cfg *config.Config) int {
	if raw, ok := h.Vars["lb_priority"]; ok && raw != nil {
		switch n := raw.(type) {
		case int:
			if n >= 1 && n <= 254 {
				return n
			}
		case int64:
			if n >= 1 && n <= 254 {
				return int(n)
			}
		case string:
			if p, err := strconv.Atoi(strings.TrimSpace(n)); err == nil && p >= 1 && p <= 254 {
				return p
			}
		}
	}
	idx := 0
	for i, ch := range clusterHosts {
		if ch.Name == h.Name {
			idx = i
			break
		}
	}
	prio := cfg.LBBasePriority - idx*cfg.LBPriorityStep
	if prio < 10 {
		prio = 10
	}
	if prio > 254 {
		prio = 254
	}
	return prio
}

// ValidateLBWithInventory validates LB config against inventory groups and target host subset.
func ValidateLBWithInventory(cfg *config.Config, inv *config.Inventory, targetHosts []config.Host) error {
	if err := cfg.ValidateLB(); err != nil {
		return err
	}
	clusterHosts, err := inv.MatchHosts(cfg.LBGroup)
	if err != nil {
		return fmt.Errorf("80-lb.yml: 解析 lb_group=%q 失败: %w", cfg.LBGroup, err)
	}
	if len(clusterHosts) == 0 {
		return fmt.Errorf("80-lb.yml: lb_group=%q 在主机清单中匹配到 0 台节点", cfg.LBGroup)
	}

	clusterSet := make(map[string]bool, len(clusterHosts))
	hasMaster := false
	for _, h := range clusterHosts {
		clusterSet[h.Name] = true
		for _, g := range h.Groups {
			if g == "k8s_master" {
				hasMaster = true
			}
		}
	}

	for _, th := range targetHosts {
		if !clusterSet[th.Name] {
			return fmt.Errorf("目标节点 %s 不属于 lb_group (%s)，已拒绝执行以防误部署 Keepalived", th.Name, cfg.LBGroup)
		}
	}

	if hasMaster && !cfg.LBAllowK8sPorts {
		for _, svc := range cfg.LBL4Services {
			if comp, reserved := lbK8sReservedP[svc.ListenPort]; reserved {
				return fmt.Errorf("80-lb.yml: lb_group 含 k8s_master 节点，服务 %s 监听 %d 与 %s 冲突（建议 K8s API LB 使用 16443）", svc.Name, svc.ListenPort, comp)
			}
		}
		for _, svc := range cfg.LBL7Services {
			if comp, reserved := lbK8sReservedP[svc.ListenPort]; reserved {
				return fmt.Errorf("80-lb.yml: lb_group 含 k8s_master 节点，服务 %s 监听 %d 与 %s 冲突", svc.Name, svc.ListenPort, comp)
			}
		}
	}

	for _, svc := range cfg.LBL4Services {
		if len(svc.Backends) == 0 && strings.TrimSpace(svc.BackendsGroup) != "" {
			ms, mErr := inv.MatchHosts(svc.BackendsGroup)
			if mErr != nil || len(ms) == 0 {
				return fmt.Errorf("80-lb.yml: L4 服务 %s backends_group=%q 在清单中未匹配到节点", svc.Name, svc.BackendsGroup)
			}
		}
	}
	for _, svc := range cfg.LBL7Services {
		for i, rt := range svc.Routes {
			if len(rt.Backends) == 0 && strings.TrimSpace(rt.BackendsGroup) != "" {
				ms, mErr := inv.MatchHosts(rt.BackendsGroup)
				if mErr != nil || len(ms) == 0 {
					return fmt.Errorf("80-lb.yml: L7 服务 %s routes[%d] backends_group=%q 在清单中未匹配到节点", svc.Name, i, rt.BackendsGroup)
				}
			}
		}
	}
	return nil
}

// RenderHAProxyCfg renders a complete HAProxy configuration covering stats/healthz, L4, and L7 services.
func RenderHAProxyCfg(
	_ config.Host,
	cfg *config.Config,
	inv *config.Inventory,
	vips []config.EffectiveLBVIP,
	certPaths map[string][]string,
	runID string,
) (string, error) {
	maxconn := cfg.LBMaxConn
	if maxconn <= 0 {
		maxconn = 4096
	}
	statsBind := strings.TrimSpace(cfg.LBStatsBind)
	if statsBind == "" {
		statsBind = "127.0.0.1"
	}
	statsPort := cfg.LBStatsPort
	if statsPort <= 0 {
		statsPort = 8404
	}

	vipByName := make(map[string]string, len(vips))
	vipByAddr := make(map[string]string, len(vips))
	for _, v := range vips {
		vipByName[v.Name] = v.Address
		vipByAddr[v.Address] = v.Address
	}
	bindAddrFor := func(vipRef string) string {
		vipRef = strings.TrimSpace(vipRef)
		if vipRef == "" {
			return "*"
		}
		if ip, ok := vipByName[vipRef]; ok {
			return ip
		}
		if ip, ok := vipByAddr[vipRef]; ok {
			return ip
		}
		return vipRef
	}

	var sb strings.Builder
	sb.WriteString("# 由 kt 生成，请勿手工编辑\n\n")
	sb.WriteString("global\n")
	sb.WriteString("    log stdout format raw local0 info\n")
	sb.WriteString(fmt.Sprintf("    maxconn %d\n", maxconn))
	sb.WriteString("    tune.ssl.default-dh-param 2048\n\n")

	sb.WriteString("defaults\n")
	sb.WriteString("    log     global\n")
	sb.WriteString("    option  dontlognull\n")
	sb.WriteString("    option  redispatch\n")
	sb.WriteString("    retries 3\n")
	sb.WriteString("    timeout queue   1m\n")
	sb.WriteString("    timeout connect 5s\n")
	sb.WriteString("    timeout client  1m\n")
	sb.WriteString("    timeout server  1m\n")
	sb.WriteString("    timeout check   3s\n\n")

	sb.WriteString("listen kt_lb_stats\n")
	sb.WriteString(fmt.Sprintf("    bind %s:%d\n", statsBind, statsPort))
	sb.WriteString("    mode http\n")
	sb.WriteString("    no log\n")
	sb.WriteString("    monitor-uri /healthz\n")
	sb.WriteString("    stats enable\n")
	sb.WriteString("    stats uri /stats\n")
	sb.WriteString("    stats refresh 5s\n")
	sb.WriteString("    stats hide-version\n\n")

	// L4 TCP services
	for _, svc := range cfg.LBL4Services {
		backends, err := resolveServiceBackends(inv, svc.Backends, svc.BackendsGroup, svc.BackendPort)
		if err != nil {
			return "", fmt.Errorf("L4 服务 %s 解析后端失败: %w", svc.Name, err)
		}
		if len(backends) == 0 {
			return "", fmt.Errorf("L4 服务 %s 后端列表为空", svc.Name)
		}
		bal := svc.Balance
		if bal == "" {
			bal = "roundrobin"
		}
		tc := svc.TimeoutClient
		if tc == "" {
			tc = "1h"
		}
		ts := svc.TimeoutServer
		if ts == "" {
			ts = "1h"
		}
		chk := svc.Check
		if chk == "" {
			chk = "tcp"
		}

		sb.WriteString(fmt.Sprintf("listen l4_%s\n", sanitizeLBName(svc.Name)))
		sb.WriteString(fmt.Sprintf("    bind %s:%d\n", bindAddrFor(svc.VIP), svc.ListenPort))
		sb.WriteString("    mode tcp\n")
		sb.WriteString("    option tcplog\n")
		sb.WriteString(fmt.Sprintf("    balance %s\n", bal))
		sb.WriteString(fmt.Sprintf("    timeout client %s\n", tc))
		sb.WriteString(fmt.Sprintf("    timeout server %s\n", ts))

		checkOpt := ""
		switch chk {
		case "tcp":
			sb.WriteString("    option tcp-check\n")
			checkOpt = " check inter 3s fall 3 rise 2"
		case "http", "https":
			cpath := svc.CheckPath
			if cpath == "" {
				cpath = "/"
			}
			sb.WriteString(fmt.Sprintf("    option httpchk GET %s\n", cpath))
			checkOpt = " check inter 3s fall 3 rise 2"
			if chk == "https" {
				checkOpt += " check-ssl verify none"
			}
		case "none":
			checkOpt = ""
		}
		if svc.ProxyProtocol {
			checkOpt += " send-proxy-v2"
		}
		for _, be := range backends {
			sb.WriteString(fmt.Sprintf("    server %s %s%s\n", be.name, be.addr, checkOpt))
		}
		sb.WriteByte('\n')
	}

	// L7 HTTP/HTTPS services
	for _, svc := range cfg.LBL7Services {
		sName := sanitizeLBName(svc.Name)
		tc := svc.TimeoutClient
		if tc == "" {
			tc = "1m"
		}
		ts := svc.TimeoutServer
		if ts == "" {
			ts = "1m"
		}

		sb.WriteString(fmt.Sprintf("frontend l7_%s\n", sName))
		bindLine := fmt.Sprintf("    bind %s:%d", bindAddrFor(svc.VIP), svc.ListenPort)
		if svc.HTTPS {
			certs := certPaths[svc.Name]
			if len(certs) == 0 {
				return "", fmt.Errorf("L7 HTTPS 服务 %s 缺少已生成的证书路径", svc.Name)
			}
			bindLine += " ssl"
			for _, cp := range certs {
				bindLine += " crt " + cp
			}
		}
		sb.WriteString(bindLine + "\n")
		sb.WriteString("    mode http\n")
		sb.WriteString("    option httplog\n")
		sb.WriteString("    option forwardfor\n")
		sb.WriteString(fmt.Sprintf("    timeout client %s\n", tc))
		if svc.HTTPS {
			sb.WriteString("    http-request set-header X-Forwarded-Proto https\n")
		} else {
			sb.WriteString("    http-request set-header X-Forwarded-Proto http\n")
		}
		if svc.RedirectHTTPS {
			sb.WriteString("    http-request redirect scheme https code 301\n\n")
			continue
		}

		type indexedRoute struct {
			idx     int
			name    string
			beName  string
			route   config.LBL7Route
			host    string
			pathPfx string
		}
		var defaultRoute *indexedRoute
		var matchRoutes []indexedRoute

		for i, rt := range svc.Routes {
			rName := rt.Name
			if rName == "" {
				rName = fmt.Sprintf("r%d", i+1)
			}
			rSan := sanitizeLBName(rName)
			ir := indexedRoute{
				idx:     i,
				name:    rSan,
				beName:  fmt.Sprintf("l7_%s_%s", sName, rSan),
				route:   rt,
				host:    strings.ToLower(strings.TrimSpace(rt.Host)),
				pathPfx: strings.TrimSpace(rt.PathPrefix),
			}
			if rt.Default || (ir.host == "" && ir.pathPfx == "" && defaultRoute == nil) {
				cp := ir
				defaultRoute = &cp
			} else {
				matchRoutes = append(matchRoutes, ir)
			}
		}

		// Most specific rules first: host+path > longer path > host > path
		sort.SliceStable(matchRoutes, func(i, j int) bool {
			a, b := matchRoutes[i], matchRoutes[j]
			aScore := routeSpecificity(a.host, a.pathPfx)
			bScore := routeSpecificity(b.host, b.pathPfx)
			if aScore != bScore {
				return aScore > bScore
			}
			return len(a.pathPfx) > len(b.pathPfx)
		})

		for _, mr := range matchRoutes {
			var conds []string
			if mr.host != "" {
				aclH := fmt.Sprintf("acl_h_%s_%d", mr.name, mr.idx)
				if strings.HasPrefix(mr.host, "*.") {
					suffix := strings.TrimPrefix(mr.host, "*") // keeps leading dot e.g. ".internal"
					sb.WriteString(fmt.Sprintf("    acl %s req.hdr(host),field(1,:),lower -m end %s\n", aclH, suffix))
				} else {
					sb.WriteString(fmt.Sprintf("    acl %s req.hdr(host),field(1,:),lower -m str %s\n", aclH, mr.host))
				}
				conds = append(conds, aclH)
			}
			if mr.pathPfx != "" {
				aclP := fmt.Sprintf("acl_p_%s_%d", mr.name, mr.idx)
				sb.WriteString(fmt.Sprintf("    acl %s path_beg %s\n", aclP, mr.pathPfx))
				conds = append(conds, aclP)
			}
			sb.WriteString(fmt.Sprintf("    use_backend %s if %s\n", mr.beName, strings.Join(conds, " ")))
		}
		if defaultRoute != nil {
			sb.WriteString(fmt.Sprintf("    default_backend %s\n", defaultRoute.beName))
		}
		sb.WriteByte('\n')

		// Emit backend blocks in original declaration order
		for i, rt := range svc.Routes {
			rName := rt.Name
			if rName == "" {
				rName = fmt.Sprintf("r%d", i+1)
			}
			beName := fmt.Sprintf("l7_%s_%s", sName, sanitizeLBName(rName))
			backends, err := resolveServiceBackends(inv, rt.Backends, rt.BackendsGroup, rt.BackendPort)
			if err != nil {
				return "", fmt.Errorf("L7 服务 %s 路由 %s 解析后端失败: %w", svc.Name, rName, err)
			}
			if len(backends) == 0 {
				return "", fmt.Errorf("L7 服务 %s 路由 %s 后端列表为空", svc.Name, rName)
			}
			bal := rt.Balance
			if bal == "" {
				bal = "roundrobin"
			}
			sb.WriteString(fmt.Sprintf("backend %s\n", beName))
			sb.WriteString("    mode http\n")
			sb.WriteString(fmt.Sprintf("    balance %s\n", bal))
			sb.WriteString(fmt.Sprintf("    timeout server %s\n", ts))
			if rt.CheckPath != "" {
				sb.WriteString(fmt.Sprintf("    option httpchk GET %s\n", rt.CheckPath))
			}
			for _, be := range backends {
				sb.WriteString(fmt.Sprintf("    server %s %s check inter 3s fall 3 rise 2\n", be.name, be.addr))
			}
			sb.WriteByte('\n')
		}
	}

	return sb.String(), nil
}

func routeSpecificity(host, pathPfx string) int {
	score := 0
	if host != "" {
		score += 10
		if !strings.HasPrefix(host, "*.") {
			score += 5
		}
	}
	if pathPfx != "" {
		score += 8
	}
	return score
}

type lbBackend struct {
	name string
	addr string
}

func resolveServiceBackends(inv *config.Inventory, static []string, group string, port int) ([]lbBackend, error) {
	var out []lbBackend
	if len(static) > 0 {
		for i, raw := range static {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			parts := strings.Fields(raw)
			if len(parts) == 2 {
				out = append(out, lbBackend{name: sanitizeLBName(parts[0]), addr: parts[1]})
			} else {
				addr := parts[0]
				name := fmt.Sprintf("srv%d", i+1)
				out = append(out, lbBackend{name: name, addr: addr})
			}
		}
		return out, nil
	}
	if group != "" && port > 0 && inv != nil {
		hosts, err := inv.MatchHosts(group)
		if err != nil {
			return nil, err
		}
		for _, h := range hosts {
			out = append(out, lbBackend{
				name: sanitizeLBName(h.Name),
				addr: fmt.Sprintf("%s:%d", h.Addr, port),
			})
		}
	}
	return out, nil
}

// RenderKeepalivedConf renders unicast VRRP keepalived.conf for one LB cluster node.
func RenderKeepalivedConf(h config.Host, clusterHosts []config.Host, cfg *config.Config, vips []ResolvedLBVIP, runID string) string {
	dataDir := strings.TrimRight(cfg.LBDataDir, "/")
	if dataDir == "" {
		dataDir = "/etc/kt-lb"
	}
	checkScript := dataDir + "/keepalived/check_haproxy.sh"
	prio := ResolveHostLBPriority(h, clusterHosts, cfg)

	var peers []string
	for _, ch := range clusterHosts {
		if ch.Name == h.Name || ch.Addr == h.Addr {
			continue
		}
		peers = append(peers, ch.Addr)
	}

	var sb strings.Builder
	sb.WriteString("# 由 kt 生成，请勿手工编辑\n")
	sb.WriteString(fmt.Sprintf("# host=%s   priority=%d\n\n", h.Name, prio))
	sb.WriteString("global_defs {\n")
	sb.WriteString(fmt.Sprintf("    router_id kt_lb_%s\n", sanitizeLBName(h.Name)))
	sb.WriteString("    script_user root\n")
	sb.WriteString("    enable_script_security\n")
	sb.WriteString("}\n\n")

	for _, v := range vips {
		if !v.TrackHAProxy {
			continue
		}
		vSan := sanitizeLBName(v.Name)
		sb.WriteString(fmt.Sprintf("vrrp_script chk_haproxy_%s {\n", vSan))
		sb.WriteString(fmt.Sprintf("    script \"%s %s\"\n", checkScript, v.Name))
		sb.WriteString(fmt.Sprintf("    interval %d\n", cfg.LBCheckIntervalSec))
		sb.WriteString(fmt.Sprintf("    fall %d\n", cfg.LBCheckFall))
		sb.WriteString(fmt.Sprintf("    rise %d\n", cfg.LBCheckRise))
		// With nopreempt, non-zero weight won't force failover on BACKUP nodes.
		// Omitting weight transitions the instance to FAULT (immediate VIP release).
		if cfg.LBPreempt && cfg.LBCheckWeight != 0 {
			sb.WriteString(fmt.Sprintf("    weight %d\n", cfg.LBCheckWeight))
		}
		sb.WriteString("}\n\n")
	}

	for _, v := range vips {
		vSan := sanitizeLBName(v.Name)
		sb.WriteString(fmt.Sprintf("vrrp_instance VI_%s {\n", vSan))
		sb.WriteString("    state BACKUP\n")
		if !cfg.LBPreempt {
			sb.WriteString("    nopreempt\n")
		}
		sb.WriteString(fmt.Sprintf("    interface %s\n", v.Interface))
		sb.WriteString(fmt.Sprintf("    virtual_router_id %d\n", v.VRID))
		sb.WriteString(fmt.Sprintf("    priority %d\n", prio))
		sb.WriteString("    advert_int 1\n")
		sb.WriteString(fmt.Sprintf("    unicast_src_ip %s\n", h.Addr))
		if len(peers) > 0 {
			sb.WriteString("    unicast_peer {\n")
			for _, p := range peers {
				sb.WriteString(fmt.Sprintf("        %s\n", p))
			}
			sb.WriteString("    }\n")
		}
		sb.WriteString("    authentication {\n")
		sb.WriteString("        auth_type PASS\n")
		sb.WriteString(fmt.Sprintf("        auth_pass %s\n", v.AuthPass))
		sb.WriteString("    }\n")
		sb.WriteString("    virtual_ipaddress {\n")
		sb.WriteString(fmt.Sprintf("        %s/%d dev %s\n", v.Address, v.Prefix, v.Interface))
		sb.WriteString("    }\n")
		if v.TrackHAProxy {
			sb.WriteString("    track_script {\n")
			sb.WriteString(fmt.Sprintf("        chk_haproxy_%s\n", vSan))
			sb.WriteString("    }\n")
		}
		sb.WriteString("}\n\n")
	}

	return sb.String()
}

// RenderCheckHAProxyScript renders the cross-container health & drain script executed by Keepalived.
func RenderCheckHAProxyScript(cfg *config.Config) string {
	dataDir := strings.TrimRight(cfg.LBDataDir, "/")
	if dataDir == "" {
		dataDir = "/etc/kt-lb"
	}
	bind := strings.TrimSpace(cfg.LBStatsBind)
	if bind == "" {
		bind = "127.0.0.1"
	}
	port := cfg.LBStatsPort
	if port <= 0 {
		port = 8404
	}
	return fmt.Sprintf(`#!/bin/sh
# 由 kt 生成 —— Keepalived 跨容器健康检查与维护排空脚本
VIP_NAME="${1:-all}"
DRAIN_DIR="%s/keepalived"
if [ -f "${DRAIN_DIR}/drain.all" ] || [ -f "${DRAIN_DIR}/drain.${VIP_NAME}" ]; then
  exit 1
fi
HOST="%s"
PORT="%d"
URL="http://${HOST}:${PORT}/healthz"
if command -v curl >/dev/null 2>&1; then
  curl -fsS --noproxy '*' --max-time 2 "$URL" >/dev/null 2>&1
  exit $?
fi
if command -v wget >/dev/null 2>&1; then
  http_proxy= https_proxy= HTTP_PROXY= HTTPS_PROXY= all_proxy= ALL_PROXY= wget -qO- -T 2 "$URL" >/dev/null 2>&1
  exit $?
fi
if command -v nc >/dev/null 2>&1; then
  printf 'GET /healthz HTTP/1.0\r\nHost: %%s\r\n\r\n' "$HOST" | nc -w 2 "$HOST" "$PORT" 2>/dev/null | grep -qi '200 OK'
  exit $?
fi
if [ -x /bin/bash ]; then
  /bin/bash -c "exec 3<>/dev/tcp/${HOST}/${PORT}; printf 'GET /healthz HTTP/1.0\r\nHost: ${HOST}\r\n\r\n' >&3; head -n 1 <&3 | grep -qi '200 OK'" >/dev/null 2>&1
  exit $?
fi
# 最终兜底：检查 /proc/net/tcp 中是否有 LISTEN 状态的目标端口（十六进制）
HEX_PORT=$(printf '%%04X' "$PORT")
awk -v p=":${HEX_PORT}" '$2 ~ p"$" && $4 == "0A" {found=1} END {exit !found}' /proc/net/tcp
`, dataDir, bind, port)
}

// RenderSysctlLBConf renders kernel parameters required for VIP binding and forwarding.
func RenderSysctlLBConf() string {
	return `# 由 kt 生成 —— 高可用 LB 所需内核参数
net.ipv4.ip_nonlocal_bind = 1
net.ipv4.ip_forward = 1
`
}

// RenderHAProxySystemdUnit renders kt-lb-haproxy.service for containerd (ctr) or docker.
func RenderHAProxySystemdUnit(runtime, binPath string, cfg *config.Config) string {
	dataDir := strings.TrimRight(cfg.LBDataDir, "/")
	img := NormalizeImageRef(cfg.LBHAProxyImage)
	nofile := cfg.LBMaxConn*2 + 1024
	if nofile < 65536 {
		nofile = 65536
	}
	if runtime == "docker" {
		if binPath == "" {
			binPath = "/usr/bin/docker"
		}
		return fmt.Sprintf(`[Unit]
Description=kt-lb HAProxy (docker)
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service

[Service]
Type=simple
Restart=always
RestartSec=2
LimitNOFILE=%d
ExecStartPre=-%s rm -f %s
ExecStart=%s run --rm --name %s --network host --user 0 --ulimit nofile=%d:%d -v %s/haproxy:/usr/local/etc/haproxy:ro %s haproxy -W -db -f /usr/local/etc/haproxy/haproxy.cfg
ExecReload=%s kill -s USR2 %s
ExecStop=-%s stop -t 5 %s
TimeoutStopSec=15

[Install]
WantedBy=multi-user.target
`, nofile, binPath, lbHAProxyCTRName, binPath, lbHAProxyCTRName, nofile, nofile, dataDir, img, binPath, lbHAProxyCTRName, binPath, lbHAProxyCTRName)
	}

	if binPath == "" {
		binPath = "/usr/bin/ctr"
	}
	ns := cfg.LBContainerdNS
	return fmt.Sprintf(`[Unit]
Description=kt-lb HAProxy (containerd/%s)
After=network-online.target containerd.service
Wants=network-online.target
Requires=containerd.service

[Service]
Type=simple
Restart=always
RestartSec=2
LimitNOFILE=%d
ExecStartPre=-%s -n %s task kill -s SIGKILL %s
ExecStartPre=-%s -n %s task rm -f %s
ExecStartPre=-%s -n %s container rm %s
ExecStart=%s -n %s run --rm --net-host --user 0 --cap-add CAP_SYS_RESOURCE --mount type=bind,src=%s/haproxy,dst=/usr/local/etc/haproxy,options=rbind:ro %s %s haproxy -W -db -f /usr/local/etc/haproxy/haproxy.cfg
ExecReload=%s -n %s task kill -s SIGUSR2 %s
ExecStop=-%s -n %s task kill -s SIGTERM %s
ExecStopPost=-%s -n %s task rm -f %s
ExecStopPost=-%s -n %s container rm %s
TimeoutStopSec=15

[Install]
WantedBy=multi-user.target
`, ns, nofile, binPath, ns, lbHAProxyCTRName, binPath, ns, lbHAProxyCTRName, binPath, ns, lbHAProxyCTRName, binPath, ns, dataDir, img, lbHAProxyCTRName, binPath, ns, lbHAProxyCTRName, binPath, ns, lbHAProxyCTRName, binPath, ns, lbHAProxyCTRName, binPath, ns, lbHAProxyCTRName)
}

// RenderKeepalivedSystemdUnit renders kt-lb-keepalived.service for containerd (ctr) or docker.
func RenderKeepalivedSystemdUnit(runtime, binPath string, cfg *config.Config) string {
	dataDir := strings.TrimRight(cfg.LBDataDir, "/")
	img := NormalizeImageRef(cfg.LBKeepalivedImage)
	if runtime == "docker" {
		if binPath == "" {
			binPath = "/usr/bin/docker"
		}
		return fmt.Sprintf(`[Unit]
Description=kt-lb Keepalived (docker)
After=network-online.target docker.service %s
Wants=network-online.target
Requires=docker.service

[Service]
Type=simple
Restart=always
RestartSec=2
ExecStartPre=-%s rm -f %s
ExecStart=%s run --rm --name %s --network host --privileged --user 0 --entrypoint keepalived -v %s/keepalived:%s/keepalived:ro %s --dont-fork --log-console --log-detail --use-file %s/keepalived/keepalived.conf
ExecReload=%s kill -s HUP %s
ExecStop=-%s stop -t 5 %s
TimeoutStopSec=15

[Install]
WantedBy=multi-user.target
`, lbHAProxyUnitName, binPath, lbKeepalivedCTRName, binPath, lbKeepalivedCTRName, dataDir, dataDir, img, dataDir, binPath, lbKeepalivedCTRName, binPath, lbKeepalivedCTRName)
	}

	if binPath == "" {
		binPath = "/usr/bin/ctr"
	}
	ns := cfg.LBContainerdNS
	return fmt.Sprintf(`[Unit]
Description=kt-lb Keepalived (containerd/%s)
After=network-online.target containerd.service %s
Wants=network-online.target
Requires=containerd.service

[Service]
Type=simple
Restart=always
RestartSec=2
ExecStartPre=-%s -n %s task kill -s SIGKILL %s
ExecStartPre=-%s -n %s task rm -f %s
ExecStartPre=-%s -n %s container rm %s
ExecStart=%s -n %s run --rm --net-host --privileged --user 0 --mount type=bind,src=%s/keepalived,dst=%s/keepalived,options=rbind:ro %s %s keepalived --dont-fork --log-console --log-detail --use-file %s/keepalived/keepalived.conf
ExecReload=%s -n %s task kill -s SIGHUP %s
ExecStop=-%s -n %s task kill -s SIGTERM %s
ExecStopPost=-%s -n %s task rm -f %s
ExecStopPost=-%s -n %s container rm %s
TimeoutStopSec=15

[Install]
WantedBy=multi-user.target
`, ns, lbHAProxyUnitName, binPath, ns, lbKeepalivedCTRName, binPath, ns, lbKeepalivedCTRName, binPath, ns, lbKeepalivedCTRName, binPath, ns, dataDir, dataDir, img, lbKeepalivedCTRName, dataDir, binPath, ns, lbKeepalivedCTRName, binPath, ns, lbKeepalivedCTRName, binPath, ns, lbKeepalivedCTRName, binPath, ns, lbKeepalivedCTRName)
}

// BuildL7CertPEM reads local PEM or cert+key assets and validates PEM markers.
func BuildL7CertPEM(rootDir string, tlsCfg config.LBL7TLSConfig) ([]byte, error) {
	if strings.TrimSpace(tlsCfg.PEMFile) != "" {
		b, err := readLocalAsset(rootDir, tlsCfg.PEMFile)
		if err != nil {
			return nil, fmt.Errorf("读取 TLS PEM 文件 %s 失败: %w", tlsCfg.PEMFile, err)
		}
		if !bytes.Contains(b, []byte("BEGIN CERTIFICATE")) || !bytes.Contains(b, []byte("PRIVATE KEY")) {
			return nil, fmt.Errorf("TLS PEM 文件 %s 缺少证书或私钥块", tlsCfg.PEMFile)
		}
		return ensureTrailingNewlineBytes(b), nil
	}
	certB, err := readLocalAsset(rootDir, tlsCfg.CertFile)
	if err != nil {
		return nil, fmt.Errorf("读取 TLS 证书 %s 失败: %w", tlsCfg.CertFile, err)
	}
	keyB, err := readLocalAsset(rootDir, tlsCfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("读取 TLS 私钥 %s 失败: %w", tlsCfg.KeyFile, err)
	}
	if !bytes.Contains(certB, []byte("BEGIN CERTIFICATE")) {
		return nil, fmt.Errorf("TLS 证书 %s 不是有效 PEM 格式", tlsCfg.CertFile)
	}
	if !bytes.Contains(keyB, []byte("PRIVATE KEY")) {
		return nil, fmt.Errorf("TLS 私钥 %s 不是有效 PEM 格式", tlsCfg.KeyFile)
	}
	var buf bytes.Buffer
	buf.Write(ensureTrailingNewlineBytes(certB))
	buf.Write(ensureTrailingNewlineBytes(keyB))
	return buf.Bytes(), nil
}

func ensureTrailingNewlineBytes(b []byte) []byte {
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	if len(b) > 0 && b[len(b)-1] != '\n' {
		return append(b, '\n')
	}
	return b
}

// ParseHAProxyCSVStats parses HAProxy /stats;csv output (tolerating leading HTTP headers).
func ParseHAProxyCSVStats(raw string) []HAProxyStatRow {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(raw, "\n")
	hdrIdx := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "# pxname,") {
			hdrIdx = i
			break
		}
	}
	if hdrIdx < 0 {
		return nil
	}
	cleaned := strings.TrimPrefix(lines[hdrIdx], "# ") + "\n" + strings.Join(lines[hdrIdx+1:], "\n")
	r := csv.NewReader(strings.NewReader(cleaned))
	r.FieldsPerRecord = -1
	hdr, err := r.Read()
	if err != nil {
		return nil
	}
	col := make(map[string]int, len(hdr))
	for i, h := range hdr {
		col[strings.TrimSpace(h)] = i
	}
	get := func(rec []string, key string) string {
		idx, ok := col[key]
		if !ok || idx >= len(rec) {
			return ""
		}
		return strings.TrimSpace(rec[idx])
	}

	var rows []HAProxyStatRow
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil || len(rec) < 2 {
			continue
		}
		px := get(rec, "pxname")
		sv := get(rec, "svname")
		if px == "" || px == "kt_lb_stats" {
			continue
		}
		rows = append(rows, HAProxyStatRow{
			PxName: px,
			SvName: sv,
			Status: get(rec, "status"),
			SCur:   get(rec, "scur"),
			STot:   get(rec, "stot"),
			Bin:    get(rec, "bin"),
			Bout:   get(rec, "bout"),
			Chk:    get(rec, "check_status"),
			ChkDur: get(rec, "check_duration"),
			Weight: get(rec, "weight"),
		})
	}
	return rows
}

func sanitizeLBName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "default"
	}
	return lbSanitizeRe.ReplaceAllString(s, "_")
}

func extractLBStatsCSV(stdout string) string {
	const begin = "===KT_LB_STATS_BEGIN==="
	const end = "===KT_LB_STATS_END==="
	i := strings.Index(stdout, begin)
	if i < 0 {
		return ""
	}
	rest := stdout[i+len(begin):]
	j := strings.Index(rest, end)
	if j >= 0 {
		rest = rest[:j]
	}
	return strings.TrimSpace(rest)
}

func lbListenPorts(cfg *config.Config) []string {
	seen := make(map[int]bool)
	var out []string
	add := func(p int) {
		if p > 0 && !seen[p] {
			seen[p] = true
			out = append(out, strconv.Itoa(p))
		}
	}
	for _, s := range cfg.LBL4Services {
		add(s.ListenPort)
	}
	for _, s := range cfg.LBL7Services {
		add(s.ListenPort)
	}
	if cfg.LBStatsPort > 0 {
		add(cfg.LBStatsPort)
	}
	return out
}

func lbVIPProbeArg(vips []config.EffectiveLBVIP) string {
	var parts []string
	for _, v := range vips {
		parts = append(parts, fmt.Sprintf("%s:%s:%s", v.Name, v.Address, v.Interface))
	}
	return strings.Join(parts, " ")
}

func selectLBRuntime(cfg *config.Config, probe map[string]string) (runtime, binPath string, err error) {
	want := cfg.LBRuntime
	if want == "" {
		want = "auto"
	}
	ctrOK := probe["containerd_active"] == "active" && probe["ctr_bin"] != "" && probe["ctr_bin"] != "none"
	dockerOK := probe["docker_active"] == "active" && probe["docker_bin"] != "" && probe["docker_bin"] != "none"

	switch want {
	case "containerd":
		if !ctrOK {
			return "", "", fmt.Errorf("未检测到运行中的 containerd/ctr（containerd=%s, ctr=%s）", probe["containerd_active"], probe["ctr_bin"])
		}
		return "containerd", probe["ctr_bin"], nil
	case "docker":
		if !dockerOK {
			return "", "", fmt.Errorf("未检测到运行中的 docker（docker=%s, bin=%s）", probe["docker_active"], probe["docker_bin"])
		}
		return "docker", probe["docker_bin"], nil
	default: // auto
		if ctrOK {
			return "containerd", probe["ctr_bin"], nil
		}
		if dockerOK {
			return "docker", probe["docker_bin"], nil
		}
		return "", "", fmt.Errorf("未检测到运行中的 containerd 或 docker")
	}
}
