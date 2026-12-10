package plugin

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"kt/internal/config"
	"kt/internal/sshpool"
)

func TestCustomCheckLoadAndOperators(t *testing.T) {
	tmp := t.TempDir()
	gv := filepath.Join(tmp, "group_vars", "all")
	chkDir := filepath.Join(tmp, "custom", "checks")
	_ = os.MkdirAll(gv, 0755)
	_ = os.MkdirAll(chkDir, 0755)

	_ = os.WriteFile(filepath.Join(gv, "80-kernel.yml"), []byte("expect_ip_forward: \"1\"\nmin_fd: 65535\n"), 0644)
	_ = os.WriteFile(filepath.Join(chkDir, "kernel.yml"), []byte(`
name: kernel-params
title: 内核参数
default: true
scope: k8s_worker
vars_file: group_vars/all/80-kernel.yml
probe:
  cmd: echo "ip_forward=1"
rules:
  - item: IPv4转发
    field: ip_forward
    op: eq
    expect: "{{ .expect_ip_forward }}"
    detail_ok: "ip_forward={{ .ip_forward }}"
  - item: 文件句柄
    field: nofile
    op: ge
    expect: "{{ .min_fd }}"
    fail_level: warn
`), 0644)
	// .example files must be skipped
	_ = os.WriteFile(filepath.Join(chkDir, "ignored.yml.example"), []byte("name: ignored\n"), 0644)

	checks, err := LoadCustomChecks(tmp)
	if err != nil || len(checks) != 1 || checks[0].Name != "kernel-params" {
		t.Fatalf("LoadCustomChecks failed: checks=%+v err=%v", checks, err)
	}

	h := config.Host{Name: "node1", Addr: "10.0.0.1", Groups: []string{"k8s_worker", "all"}}
	if !MatchesScope(h, checks[0].Scope) {
		t.Fatalf("expected host in k8s_worker scope")
	}

	spec, err := ToProbeSpec(checks[0], tmp, config.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	fs := spec.Evaluate(h, "", map[string]string{"ip_forward": "1", "nofile": "1024"})
	if len(fs) != 2 || fs[0].Level != "ok" || fs[1].Level != "warn" {
		t.Fatalf("unexpected custom findings: %+v", fs)
	}

	if !EvaluateRule("semver_ge", "1.7.14", true, "1.6") {
		t.Fatalf("expected semver_ge 1.7.14 >= 1.6")
	}
	if !EvaluateRule("regex", "xfs", true, "^(xfs|ext4)$") {
		t.Fatalf("expected regex match")
	}
}

func TestApplyLineInFileAndJSONMerge(t *testing.T) {
	next, chg := applyLineInFile("net.ipv4.ip_forward = 0\n", "net.ipv4.ip_forward = 1", `^net\.ipv4\.ip_forward\s*=`)
	if !chg || next != "net.ipv4.ip_forward = 1\n" {
		t.Fatalf("unexpected applyLineInFile: chg=%v next=%q", chg, next)
	}
	_, chg2 := applyLineInFile(next, "net.ipv4.ip_forward = 1", `^net\.ipv4\.ip_forward\s*=`)
	if chg2 {
		t.Fatalf("expected idempotent applyLineInFile")
	}

	merged, jChg, err := mergeJSONPatch(`{"a":1,"nested":{"x":1}}`, map[string]any{"nested": map[string]any{"y": 2}})
	if err != nil || !jChg || !strings.Contains(merged, `"x": 1`) || !strings.Contains(merged, `"y": 2`) {
		t.Fatalf("unexpected mergeJSONPatch: chg=%v err=%v out=%s", jChg, err, merged)
	}
}

func TestCustomTaskLoadAndDangerGuard(t *testing.T) {
	tmp := t.TempDir()
	taskDir := filepath.Join(tmp, "custom", "tasks")
	_ = os.MkdirAll(taskDir, 0755)
	_ = os.WriteFile(filepath.Join(taskDir, "demo.yml"), []byte(`
name: demo
title: 演示任务
steps:
  - name: run-echo
    action: shell
    cmd: "echo {{ .msg }}"
    register: out
  - name: check-out
    action: assert
    expr: "out==hello"
`), 0644)

	task, err := FindCustomTask(tmp, "demo")
	if err != nil {
		t.Fatal(err)
	}

	// Mock SSH server
	hostKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	signer, _ := ssh.NewSignerFromKey(hostKey)
	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, _ []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	srvCfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					ch, reqs, _ := nch.Accept()
					go func(ch ssh.Channel, in <-chan *ssh.Request) {
						defer ch.Close()
						for r := range in {
							_ = r.Reply(true, nil)
							if r.Type == "exec" {
								_, _ = ch.Write([]byte("hello\n"))
								var st [4]byte
								binary.BigEndian.PutUint32(st[:], 0)
								_, _ = ch.SendRequest("exit-status", false, st[:])
								return
							}
						}
					}(ch, reqs)
				}
			}(nc)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)

	pool := sshpool.NewPool(3 * time.Second)
	defer pool.Close()

	hosts := []config.Host{{Name: "n1", Addr: host}}
	targets := []sshpool.Target{{Name: "n1", Addr: host, User: "root", Port: port, Password: "pw"}}

	outs, err := RunCustomTask(context.Background(), pool, hosts, targets, config.DefaultConfig(), *task, tmp, "r1", map[string]any{"msg": "hello"}, 1, false, false, false, nil)
	if err != nil || len(outs) != 1 || !outs[0].Changed {
		t.Fatalf("RunCustomTask failed: err=%v outs=%+v", err, outs)
	}

	// Verify danger guard blocks rm -rf without --i-know
	dangerTask := CustomTask{
		Name: "danger",
		Steps: []TaskStep{{Name: "wipe", Action: "shell", Cmd: "rm -rf /tmp/foo"}},
	}
	_, dErr := RunCustomTask(context.Background(), pool, hosts, targets, config.DefaultConfig(), dangerTask, tmp, "r2", nil, 1, false, false, false, func(cmd string) (bool, string) {
		return strings.Contains(cmd, "rm -rf"), "built-in"
	})
	if dErr == nil || !strings.Contains(dErr.Error(), "高危命令") {
		t.Fatalf("expected danger command blocked, got: %v", dErr)
	}
}
