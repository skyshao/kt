package vault

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", []byte("")},
		{"15-bytes", []byte("123456789012345")},
		{"16-bytes-block-boundary", []byte("1234567890123456")},
		{"17-bytes", []byte("12345678901234567")},
		{"utf8-yaml", []byte("vault_default_user: ubuntu\nvault_default_password: \"Admin@120\"\n# 中文注释\n")},
	}

	pw := "Str0ng#VaultPass!"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enc, err := Encrypt(tc.data, pw)
			if err != nil {
				t.Fatalf("Encrypt error: %v", err)
			}
			if !IsEncrypted(enc) {
				t.Fatalf("IsEncrypted returned false for encrypted payload")
			}
			if !strings.HasPrefix(string(enc), "$ANSIBLE_VAULT;1.1;AES256\n") {
				t.Fatalf("unexpected header: %q", string(enc[:min(40, len(enc))]))
			}
			dec, err := Decrypt(enc, pw)
			if err != nil {
				t.Fatalf("Decrypt error: %v", err)
			}
			if !bytes.Equal(dec, tc.data) {
				t.Fatalf("round-trip mismatch: got %q, want %q", dec, tc.data)
			}
		})
	}
}

func TestDecryptErrors(t *testing.T) {
	enc, err := Encrypt([]byte("secret: value\n"), "correct-pass")
	if err != nil {
		t.Fatalf("Encrypt error: %v", err)
	}

	if _, err := Decrypt(enc, "wrong-pass"); err == nil {
		t.Fatalf("expected error on wrong password")
	}

	// Tamper one hex character in payload body
	lines := strings.Split(string(enc), "\n")
	b := []byte(lines[1])
	if b[0] == 'a' {
		b[0] = 'b'
	} else {
		b[0] = 'a'
	}
	lines[1] = string(b)
	tampered := []byte(strings.Join(lines, "\n"))
	if _, err := Decrypt(tampered, "correct-pass"); err == nil {
		t.Fatalf("expected error on tampered ciphertext")
	}

	// Validate 1.2 header acceptance (vault-id label)
	enc12 := strings.Replace(string(enc), "$ANSIBLE_VAULT;1.1;AES256", "$ANSIBLE_VAULT;1.2;AES256;default", 1)
	dec12, err := Decrypt([]byte(enc12), "correct-pass")
	if err != nil {
		t.Fatalf("expected 1.2 header decrypt to succeed, got: %v", err)
	}
	if string(dec12) != "secret: value\n" {
		t.Fatalf("1.2 decrypt mismatch: %q", dec12)
	}
}

func TestInnerPayloadFormat(t *testing.T) {
	enc, err := Encrypt([]byte("hello"), "pw123")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(enc)), "\n")
	var body strings.Builder
	for _, l := range lines[1:] {
		if len(l) > 80 {
			t.Fatalf("wrapped line exceeds 80 chars: %d", len(l))
		}
		body.WriteString(l)
	}
	inner, err := hex.DecodeString(body.String())
	if err != nil {
		t.Fatalf("outer hex decode failed: %v", err)
	}
	parts := strings.Split(string(inner), "\n")
	if len(parts) != 3 {
		t.Fatalf("expected 3 inner parts, got %d", len(parts))
	}
	if len(parts[0]) != 64 || len(parts[1]) != 64 {
		t.Fatalf("expected 32-byte salt (64 hex) and 32-byte hmac (64 hex), got %d and %d", len(parts[0]), len(parts[1]))
	}
}

