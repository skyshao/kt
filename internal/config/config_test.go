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
