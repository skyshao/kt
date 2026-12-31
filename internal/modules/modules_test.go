package modules

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kt/internal/config"
	"kt/internal/vault"
)

func TestParseSectionsAndEvaluators(t *testing.T) {
	raw := `
===KT_SECTION:time===
timezone=Asia/Shanghai
local_clock=2026-12-10 23:00:00 +0800
ntp_family=chrony
ntp_service=chronyd
ntp_active=active
ntp_enabled=enabled
ntp_synced=yes
ntp_offset_sec=0.001234
ntp_conf=/etc/chrony.conf
ntp_conf_servers=ntp.aliyun.com
ntp_sources=203.107.6.88
===KT_SECTION:runtime===
cgroup_version=v2
containerd_bin=/usr/bin/containerd
containerd_ver=1.7.14
containerd_major=1
containerd_active=active
containerd_conf=/etc/containerd/config.toml
containerd_conf_version=2
cri_style=v1
systemd_cgroup=false
config_path=/etc/containerd/certs.d
sandbox_image=registry.k8s.io/pause:3.10
certs_d=yes
docker_bin=none
kubelet_bin=none
kubeconfig=no
===KT_SECTION:ports===
conflict_ports=
ip_local_port_range=1024-65535
firewall=inactive
`
	sections, _ := ParseSections(raw)
	cfg := config.DefaultConfig()
	cfg.TimeNTPUpstreams = []string{"ntp.aliyun.com"}
	h := config.Host{Name: "node1", Addr: "10.0.0.1", Groups: []string{"k8s_worker", "all"}}
	inv := &config.Inventory{Hosts: []config.Host{h}}

	tFindings, ti := EvaluateTime(h, sections["time"], cfg, inv)
	if ti.Family != "chrony" || len(tFindings) != 5 {
		t.Fatalf("unexpected time evaluation: ti=%+v findings=%+v", ti, tFindings)
	}
	for _, f := range tFindings {
		if f.Level != "ok" {
			t.Fatalf("expected all time findings ok, got %+v", f)
		}
	}

	rFindings, ri := EvaluateRuntime(h, sections["runtime"], nil, cfg, nil)
	if ri.Containerd != "1.7.14" {
		t.Fatalf("unexpected runtime info: %+v", ri)
	}
	foundFail := false
	for _, f := range rFindings {
		if f.Item == "SystemdCgroup" && f.Level == "fail" {
			foundFail = true
		}
	}
	if !foundFail {
		t.Fatalf("expected SystemdCgroup=false to produce fail, got %+v", rFindings)
	}

	pFindings, _ := EvaluatePorts(h, sections["ports"], cfg)
	npFail := false
	for _, f := range pFindings {
		if f.Item == "NodePort 冲突" && f.Level == "fail" {
			npFail = true
		}
	}
	if !npFail {
		t.Fatalf("expected ip_local_port_range 1024-65535 to trigger NodePort fail, got %+v", pFindings)
	}
}