func TestResolveHostAndRegistryCreds(t *testing.T) {
	raw := []byte(`
vault_default_user: ubuntu
vault_default_password: "def-pw"
vault_default_become_password: "def-sudo"
vault_default_port: 22
vault_group_credentials:
  k8s_worker:
    user: ops
    password: "grp-pw"
    port: 2222
vault_credentials:
  node2:
    user: root
    password: "host-pw"
vault_registry_credentials:
  "harbor.rise.io":
    username: "admin"
    password: "Harbor123"
`)
	l, err := ParseLedger(raw)
	if err != nil {
		t.Fatal(err)
	}

	cMaster := l.ResolveHostCred("master1", []string{"k8s_master"}, "", 0)
	if cMaster.User != "ubuntu" || cMaster.Password != "def-pw" || cMaster.Port != 22 || !cMaster.Become {
		t.Fatalf("unexpected master1 cred: %+v", cMaster)
	}

	cWorker := l.ResolveHostCred("node3", []string{"k8s_worker"}, "", 0)
	if cWorker.User != "ops" || cWorker.Password != "grp-pw" || cWorker.Port != 2222 || !cWorker.Become || cWorker.BecomePassword != "def-sudo" {
		t.Fatalf("unexpected node3 cred: %+v", cWorker)
	}

	cHost := l.ResolveHostCred("node2", []string{"k8s_worker"}, "", 0)
	if cHost.User != "root" || cHost.Password != "host-pw" || cHost.Port != 2222 || cHost.Become {
		t.Fatalf("unexpected node2 cred: %+v", cHost)
	}

	u, p, ok := l.ResolveRegistryCred("docker://harbor.rise.io/camp/openebs:3.5.0")
	if !ok || u != "admin" || p != "Harbor123" {
		t.Fatalf("unexpected registry cred: ok=%v u=%q p=%q", ok, u, p)
	}
}

func TestPreflightAndMaskDump(t *testing.T) {
	emptyYAML := []byte(`
vault_default_user: ubuntu
vault_default_password: "CHANGE_ME_SSH_PASSWORD"
`)
	res := Preflight(emptyYAML)
	if res.Code != PreflightEmpty {
		t.Fatalf("expected PreflightEmpty, got %d (%s)", res.Code, res.Message)
	}

	partialYAML := []byte(`
vault_default_user: ubuntu
vault_default_password: "CHANGE_ME_SSH_PASSWORD"
vault_credentials:
  master1: { user: root, password: "real-password" }
`)
	res = Preflight(partialYAML)
	if res.Code != PreflightPartialDefault {
		t.Fatalf("expected PreflightPartialDefault, got %d (%s)", res.Code, res.Message)
	}

	missingBecome := []byte(`
vault_default_user: ubuntu
vault_default_password: "real-password"
vault_default_become_password: ""
`)
	res = Preflight(missingBecome)
	if res.Code != PreflightMissingBecomeWarn {
		t.Fatalf("expected PreflightMissingBecomeWarn, got %d (%s)", res.Code, res.Message)
	}

	okYAML := []byte(`
vault_default_user: ubuntu
vault_default_password: "real-password"
vault_default_become_password: "real-sudo"
`)
	res = Preflight(okYAML)
	if res.Code != PreflightOK {
		t.Fatalf("expected PreflightOK, got %d (%s)", res.Code, res.Message)
	}

	dump := MaskDump(okYAML)
	if strings.Contains(dump, "real-password") || !strings.Contains(dump, "******（13 字符）") {
		t.Fatalf("unexpected MaskDump output:\n%s", dump)
	}
}

func TestResolvePasswordFromEnvAndFile(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("KT_VAULT_PASSWORD", "")
	t.Setenv("KT_VAULT_PASS_FILE", "")
	if err := os.WriteFile(filepath.Join(tmp, ".vault_pass"), []byte("file-pw\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pw, err := ResolvePassword(tmp, "")
	if err != nil || pw != "file-pw" {
		t.Fatalf("expected file-pw, got %q, err=%v", pw, err)
	}
	t.Setenv("KT_VAULT_PASSWORD", "env-pw")
	pw, err = ResolvePassword(tmp, "")
	if err != nil || pw != "env-pw" {
		t.Fatalf("expected env-pw, got %q, err=%v", pw, err)
	}
}
