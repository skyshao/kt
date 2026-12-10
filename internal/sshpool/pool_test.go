package sshpool

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type mockSSHServer struct {
	addr     string
	conns    atomic.Int32
	listener net.Listener
}

func startMockSSHServer(t *testing.T, wantUser, wantPass string, pubAuth ssh.PublicKey) *mockSSHServer {
	t.Helper()
	hostKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(hostKey)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == wantUser && string(pass) == wantPass {
				return nil, nil
			}
			return nil, fmt.Errorf("rejected password")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if pubAuth != nil && c.User() == wantUser && string(key.Marshal()) == string(pubAuth.Marshal()) {
				return nil, nil
			}
			return nil, fmt.Errorf("rejected key")
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &mockSSHServer{
		addr:     ln.Addr().String(),
		listener: ln,
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.conns.Add(1)
			go handleConn(conn, cfg)
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()
	})
	return srv
}

func handleConn(nc net.Conn, cfg *ssh.ServerConfig) {
	sconn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)

	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "unknown")
			continue
		}
		ch, requests, err := newCh.Accept()
		if err != nil {
			continue
		}
		go func(c ssh.Channel, in <-chan *ssh.Request) {
			defer c.Close()
			for req := range in {
				if req.Type != "exec" {
					_ = req.Reply(false, nil)
					continue
				}
				_ = req.Reply(true, nil)
				var payload struct{ Cmd string }
				_ = ssh.Unmarshal(req.Payload, &payload)

				var out string
				if strings.HasPrefix(payload.Cmd, "sudo -S") {
					buf := make([]byte, 256)
					n, _ := c.Read(buf)
					pw := strings.TrimSpace(string(buf[:n]))
					out = "SUDO_OK:" + pw + ":" + payload.Cmd + "\n"
				} else {
					out = "EXEC:" + payload.Cmd + "\n"
				}
				_, _ = c.Write([]byte(out))

				var status [4]byte
				binary.BigEndian.PutUint32(status[:], 0)
				_, _ = c.SendRequest("exit-status", false, status[:])
				return
			}
		}(ch, requests)
	}
}

func TestPoolPasswordReuseAndBecome(t *testing.T) {
	srv := startMockSSHServer(t, "ubuntu", "Pass123!", nil)
	host, portStr, _ := net.SplitHostPort(srv.addr)
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)

	pool := NewPool(5 * time.Second)
	defer pool.Close()

	tgt := Target{
		Name:           "node1",
		Addr:           host,
		User:           "ubuntu",
		Port:           port,
		Password:       "Pass123!",
		BecomePassword: "SudoPass!",
		Become:         true,
	}

	r1, err := pool.Exec(context.Background(), tgt, "echo pong", ExecOpts{})
	if err != nil {
		t.Fatalf("Exec 1 failed: %v", err)
	}
	if !strings.Contains(r1.Stdout, "EXEC:echo pong") {
		t.Fatalf("unexpected stdout 1: %q", r1.Stdout)
	}

	r2, err := pool.Exec(context.Background(), tgt, "id", ExecOpts{Become: true})
	if err != nil {
		t.Fatalf("Exec 2 (become) failed: %v", err)
	}
	if !strings.Contains(r2.Stdout, "SUDO_OK:SudoPass!:") {
		t.Fatalf("expected sudo password on stdin, got %q", r2.Stdout)
	}

	if got := srv.conns.Load(); got != 1 {
		t.Fatalf("expected connection reuse (1 TCP connection), got %d", got)
	}
}

func TestPoolKeyAuthAndRunBatch(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	keyPath := filepath.Join(t.TempDir(), "id_rsa")
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(priv),
	})
	if err := os.WriteFile(keyPath, pemBytes, 0600); err != nil {
		t.Fatal(err)
	}

	srv := startMockSSHServer(t, "ops", "", pub)
	host, portStr, _ := net.SplitHostPort(srv.addr)
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)

	pool := NewPool(5 * time.Second)
	defer pool.Close()

	targets := []Target{
		{Name: "h1", Addr: host, User: "ops", Port: port, KeyFile: keyPath},
		{Name: "h2", Addr: host, User: "ops", Port: port, KeyFile: keyPath},
		{Name: "h3", Addr: host, User: "ops", Port: port, KeyFile: keyPath},
	}

	results := RunBatch(context.Background(), targets, 2, func(ctx context.Context, tgt Target) (string, error) {
		res, err := pool.Exec(ctx, tgt, "hostname", ExecOpts{})
		return res.Stdout, err
	})
	for i, r := range results {
		if r.Err != nil {
			t.Fatalf("target %s failed: %v", r.Target.Name, r.Err)
		}
		if r.Target.Name != targets[i].Name {
			t.Fatalf("order mismatch at %d: got %s, want %s", i, r.Target.Name, targets[i].Name)
		}
	}
}
