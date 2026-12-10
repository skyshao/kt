// Package sshpool provides a concurrent, connection-reusing native SSH and SFTP
// client pool with stdin-based sudo elevation and zero external ssh/sshpass dependencies.
package sshpool

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// Target defines SSH connection and privilege escalation parameters for one host.
type Target struct {
	Name           string
	Addr           string
	User           string
	Port           int
	Password       string
	BecomePassword string
	KeyFile        string
	Become         bool
}

// ExecOpts configures a single remote command execution.
type ExecOpts struct {
	Become  bool
	Env     map[string]string
	Stdin   []byte
	Timeout time.Duration
	Shell   string // empty = default "sh"
}

// ExecResult holds stdout, stderr, and exit code of a remote command.
type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CopyOpts configures SFTP/sudo file distribution.
type CopyOpts struct {
	Become bool
	Mode   os.FileMode
	Owner  string
	Backup bool
}

// FetchOpts configures SFTP/sudo file retrieval.
type FetchOpts struct {
	Become bool
}

// HostResult pairs a batch execution outcome with its target.
type HostResult[T any] struct {
	Target Target
	Value  T
	Err    error
	Dur    time.Duration
}

// Pool caches one persistent SSH client per target host and dials concurrently across hosts.
type Pool struct {
	mu          sync.Mutex
	clients     map[string]*ssh.Client
	hostLocks   map[string]*sync.Mutex
	dialTimeout time.Duration
}

// NewPool creates an SSH connection pool with the given dial timeout.
func NewPool(dialTimeout time.Duration) *Pool {
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	return &Pool{
		clients:     make(map[string]*ssh.Client),
		hostLocks:   make(map[string]*sync.Mutex),
		dialTimeout: dialTimeout,
	}
}

// Close closes all cached SSH connections in the pool.
func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, c := range p.clients {
		_ = c.Close()
		delete(p.clients, k)
	}
}

func (p *Pool) hostLock(key string) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	lk, ok := p.hostLocks[key]
	if !ok {
		lk = &sync.Mutex{}
		p.hostLocks[key] = lk
	}
	return lk
}

func targetKey(t Target) string {
	port := t.Port
	if port <= 0 {
		port = 22
	}
	user := t.User
	if user == "" {
		user = "root"
	}
	return fmt.Sprintf("%s@%s:%d", user, t.Addr, port)
}

// Client returns a pooled *ssh.Client for target, dialing lazily if needed.
func (p *Pool) Client(ctx context.Context, t Target) (*ssh.Client, error) {
	key := targetKey(t)
	lk := p.hostLock(key)
	lk.Lock()
	defer lk.Unlock()

	p.mu.Lock()
	c, ok := p.clients[key]
	p.mu.Unlock()
	if ok {
		return c, nil
	}

	client, err := p.dial(ctx, t)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	p.clients[key] = client
	p.mu.Unlock()
	return client, nil
}

func (p *Pool) dropClient(t Target) {
	key := targetKey(t)
	p.mu.Lock()
	if c, ok := p.clients[key]; ok {
		_ = c.Close()
		delete(p.clients, key)
	}
	p.mu.Unlock()
}

func (p *Pool) dial(ctx context.Context, t Target) (*ssh.Client, error) {
	port := t.Port
	if port <= 0 {
		port = 22
	}
	user := t.User
	if user == "" {
		user = "root"
	}

	auths, err := buildAuthMethods(t)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, fmt.Errorf("%s: 没有可用的认证方式（未配置私钥、ssh-agent 或密码）", t.Name)
	}

	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            auths,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         p.dialTimeout,
	}

	addr := net.JoinHostPort(t.Addr, strconv.Itoa(port))
	dialer := net.Dialer{Timeout: p.dialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%s (%s): TCP 连接失败: %w", t.Name, addr, err)
	}

	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%s (%s): SSH 认证失败: %w", t.Name, addr, err)
	}
	return ssh.NewClient(c, chans, reqs), nil
}

