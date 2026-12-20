package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVaultCLIRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	gv := filepath.Join(tmp, "group_vars", "all")
	inv := filepath.Join(tmp, "inventory")
	if err := os.MkdirAll(gv, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(inv, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gv, "vault.yml.example"), []byte("vault_default_user: ubuntu\nvault_default_password: \"Secret@123\"\nvault_default_become_password: \"Secret@123\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inv, "hosts.yml.example"), []byte("all:\n  hosts:\n    node1: { ansible_host: 127.0.0.1 }\n"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("KT_ROOT", tmp)
	t.Setenv("KT_VAULT_PASSWORD", "UnitTestPass!9")

	var out, errBuf bytes.Buffer
	if rc := runCLI([]string{"init"}, &out, &errBuf); rc != 0 {
		t.Fatalf("init failed rc=%d: stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"vault", "check"}, &out, &errBuf); rc != 0 {
		t.Fatalf("vault check failed rc=%d: stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"vault", "view"}, &out, &errBuf); rc != 0 {
		t.Fatalf("vault view failed rc=%d: %s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "vault_default_password") {
		t.Fatalf("expected decrypted yaml in view output, got: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"vault", "status"}, &out, &errBuf); rc != 0 {
		t.Fatalf("vault status failed rc=%d: %s", rc, errBuf.String())
	}
	if strings.Contains(out.String(), "Secret@123") || !strings.Contains(out.String(), "******（10 字符）") {
		t.Fatalf("expected masked password in status output, got:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"doctor"}, &out, &errBuf); rc != 0 {
		t.Fatalf("doctor failed rc=%d: stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}
}

func TestExecDangerGuardAndListHosts(t *testing.T) {
	root := filepath.Join("..", "..")
	t.Setenv("KT_ROOT", root)
	invExample := filepath.Join(root, "inventory", "hosts.yml.example")

	var out, errBuf bytes.Buffer
	rc := runCLI([]string{"exec", "-i", invExample, "-g", "k8s_worker:&node*", "--list-hosts"}, &out, &errBuf)
	if rc != 0 {
		t.Fatalf("list-hosts failed rc=%d: %s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "node2") || !strings.Contains(out.String(), "node3") || strings.Contains(out.String(), "master1") {
		t.Fatalf("unexpected list-hosts output:\n%s", out.String())
	}

	// Verify danger command is blocked before attempting SSH when vault is absent in temp root
	tmp := t.TempDir()
	gv := filepath.Join(tmp, "group_vars", "all")
	_ = os.MkdirAll(gv, 0755)
	_ = os.WriteFile(filepath.Join(gv, "70-exec.yml"), []byte("exec_extra_danger_patterns:\n  - \"custom-wipe\"\n"), 0644)
	_ = os.WriteFile(filepath.Join(gv, "vault.yml"), []byte("$ANSIBLE_VAULT;1.1;AES256\n00\n"), 0600)
	_ = os.MkdirAll(filepath.Join(tmp, "inventory"), 0755)
	_ = os.WriteFile(filepath.Join(tmp, "inventory", "hosts.yml"), []byte("all:\n  hosts:\n    n1: { ansible_host: 127.0.0.1 }\n"), 0644)

	t.Setenv("KT_ROOT", tmp)
	t.Setenv("KT_VAULT_PASSWORD", "pw")
	// Encrypt a valid dummy vault so loadRuntimeBundle succeeds
	out.Reset()
	errBuf.Reset()
	_ = os.Remove(filepath.Join(gv, "vault.yml"))
	_ = os.WriteFile(filepath.Join(gv, "vault.yml.example"), []byte("vault_default_user: root\nvault_default_password: x\n"), 0644)
	if rc := runCLI([]string{"vault", "init"}, &out, &errBuf); rc != 0 {
		t.Fatalf("vault init failed: %s", errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	rc = runCLI([]string{"exec", "-a", "custom-wipe /dev/vdd"}, &out, &errBuf)
	if rc == 0 || !strings.Contains(errBuf.String(), "检测到高危命令") {
		t.Fatalf("expected custom danger command to be blocked, rc=%d stderr=%s", rc, errBuf.String())
	}
}

func TestPhase2CommandsSmoke(t *testing.T) {
	root := filepath.Join("..", "..")
	t.Setenv("KT_ROOT", root)
	invExample := filepath.Join(root, "inventory", "hosts.yml.example")

	var out, errBuf bytes.Buffer
	if rc := runCLI([]string{"list", "--long"}, &out, &errBuf); rc != 0 {
		t.Fatalf("list --long failed rc=%d: %s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "time") || !strings.Contains(out.String(), "runtime") || !strings.Contains(out.String(), "ports") || !strings.Contains(out.String(), "lb") {
		t.Fatalf("unexpected list output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"check", "-i", invExample, "--list-hosts"}, &out, &errBuf); rc != 0 {
		t.Fatalf("check --list-hosts failed rc=%d: %s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "master1") {
		t.Fatalf("unexpected check --list-hosts output:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"disk", "init", "vdd", "/etc", "-g", "all", "-i", invExample, "--dry-run"}, &out, &errBuf); rc == 0 || !strings.Contains(errBuf.String(), "系统关键目录") {
		t.Fatalf("expected protected mount dir rejection, rc=%d stderr=%s", rc, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"disk", "init", "vdd", "/data", "-i", invExample, "--dry-run"}, &out, &errBuf); rc == 0 || !strings.Contains(errBuf.String(), "-g") {
		t.Fatalf("expected missing -g rejection, rc=%d stderr=%s", rc, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"run", "--list"}, &out, &errBuf); rc != 0 {
		t.Fatalf("run --list failed rc=%d: %s", rc, errBuf.String())
	}
}

func TestPhase3SyncAndImagesCLI(t *testing.T) {
	root := filepath.Join("..", "..")
	t.Setenv("KT_ROOT", root)
	invExample := filepath.Join(root, "inventory", "hosts.yml.example")

	// sync --list-hosts
	var out, errBuf bytes.Buffer
	if rc := runCLI([]string{"sync", "./group_vars", "/tmp/gv", "-i", invExample, "-g", "k8s_worker", "--list-hosts"}, &out, &errBuf); rc != 0 {
		t.Fatalf("sync --list-hosts failed rc=%d: %s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "node2") || strings.Contains(out.String(), "master1") {
		t.Fatalf("unexpected sync --list-hosts output:\n%s", out.String())
	}

	// images copy --dry-run using fake skopeo path
	fakeSkopeo := filepath.Join(t.TempDir(), "skopeo.exe")
	_ = os.WriteFile(fakeSkopeo, []byte("dummy"), 0755)
	t.Setenv("KT_SKOPEO_BIN", fakeSkopeo)

	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"images", "copy", "docker://a/b:1", "docker://c/d:1", "--dry-run"}, &out, &errBuf); rc != 0 {
		t.Fatalf("images copy --dry-run failed rc=%d: %s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "copy --all") || !strings.Contains(out.String(), "--src-tls-verify=false") {
		t.Fatalf("unexpected images copy dry-run output:\n%s", out.String())
	}

	// images copy --from-file --dry-run
	imgList := filepath.Join(t.TempDir(), "list.txt")
	_ = os.WriteFile(imgList, []byte("nginx:1.25\nbusybox:1.36\n"), 0644)
	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"images", "copy", "--from-file", imgList, "--dest-prefix", "docker://harbor.rise.io/lib", "--dry-run"}, &out, &errBuf); rc != 0 {
		t.Fatalf("images copy --from-file failed rc=%d: %s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "[1/2]") || !strings.Contains(out.String(), "[2/2]") {
		t.Fatalf("unexpected batch copy dry-run output:\n%s", out.String())
	}

	// images load --list-hosts
	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"images", "load", "./dummy.tar", "-g", "k8s_worker", "-i", invExample, "--list-hosts"}, &out, &errBuf); rc != 0 {
		t.Fatalf("images load --list-hosts failed rc=%d: %s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "node2") {
		t.Fatalf("unexpected images load --list-hosts output:\n%s", out.String())
	}
}

func TestLBCLISmoke(t *testing.T) {
	root := filepath.Join("..", "..")
	t.Setenv("KT_ROOT", root)
	invExample := filepath.Join(root, "inventory", "hosts.yml.example")

	var out, errBuf bytes.Buffer
	// check lb defaults to k8s_master
	if rc := runCLI([]string{"check", "lb", "-i", invExample, "--list-hosts"}, &out, &errBuf); rc != 0 {
		t.Fatalf("check lb --list-hosts failed rc=%d: %s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "master1") || strings.Contains(out.String(), "node2") {
		t.Fatalf("expected check lb to target k8s_master only, got:\n%s", out.String())
	}

	// apply lb defaults to k8s_master
	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"apply", "lb", "-i", invExample, "--list-hosts"}, &out, &errBuf); rc != 0 {
		t.Fatalf("apply lb --list-hosts failed rc=%d: %s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "master1") || strings.Contains(out.String(), "node2") {
		t.Fatalf("expected apply lb to target k8s_master only, got:\n%s", out.String())
	}

	// lb -h
	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"lb", "-h"}, &out, &errBuf); rc != 0 || !strings.Contains(out.String(), "switch") || !strings.Contains(out.String(), "uninstall") {
		t.Fatalf("lb -h failed rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
	}

	// lb status --list-hosts
	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"lb", "status", "-i", invExample, "--list-hosts"}, &out, &errBuf); rc != 0 || !strings.Contains(out.String(), "master1") || strings.Contains(out.String(), "node2") {
		t.Fatalf("lb status --list-hosts unexpected rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
	}

	// lb uninstall --list-hosts & --dry-run
	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"lb", "uninstall", "-i", invExample, "--dry-run"}, &out, &errBuf); rc != 0 || !strings.Contains(out.String(), "master1") {
		t.Fatalf("lb uninstall --dry-run unexpected rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
	}

	// lb switch validation
	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"lb", "switch"}, &out, &errBuf); rc == 0 {
		t.Fatalf("expected lb switch without host to fail")
	}
	out.Reset()
	errBuf.Reset()
	if rc := runCLI([]string{"lb", "switch", "master1", "--to", "master2"}, &out, &errBuf); rc == 0 {
		t.Fatalf("expected lb switch with both positional and --to to fail")
	}
}
