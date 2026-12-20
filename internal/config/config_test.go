package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func hostNames(hs []Host) []string {
	out := make([]string, len(hs))
	for i, h := range hs {
		out[i] = h.Name
	}
	return out
}

func TestLoadInventoryAndMatchPatterns(t *testing.T) {
	invPath := filepath.Join("..", "..", "inventory", "hosts.yml.example")
	inv, err := LoadInventory(invPath)
	if err != nil {
		t.Fatalf("LoadInventory failed: %v", err)
	}
	if len(inv.Hosts) != 3 {
		t.Fatalf("expected 3 hosts, got %d (%v)", len(inv.Hosts), hostNames(inv.Hosts))
	}

	cases := []struct {
		pattern string
		want    []string
	}{
		{"all", []string{"master1", "node2", "node3"}},
		{"k8s_worker", []string{"node2", "node3"}},
		{"all:!node2", []string{"master1", "node3"}},
		{"k8s_worker:&node3", []string{"node3"}},
		{"k8s_worker:&node*", []string{"node2", "node3"}},
		{"master1,node3", []string{"master1", "node3"}},
		{"!master1", []string{"node2", "node3"}},
	}

	for _, tc := range cases {
		matched, err := inv.MatchHosts(tc.pattern)
		if err != nil {
			t.Fatalf("MatchHosts(%q) error: %v", tc.pattern, err)
		}
		got := hostNames(matched)
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("MatchHosts(%q): got %v, want %v", tc.pattern, got, tc.want)
		}
	}
}

func TestLoadRepoConfigAndValidate(t *testing.T) {
	root := filepath.Join("..", "..")
	cfg, err := LoadConfig(root)
	if err != nil {
		t.Fatalf("LoadConfig(%s) failed: %v", root, err)
	}
	if len(cfg.LoadedFiles) < 7 {
		t.Fatalf("expected >=7 group_vars files loaded, got %v", cfg.LoadedFiles)
	}
	if cfg.Timezone != "Asia/Shanghai" {
		t.Fatalf("unexpected timezone: %q", cfg.Timezone)
	}
	if !cfg.ImagesCopyAll || !cfg.ImagesInsecure || cfg.ImagesLoadMode != "auto" {
		t.Fatalf("unexpected images config: copyAll=%v insecure=%v loadMode=%q", cfg.ImagesCopyAll, cfg.ImagesInsecure, cfg.ImagesLoadMode)
	}
	if cfg.SyncTransport != "auto" || cfg.SyncForks != 3 || cfg.DiskFS != "xfs" || cfg.ExecDefaultForks != 50 {
		t.Fatalf("unexpected sync/disk/exec defaults: %+v", cfg)
	}
	if cfg.LBGroup != "k8s_master" || cfg.LBContainerdNS != "kt-lb" || len(cfg.LBL4Services) != 1 || cfg.LBL4Services[0].ListenPort != 16443 {
		t.Fatalf("unexpected lb defaults: group=%q ns=%q l4=%+v", cfg.LBGroup, cfg.LBContainerdNS, cfg.LBL4Services)
	}
}

func TestLBConfigValidation(t *testing.T) {
	// Single VIP + Multi-VIP resolution
	cfg := DefaultConfig()
	cfg.LBEnabled = true
	cfg.LBVIP = "10.50.1.250/24"
	cfg.LBL4Services = []LBL4Service{{Name: "k8s-api", ListenPort: 16443, BackendsGroup: "k8s_master", BackendPort: 6443}}
	vips, err := cfg.ResolveLBVIPs()
	if err != nil || len(vips) != 1 || vips[0].Address != "10.50.1.250" || vips[0].Prefix != 24 {
		t.Fatalf("unexpected single VIP resolution: %+v err=%v", vips, err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid LB config, got: %v", err)
	}

	// K8s 6443 port guard on k8s_master
	badPort := *cfg
	badPort.LBL4Services = []LBL4Service{{Name: "k8s-api", ListenPort: 6443, BackendsGroup: "k8s_master", BackendPort: 6443}}
	if err := badPort.Validate(); err == nil {
		t.Fatalf("expected 6443 co-location port conflict error")
	}

	// nopreempt + non-zero weight trap
	badWeight := *cfg
	badWeight.LBPreempt = false
	badWeight.LBCheckWeight = -20
	if err := badWeight.Validate(); err == nil {
		t.Fatalf("expected nopreempt + weight != 0 rejection")
	}

	// Multi-VIP with duplicate VRID
	dupVRID := *cfg
	dupVRID.LBVIPs = []LBVIPConfig{{Name: "biz", Address: "10.50.1.251", VRID: 51}}
	if err := dupVRID.Validate(); err == nil {
		t.Fatalf("expected duplicate VRID error")
	}

	// Auth pass length > 8
	badAuth := *cfg
	badAuth.LBAuthPass = "123456789"
	if err := badAuth.Validate(); err == nil {
		t.Fatalf("expected auth_pass > 8 error")
	}

	// Same port on two different specific VIPs is allowed
	multiOK := *cfg
	multiOK.LBVIPs = []LBVIPConfig{{Name: "biz", Address: "10.50.1.251", VRID: 52}}
	multiOK.LBL4Services = []LBL4Service{
		{Name: "api1", VIP: "primary", ListenPort: 16443, BackendsGroup: "k8s_master", BackendPort: 6443},
		{Name: "api2", VIP: "biz", ListenPort: 16443, Backends: []string{"10.50.1.90:6443"}},
	}
	if err := multiOK.Validate(); err != nil {
		t.Fatalf("expected distinct VIPs sharing port to succeed, got: %v", err)
	}
}

func TestConfigValidationErrors(t *testing.T) {
	tmp := t.TempDir()
	gv := filepath.Join(tmp, "group_vars", "all")
	if err := os.MkdirAll(gv, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gv, "50-sync.yml"), []byte("sync_transport: invalid_mode\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(tmp); err == nil {
		t.Fatalf("expected validation error for invalid sync_transport")
	}

	if err := os.WriteFile(filepath.Join(gv, "50-sync.yml"), []byte("sync_transport: tree\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gv, "60-disk.yml"), []byte("disk_fs: btrfs\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(tmp); err == nil {
		t.Fatalf("expected validation error for invalid disk_fs")
	}
}