func buildAuthMethods(t Target) ([]ssh.AuthMethod, error) {
	var auths []ssh.AuthMethod

	if t.KeyFile != "" {
		kp := expandHome(t.KeyFile)
		keyBytes, err := os.ReadFile(kp)
		if err != nil {
			return nil, fmt.Errorf("%s: 读取私钥 %s 失败: %w", t.Name, kp, err)
		}
		var signer ssh.Signer
		signer, err = ssh.ParsePrivateKey(keyBytes)
		if err != nil && t.Password != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(t.Password))
		}
		if err != nil {
			return nil, fmt.Errorf("%s: 解析私钥 %s 失败: %w", t.Name, kp, err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}

	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if aconn, err := net.DialTimeout("unix", sock, 2*time.Second); err == nil {
			ag := agent.NewClient(aconn)
			auths = append(auths, ssh.PublicKeysCallback(ag.Signers))
		}
	}

	if t.Password != "" {
		pw := t.Password
		auths = append(auths,
			ssh.Password(pw),
			ssh.KeyboardInteractive(func(_user, _instruction string, questions []string, _echos []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range questions {
					answers[i] = pw
				}
				return answers, nil
			}),
		)
	}
	return auths, nil
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") || p == "~" {
		if h, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return h
			}
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// Exec runs a command on target over a pooled SSH connection.
func (p *Pool) Exec(ctx context.Context, t Target, cmd string, opts ExecOpts) (ExecResult, error) {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	client, err := p.Client(ctx, t)
	if err != nil {
		return ExecResult{ExitCode: 255}, err
	}

	sess, err := client.NewSession()
	if err != nil {
		// Connection may have gone stale; redial once.
		p.dropClient(t)
		client, err = p.Client(ctx, t)
		if err != nil {
			return ExecResult{ExitCode: 255}, err
		}
		sess, err = client.NewSession()
		if err != nil {
			return ExecResult{ExitCode: 255}, err
		}
	}
	defer sess.Close()

	fullCmd := cmd
	if len(opts.Env) > 0 {
		var envPrefix strings.Builder
		for k, v := range opts.Env {
			envPrefix.WriteString("export ")
			envPrefix.WriteString(k)
			envPrefix.WriteByte('=')
			envPrefix.WriteString(ShellQuote(v))
			envPrefix.WriteString("; ")
		}
		fullCmd = envPrefix.String() + fullCmd
	}

	shellBin := opts.Shell
	if shellBin == "" {
		shellBin = "sh"
	}

	var stdinBuf bytes.Buffer
	if opts.Become && t.Become {
		if t.BecomePassword != "" {
			stdinBuf.WriteString(t.BecomePassword)
			stdinBuf.WriteByte('\n')
			fullCmd = fmt.Sprintf("sudo -S -p '' %s -c %s", shellBin, ShellQuote(fullCmd))
		} else {
			fullCmd = fmt.Sprintf("sudo -n %s -c %s", shellBin, ShellQuote(fullCmd))
		}
	} else if opts.Shell != "" {
		fullCmd = fmt.Sprintf("%s -c %s", shellBin, ShellQuote(fullCmd))
	}

	if len(opts.Stdin) > 0 {
		stdinBuf.Write(opts.Stdin)
	}
	if stdinBuf.Len() > 0 {
		sess.Stdin = &stdinBuf
	}

	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr

	done := make(chan error, 1)
	go func() {
		done <- sess.Run(fullCmd)
	}()

	var runErr error
	select {
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		return ExecResult{
			Stdout:   stdout.String(),
			Stderr:   stderr.String(),
			ExitCode: 124,
		}, ctx.Err()
	case runErr = <-done:
	}

	res := ExecResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}
	if runErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(runErr, &exitErr) {
			res.ExitCode = exitErr.ExitStatus()
		} else {
			res.ExitCode = 1
		}
		return res, runErr
	}
	return res, nil
}

// Ping verifies SSH reachability (and optional sudo readiness) by running a minimal echo.
func (p *Pool) Ping(ctx context.Context, t Target) error {
	res, err := p.Exec(ctx, t, "echo pong", ExecOpts{Timeout: 10 * time.Second})
	if err != nil {
		return fmt.Errorf("%s: %w (%s)", t.Name, err, strings.TrimSpace(res.Stderr))
	}
	if strings.TrimSpace(res.Stdout) != "pong" {
		return fmt.Errorf("%s: unexpected ping output %q", t.Name, res.Stdout)
	}
	return nil
}

