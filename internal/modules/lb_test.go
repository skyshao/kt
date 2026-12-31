package modules

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kt/internal/config"
)

func TestNormalizeImageRef(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"haproxy:2.9-alpine", "docker.io/library/haproxy:2.9-alpine"},
		{"osixia/keepalived:2.0.20", "docker.io/osixia/keepalived:2.0.20"},
		{"docker.io/library/haproxy:2.9-alpine", "docker.io/library/haproxy:2.9-alpine"},
		{"harbor.rise.io/infra/haproxy:2.9", "harbor.rise.io/infra/haproxy:2.9"},
		{"localhost:5000/haproxy:latest", "localhost:5000/haproxy:latest"},
	}
	for _, tc := range cases {
		if got := NormalizeImageRef(tc.in); got != tc.want {
			t.Fatalf("NormalizeImageRef(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRenderHAProxyKeepalivedAndUnits(t *testing.T) {
	invPath := filepath.Join(t.TempDir(), "hosts.yml")
	invYAML := `all:
  children:
    k8s_master:
      hosts:
        master1: { ansible_host: 10.50.1.11 }
        master2: { ansible_host: 10.50.1.12, lb_priority: 150 }
        master3: { ansible_host: 10.50.1.13 }
    k8s_worker:
      hosts:
        worker1: { ansible_host: 10.50.1.21 }
`
	if err := os.WriteFile(invPath, []byte(invYAML), 0644); err != nil {
		t.Fatal(err)
	}
	inv, err := config.LoadInventory(invPath)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.LBEnabled = true
	cfg.LBVIP = "10.50.1.250"
	cfg.LBVIPs = []config.LBVIPConfig{
		{Name: "biz", Address: "10.50.1.251", Prefix: 24, VRID: 52, AuthPass: "bizpass1"},
	}
	cfg.LBL4Services = []config.LBL4Service{
		{
			Name:          "k8s-apiserver",
			ListenPort:    16443,
			Balance:       "roundrobin",
			BackendsGroup: "k8s_master",
			BackendPort:   6443,
			Check:         "tcp",
			TimeoutClient: "4h",
			TimeoutServer: "4h",
		},
		{
			Name:          "pg",
			VIP:           "biz",
			ListenPort:    5432,
			Balance:       "leastconn",
			Backends:      []string{"pg1 10.50.1.51:5432", "10.50.1.52:5432"},
			Check:         "http",
			CheckPath:     "/health",
			ProxyProtocol: true,
		},
	}
	cfg.LBL7Services = []config.LBL7Service{
		{
			Name:          "web-http",
			VIP:           "biz",
			ListenPort:    80,
			RedirectHTTPS: false,
			Routes: []config.LBL7Route{
				{Name: "api", Host: "app.internal", PathPrefix: "/api", Backends: []string{"10.50.1.71:8080"}},
				{Name: "wild", Host: "*.internal", Backends: []string{"10.50.1.72:8080"}},
				{Name: "def", Default: true, Backends: []string{"10.50.1.80:80"}},
			},
		},
		{
			Name:       "web-https",
			VIP:        "biz",
			ListenPort: 443,
			HTTPS:      true,
			TLS:        &config.LBL7TLSConfig{PEMFile: "dummy.pem"},
			Routes: []config.LBL7Route{
				{Name: "app", Host: "app.internal", Backends: []string{"10.50.1.71:8080"}},
			},
		},
	}

	clusterHosts, err := inv.MatchHosts(cfg.LBGroup)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateLBWithInventory(cfg, inv, clusterHosts); err != nil {
		t.Fatalf("ValidateLBWithInventory failed: %v", err)
	}
	workerHosts, _ := inv.MatchHosts("k8s_worker")
	if err := ValidateLBWithInventory(cfg, inv, workerHosts); err == nil {
		t.Fatalf("expected non-lb_group target rejection")
	}

	effVIPs, err := cfg.ResolveLBVIPs()
	if err != nil || len(effVIPs) != 2 {
		t.Fatalf("expected 2 VIPs, got %+v err=%v", effVIPs, err)
	}
	certPaths := map[string][]string{"web-https": {"/usr/local/etc/haproxy/certs/web-https.pem"}}
	haCfg, err := RenderHAProxyCfg(clusterHosts[0], cfg, inv, effVIPs, certPaths, "r1")
	if err != nil {
		t.Fatalf("RenderHAProxyCfg failed: %v", err)
	}
	for _, must := range []string{
		"listen kt_lb_stats",
		"monitor-uri /healthz",
		"bind *:16443",
		"server master1 10.50.1.11:6443",
		"bind 10.50.1.251:5432",
		"send-proxy-v2",
		"option httpchk GET /health",
		"frontend l7_web-http",
		"req.hdr(host),field(1,:),lower -m str app.internal",
		"path_beg /api",
		"req.hdr(host),field(1,:),lower -m end .internal",
		"default_backend l7_web-http_def",
		"bind 10.50.1.251:443 ssl crt /usr/local/etc/haproxy/certs/web-https.pem",
	} {
		if !strings.Contains(haCfg, must) {
			t.Fatalf("haproxy.cfg missing %q:\n%s", must, haCfg)
		}
	}

	resolvedVIPs, err := ResolveHostLBVIPs(cfg, "eth0", 24)
	if err != nil {
		t.Fatal(err)
	}
	kaCfg := RenderKeepalivedConf(clusterHosts[0], clusterHosts, cfg, resolvedVIPs, "r1")
	for _, must := range []string{
		"state BACKUP",
		"nopreempt",
		"unicast_src_ip 10.50.1.11",
		"10.50.1.12",
		"10.50.1.13",
		"virtual_router_id 51",
		"virtual_router_id 52",
		"10.50.1.250/24 dev eth0",
		"10.50.1.251/24 dev eth0",
		"check_haproxy.sh primary",
		"check_haproxy.sh biz",
	} {
		if !strings.Contains(kaCfg, must) {
			t.Fatalf("keepalived.conf missing %q:\n%s", must, kaCfg)
		}
	}
	if strings.Contains(kaCfg, "weight ") {
		t.Fatalf("nopreempt keepalived.conf must omit weight:\n%s", kaCfg)
	}
	if p := ResolveHostLBPriority(clusterHosts[1], clusterHosts, cfg); p != 150 {
		t.Fatalf("expected host var lb_priority=150, got %d", p)
	}
	if p := ResolveHostLBPriority(clusterHosts[2], clusterHosts, cfg); p != 100 {
		t.Fatalf("expected computed lb_priority=100, got %d", p)
	}

	chkScript := RenderCheckHAProxyScript(cfg)
	if !strings.Contains(chkScript, "drain.all") || !strings.Contains(chkScript, "/healthz") ||
		!strings.Contains(chkScript, "--noproxy '*'") || !strings.Contains(chkScript, "http_proxy= https_proxy=") {
		t.Fatalf("unexpected check_haproxy.sh:\n%s", chkScript)
	}

	mp := resolveLBManagedPaths("")
	if mp.DataDir != "/etc/kt-lb" {
		t.Fatalf("expected default DataDir /etc/kt-lb, got %q", mp.DataDir)
	}
	core := mp.CoreFiles()
	if len(core) != 6 {
		t.Fatalf("expected 6 managed core files, got %d: %v", len(core), core)
	}
	joined := strings.Join(core, "\n")
	for _, want := range []string{
		"/etc/systemd/system/kt-lb-haproxy.service",
		"/etc/systemd/system/kt-lb-keepalived.service",
		"/etc/kt-lb/haproxy/haproxy.cfg",
		"/etc/kt-lb/keepalived/keepalived.conf",
		"/etc/kt-lb/keepalived/check_haproxy.sh",
		"/etc/sysctl.d/99-kt-lb.conf",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("CoreFiles missing %q: %v", want, core)
		}
	}

	haCtr := RenderHAProxySystemdUnit("containerd", "/usr/bin/ctr", cfg)
	if !strings.Contains(haCtr, "ctr -n kt-lb run --rm --net-host --user 0 --cap-add CAP_SYS_RESOURCE") || !strings.Contains(haCtr, "LimitNOFILE=65536") || strings.Contains(haCtr, "--rlimit-nofile") || !strings.Contains(haCtr, "SIGUSR2") || !strings.Contains(haCtr, "task rm -f") {
		t.Fatalf("unexpected containerd haproxy unit:\n%s", haCtr)
	}
	kaCtr := RenderKeepalivedSystemdUnit("containerd", "/usr/bin/ctr", cfg)
	if !strings.Contains(kaCtr, "--privileged") || !strings.Contains(kaCtr, "SIGHUP") || !strings.Contains(kaCtr, "task rm -f") {
		t.Fatalf("unexpected containerd keepalived unit:\n%s", kaCtr)
	}
	kaDck := RenderKeepalivedSystemdUnit("docker", "/usr/bin/docker", cfg)
	if !strings.Contains(kaDck, "--entrypoint keepalived") || !strings.Contains(kaDck, "kill -s HUP") {
		t.Fatalf("unexpected docker keepalived unit:\n%s", kaDck)
	}
}

func TestBuildL7CertPEMAndStatsAndEvaluate(t *testing.T) {
	tmp := t.TempDir()
	certFile := filepath.Join(tmp, "tls.crt")
	keyFile := filepath.Join(tmp, "tls.key")
	_ = os.WriteFile(certFile, []byte("-----BEGIN CERTIFICATE-----\nABC\n-----END CERTIFICATE-----"), 0644)
	_ = os.WriteFile(keyFile, []byte("-----BEGIN PRIVATE KEY-----\nXYZ\n-----END PRIVATE KEY-----"), 0600)

	pemB, err := BuildL7CertPEM(tmp, config.LBL7TLSConfig{CertFile: "tls.crt", KeyFile: "tls.key"})
	if err != nil {
		t.Fatalf("BuildL7CertPEM failed: %v", err)
	}
	if !strings.Contains(string(pemB), "BEGIN CERTIFICATE") || !strings.Contains(string(pemB), "BEGIN PRIVATE KEY") {
		t.Fatalf("unexpected merged PEM:\n%s", pemB)
	}

	rawStats := "HTTP/1.0 200 OK\r\nContent-Type: text/plain\r\n\r\n" +
		"# pxname,svname,qcur,qmax,scur,smax,slim,stot,bin,bout,dreq,dresp,ereq,econ,eresp,wretr,wredis,status,weight,act,bck,chkfail,chkdown,lastchg,downtime,qlimit,pid,iid,sid,throttle,lbtot,tracked,type,rate,rate_lim,rate_max,check_status,check_code,check_duration\n" +
		"kt_lb_stats,FRONTEND,,,1,1,,5,10,20,,,,,,,,OPEN,,,,,,,,1,1,0,,,,0,,,,,,\n" +
		"l4_k8s-apiserver,master1,,,2,5,,100,1000,2000,,,,,,,,UP,1,1,0,0,0,50,0,,1,2,1,,,,2,,,,L4OK,,1\n" +
		"l4_k8s-apiserver,BACKEND,,,2,5,,100,1000,2000,,,,,,,,UP,1,1,0,0,0,50,0,,1,2,0,,,,1,,,,,,\n"
	rows := ParseHAProxyCSVStats(rawStats)
	if len(rows) != 2 || rows[0].PxName != "l4_k8s-apiserver" || rows[0].Status != "UP" {
		t.Fatalf("unexpected parsed stats: %+v", rows)
	}

	// EvaluateLB distinguishes cluster-owned VIP vs real LAN conflict
	cfg := config.DefaultConfig()
	cfg.LBEnabled = true
	cfg.LBVIP = "10.50.1.250"
	h := config.Host{Name: "master2", Addr: "10.50.1.12", Groups: []string{"k8s_master"}}
	probe := map[string]string{
		"containerd_active":      "active",
		"ctr_bin":                "/usr/bin/ctr",
		"ctr_haproxy_image":      "yes",
		"ctr_keepalived_image":   "yes",
		"detected_iface":         "eth0",
		"detected_prefix":        "24",
		"ip_nonlocal_bind":       "1",
		"port_conflicts":         "",
		"arping_conflicts":       "primary(10.50.1.250)",
		"haproxy_unit_active":    "active",
		"keepalived_unit_active": "active",
		"haproxy_healthz":        "ok",
		"drain_flags":            "all",
	}
	fsOwned, _ := EvaluateLB(h, probe, cfg, nil, map[string][]string{"primary": {"master1"}})
	for _, f := range fsOwned {
		if f.Level == "fail" {
			t.Fatalf("expected cluster-owned VIP not to fail, got: %+v", f)
		}
	}
	fsConflict, _ := EvaluateLB(h, probe, cfg, nil, map[string][]string{})
	hasConflictFail := false
	for _, f := range fsConflict {
		if f.Item == "VIP 地址冲突" && f.Level == "fail" {
			hasConflictFail = true
		}
	}
	if !hasConflictFail {
		t.Fatalf("expected non-cluster ARP reply to fail: %+v", fsConflict)
	}

	table := RenderLBStatusTable(&LBClusterStatus{
		VIPs: []LBVIPStatus{{Name: "primary", Address: "10.50.1.250", VRID: 51, Holders: []string{"master1", "master2"}, State: "SPLIT-BRAIN"}},
		Nodes: []LBNodeStatus{{
			Host: "master1", Addr: "10.50.1.11", Runtime: "containerd",
			HAProxyUnit: "active", HAProxyHealthz: "ok", KeepalivedUnit: "active",
			HeldVIPs: []string{"primary"}, DrainFlags: []string{"all"}, Stats: rows,
		}},
	}, false)
	if !strings.Contains(table, "SPLIT-BRAIN") || !strings.Contains(table, "l4_k8s-apiserver") {
		t.Fatalf("unexpected status table:\n%s", table)
	}
}