func TestTemplatesPatchAndDockerMerge(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.TimeNTPUpstreams = []string{"10.0.0.10"}
	cfg.RuntimeSandboxImage = "harbor.rise.io/k8s/pause:3.10"
	cfg.RuntimeDockerDataRoot = "/data/docker"
	cfg.RuntimeRegistryHost = "harbor.rise.io"
	cfg.RuntimeRegistryPlainHTTP = true

	h := config.Host{Name: "master1", Addr: "10.0.0.11"}
	inv := &config.Inventory{Hosts: []config.Host{h}}

	chrony := RenderChronyConf(h, cfg, inv, "r1")
	if !strings.Contains(chrony, "server 10.0.0.10 iburst minpoll 4 maxpoll 6") {
		t.Fatalf("unexpected chrony.conf:\n%s", chrony)
	}
	cfgLocal := *cfg
	cfgLocal.TimeNTPMode = "local"
	chronyLocal := RenderChronyConf(h, &cfgLocal, inv, "r1")
	if !strings.Contains(chronyLocal, "minpoll 4 maxpoll 6") {
		t.Fatalf("expected local chrony.conf to include minpoll 4 maxpoll 6:\n%s", chronyLocal)
	}
	cfgPub := *cfg
	cfgPub.TimeNTPUpstreams = []string{"ntp.aliyun.com"}
	chronyPub := RenderChronyConf(h, &cfgPub, inv, "r1")
	if !strings.Contains(chronyPub, "server ntp.aliyun.com iburst\n") || strings.Contains(chronyPub, "minpoll 4 maxpoll 6") {
		t.Fatalf("expected public domain chrony.conf without fast poll:\n%s", chronyPub)
	}
	ntpd := RenderNTPConf(h, cfg, inv, "r1")
	if !strings.Contains(ntpd, "server 10.0.0.10 iburst") {
		t.Fatalf("unexpected ntp.conf:\n%s", ntpd)
	}
	ts := RenderTimesyncdConf(h, cfg, inv, "r1")
	if !strings.Contains(ts, "NTP=10.0.0.10") {
		t.Fatalf("unexpected timesyncd.conf:\n%s", ts)
	}

	v1 := RenderContainerdV1(cfg, "r1")
	if !strings.Contains(v1, "version = 2") || !strings.Contains(v1, "SystemdCgroup = true") {
		t.Fatalf("unexpected v1 config:\n%s", v1)
	}
	v2 := RenderContainerdV2(cfg, "r1")
	if !strings.Contains(v2, "version = 3") || !strings.Contains(v2, "io.containerd.cri.v1.images") {
		t.Fatalf("unexpected v2 config:\n%s", v2)
	}

	ledger := &vault.Ledger{
		RegistryCredentials: map[string]vault.RegistryCredential{
			"harbor.rise.io": {Username: "admin", Password: "secret"},
		},
	}
	regs := ResolveEffectiveRegistries(cfg, ledger)
	ht := RenderHostsTOML(regs[0], "/etc/containerd/certs.d", "r1")
	if !strings.Contains(ht, `authorization = "Basic YWRtaW46c2VjcmV0"`) {
		t.Fatalf("unexpected hosts.toml:\n%s", ht)
	}

	origToml := `
[plugins."io.containerd.grpc.v1.cri".registry]
  [plugins."io.containerd.grpc.v1.cri".registry.mirrors]
    [plugins."io.containerd.grpc.v1.cri".registry.mirrors."docker.io"]
      endpoint = ["https://mirror.example.com"]
[other]
  foo = "bar"
`
	patched, changed := PatchContainerdConfigPath(origToml, "/etc/containerd/certs.d", "1")
	if !changed || strings.Contains(patched, "registry.mirrors") || !strings.Contains(patched, `config_path = "/etc/containerd/certs.d"`) || !strings.Contains(patched, `foo = "bar"`) {
		t.Fatalf("unexpected PatchContainerdConfigPath:\n%s", patched)
	}

	origJSON := `{"storage-driver": "overlay2", "exec-opts": ["native.cgroupdriver=cgroupfs", "other=1"]}`
	merged, mChanged, err := MergeDockerDaemonJSON(origJSON, cfg)
	if err != nil || !mChanged {
		t.Fatalf("MergeDockerDaemonJSON failed: changed=%v err=%v", mChanged, err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(merged), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["storage-driver"] != "overlay2" || parsed["data-root"] != "/data/docker" {
		t.Fatalf("unexpected merged docker daemon.json: %s", merged)
	}
}

func TestWriteReportAndOverview(t *testing.T) {
	tmp := t.TempDir()
	reports := []HostReport{
		{
			Name: "node1",
			Addr: "10.0.0.1",
			Findings: []Finding{
				{Module: "time", Host: "node1", Level: "ok", Item: "时区", Detail: "Asia/Shanghai"},
				{Module: "ports", Host: "node1", Level: "fail", Item: "NodePort 冲突", Detail: "重叠"},
			},
			TimeInfo: TimeInfo{Family: "chrony"},
		},
	}
	mdPath, jsonPath, fails, warns, err := WriteReport(tmp, "20261210-120000", "check", "测试报告", reports, map[string]string{"time": "时区与时间同步"})
	if err != nil {
		t.Fatal(err)
	}
	if fails != 1 || warns != 0 {
		t.Fatalf("unexpected counts: fails=%d warns=%d", fails, warns)
	}
	if _, err := os.Stat(mdPath); err != nil {
		t.Fatalf("missing md report: %v", err)
	}
	jBytes, err := os.ReadFile(filepath.Clean(jsonPath))
	if err != nil || !strings.Contains(string(jBytes), `"run_id": "20261210-120000"`) {
		t.Fatalf("unexpected summary json: %s, err=%v", jBytes, err)
	}
	ov := RenderOverview(reports, "reports/prep-report-20261210-120000.md", false)
	if !strings.Contains(ov, "NO-GO") || !strings.Contains(ov, "node1") {
		t.Fatalf("unexpected overview:\n%s", ov)
	}
}

func TestEvaluateTimeChronyTrackingFallback(t *testing.T) {
	cfg := config.DefaultConfig()
	h := config.Host{Name: "node1", Addr: "10.0.0.1", Groups: []string{"k8s_worker", "all"}}
	inv := &config.Inventory{Hosts: []config.Host{h}}
	probe := map[string]string{
		"timezone":         cfg.Timezone,
		"ntp_family":       "chrony",
		"ntp_service":      "chronyd",
		"ntp_active":       "active",
		"ntp_enabled":      "enabled",
		"ntp_synced":       "unknown",
		"ntp_offset_sec":   "0.000500",
		"ntp_conf_servers": "10.0.0.10",
		"ntp_sources":      "10.0.0.10",
		"chrony_leap":      "Normal",
		"chrony_ref":       "10.0.0.10",
	}
	fs, _ := EvaluateTime(h, probe, cfg, inv)
	foundSyncOK := false
	for _, f := range fs {
		if f.Item == "同步状态" && f.Level == "ok" && strings.Contains(f.Detail, "chrony Leap=Normal, Ref=10.0.0.10") {
			foundSyncOK = true
		}
	}
	if !foundSyncOK {
		t.Fatalf("expected chrony Leap=Normal fallback to mark sync ok, got %+v", fs)
	}
}