// CopyPath copies a local file or directory to remotePath over pooled SFTP (with optional sudo staging).
func (p *Pool) CopyPath(ctx context.Context, t Target, localPath, remotePath string, opts CopyOpts) error {
	info, err := os.Stat(localPath)
	if err != nil {
		return err
	}
	client, err := p.Client(ctx, t)
	if err != nil {
		return err
	}
	sc, err := sftp.NewClient(client)
	if err != nil {
		return fmt.Errorf("%s: init sftp: %w", t.Name, err)
	}
	defer sc.Close()

	if !info.IsDir() {
		return p.copySingleFile(ctx, t, sc, localPath, remotePath, info.Mode().Perm(), opts)
	}

	return filepath.WalkDir(localPath, func(cur string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(localPath, cur)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		dst := path.Join(remotePath, relSlash)
		if d.IsDir() {
			if opts.Become && t.Become {
				_, err := p.Exec(ctx, t, "mkdir -p "+ShellQuote(dst), ExecOpts{Become: true})
				return err
			}
			return sc.MkdirAll(dst)
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		return p.copySingleFile(ctx, t, sc, cur, dst, fi.Mode().Perm(), opts)
	})
}

func (p *Pool) copySingleFile(ctx context.Context, t Target, sc *sftp.Client, localFile, remoteFile string, srcPerm os.FileMode, opts CopyOpts) error {
	mode := opts.Mode
	if mode == 0 {
		mode = srcPerm
		if mode == 0 {
			mode = 0644
		}
	}

	needSudo := (opts.Become && t.Become) || opts.Owner != ""
	if !needSudo && !opts.Backup {
		dir := path.Dir(remoteFile)
		if err := sc.MkdirAll(dir); err != nil {
			return err
		}
		if err := sftpUpload(sc, localFile, remoteFile); err != nil {
			return err
		}
		return sc.Chmod(remoteFile, mode)
	}

	// Stage via user-writable /tmp file, then atomically promote with sudo/backup/chown/chmod.
	tmpRemote := fmt.Sprintf("/tmp/.kt-cp-%s", randHex(8))
	if err := sftpUpload(sc, localFile, tmpRemote); err != nil {
		return err
	}

	var cmds []string
	qTmp := ShellQuote(tmpRemote)
	qDst := ShellQuote(remoteFile)
	qDir := ShellQuote(path.Dir(remoteFile))
	cmds = append(cmds, "mkdir -p "+qDir)
	if opts.Backup {
		cmds = append(cmds, fmt.Sprintf("if [ -e %s ]; then cp -a %s %s; fi", qDst, qDst, ShellQuote(remoteFile+".bak")))
	}
	cmds = append(cmds, fmt.Sprintf("mv -f %s %s", qTmp, qDst))
	cmds = append(cmds, fmt.Sprintf("chmod %04o %s", mode, qDst))
	if opts.Owner != "" {
		cmds = append(cmds, fmt.Sprintf("chown %s %s", ShellQuote(opts.Owner), qDst))
	}
	script := strings.Join(cmds, " && ")
	res, err := p.Exec(ctx, t, script, ExecOpts{Become: opts.Become})
	if err != nil {
		_, _ = p.Exec(ctx, t, "rm -f "+qTmp, ExecOpts{})
		return fmt.Errorf("%s: 部署文件失败: %w (%s)", t.Name, err, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func sftpUpload(sc *sftp.Client, localFile, remoteFile string) error {
	src, err := os.Open(localFile)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := sc.OpenFile(remoteFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	defer dst.Close()

	_, err = io.Copy(dst, src)
	return err
}

// FetchFile downloads remotePath to localPath via pooled SFTP, falling back to sudo cat when elevated.
func (p *Pool) FetchFile(ctx context.Context, t Target, remotePath, localPath string, opts FetchOpts) error {
	if err := os.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
		return err
	}

	if !(opts.Become && t.Become) {
		client, err := p.Client(ctx, t)
		if err != nil {
			return err
		}
		sc, err := sftp.NewClient(client)
		if err != nil {
			return err
		}
		defer sc.Close()
		rf, err := sc.Open(remotePath)
		if err != nil {
			return err
		}
		defer rf.Close()
		lf, err := os.OpenFile(localPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
		if err != nil {
			return err
		}
		defer lf.Close()
		_, err = io.Copy(lf, rf)
		return err
	}

	// With sudo elevation, stage or read via sudo cat over pooled SSH so root-only files succeed.
	res, err := p.Exec(ctx, t, "cat "+ShellQuote(remotePath), ExecOpts{Become: true})
	if err != nil {
		return fmt.Errorf("%s: 读取远端文件 %s 失败: %w (%s)", t.Name, remotePath, err, strings.TrimSpace(res.Stderr))
	}
	return os.WriteFile(localPath, []byte(res.Stdout), 0644)
}

// RunBatch executes fn concurrently across targets with bounded forks, preserving input order.
func RunBatch[T any](ctx context.Context, targets []Target, forks int, fn func(context.Context, Target) (T, error)) []HostResult[T] {
	if forks <= 0 {
		forks = 1
	}
	if forks > len(targets) && len(targets) > 0 {
		forks = len(targets)
	}

	results := make([]HostResult[T], len(targets))
	jobs := make(chan int, len(targets))
	for i := range targets {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < forks; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				t := targets[idx]
				start := time.Now()
				val, err := fn(ctx, t)
				results[idx] = HostResult[T]{
					Target: t,
					Value:  val,
					Err:    err,
					Dur:    time.Since(start),
				}
			}
		}()
	}
	wg.Wait()
	return results
}

// ShellQuote safely single-quotes a string for POSIX sh.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
