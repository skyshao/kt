package transfer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"kt/internal/config"
	"kt/internal/sshpool"
	"kt/internal/vault"
)

// SyncOpts holds all options for ./kt sync resolved from 50-sync.yml + CLI overrides.
type SyncOpts struct {
	Src           string
	Dest          string
	TargetPattern string
	Transport     string // auto | tree | p2p | stream | hub
	Engine        string // auto | rsync | tar
	Forks         int
	Retries       int
	Bwlimit       string
	TempDir       string
	KeepTemp      bool
	Delete        bool
	Backup        bool
	Compress      bool
	Excludes      []string
	Owner         string
	Mode          string
	NoBecome      bool
	IncludeSrc    bool
	NoSpaceCheck  bool
	DryRun        bool
	SrcUser       string
	SrcPort       int
	SrcKey        string
	SrcPass       string
	RunID         string
}

// SyncHostResult records sync outcome for a single target host.
type SyncHostResult struct {
	Host      string
	OK        bool
	Transport string
	Dur       time.Duration
	Err       error
}

// RunSync executes directory synchronization across local, tree/p2p, stream, or hub paths.
func RunSync(
	ctx context.Context,
	pool *sshpool.Pool,
	inv *config.Inventory,
	cfg *config.Config,
	ledger *vault.Ledger,
	opts SyncOpts,
	out io.Writer,
) ([]SyncHostResult, error) {
	if opts.Forks <= 0 {
		opts.Forks = cfg.SyncForks
	}
	if opts.Transport == "" {
		opts.Transport = cfg.SyncTransport
	}
	if opts.Engine == "" {
		opts.Engine = cfg.SyncEngine
	}

	// 1. Resolve source (local dir vs inventory host vs external host)
	srcIsLocal := false
	srcPath := opts.Src
	srcInvName := ""
	var srcTarget *sshpool.Target

	if !strings.Contains(opts.Src, ":") || pathExists(opts.Src) {
		srcIsLocal = true
		abs, err := filepath.Abs(opts.Src)
		if err != nil {
			return nil, err
		}
		st, err := os.Stat(abs)
		if err != nil || !st.IsDir() {
			return nil, fmt.Errorf("本地源目录不存在或不是目录：%s", abs)
		}
		srcPath = abs
		if opts.Dest == "" {
			if strings.HasPrefix(opts.Src, "/") {
				opts.Dest = srcPath
			} else {
				return nil, fmt.Errorf("源端为相对本地目录时必须显式指定目标目录，例如：kt sync ./models /data/models")
			}
		}
	} else {
		parts := strings.SplitN(opts.Src, ":", 2)
		hostSpec, rPath := parts[0], parts[1]
		if rPath == "" {
			return nil, fmt.Errorf("源路径格式不正确（缺少路径）：%s", opts.Src)
		}
		srcPath = rPath
		if opts.Dest == "" {
			opts.Dest = srcPath
		}

		explicitUser, hostPart := "", hostSpec
		if strings.Contains(hostSpec, "@") {
			hp := strings.SplitN(hostSpec, "@", 2)
			explicitUser, hostPart = hp[0], hp[1]
		}
		matchedInv := matchInventoryHost(inv, hostPart)
		extOverride := opts.SrcUser != "" || opts.SrcKey != "" || opts.SrcPass != ""
		if matchedInv != nil && !extOverride {
			srcInvName = matchedInv.Name
			hc := ledger.ResolveHostCred(matchedInv.Name, matchedInv.Groups, matchedInv.User, matchedInv.Port)
			if explicitUser != "" {
				hc.User = explicitUser
			}
			if opts.SrcPort > 0 {
				hc.Port = opts.SrcPort
			}
			srcTarget = &sshpool.Target{
				Name:           matchedInv.Name,
				Addr:           matchedInv.Addr,
				User:           hc.User,
				Port:           hc.Port,
				Password:       hc.Password,
				BecomePassword: hc.BecomePassword,
				KeyFile:        hc.KeyFile,
				Become:         !opts.NoBecome && hc.User != "root",
			}
		} else {
			if matchedInv != nil {
				srcInvName = matchedInv.Name
			}
			u := opts.SrcUser
			if u == "" {
				u = explicitUser
			}
			if u == "" {
				u = ledger.DefaultUser
			}
			if u == "" {
				u = "root"
			}
			port := opts.SrcPort
			if port <= 0 {
				port = 22
			}
			srcTarget = &sshpool.Target{
				Name:           hostPart,
				Addr:           hostPart,
				User:           u,
				Port:           port,
				Password:       opts.SrcPass,
				BecomePassword: opts.SrcPass,
				KeyFile:        opts.SrcKey,
				Become:         !opts.NoBecome && u != "root",
			}
		}
	}

	// 2. Resolve target hosts (auto-exclude source host unless --include-src)
	hosts, err := inv.MatchHosts(opts.TargetPattern)
	if err != nil {
		return nil, err
	}
	var filtered []config.Host
	for _, h := range hosts {
		if srcInvName != "" && !opts.IncludeSrc && h.Name == srcInvName {
			fmt.Fprintf(out, "  已自动排除源主机：%s（如需包含请加 --include-src）\n", srcInvName)
			continue
		}
		filtered = append(filtered, h)
	}
	if len(filtered) == 0 {
		return nil, fmt.Errorf("目标主机列表为空（-g %s）", opts.TargetPattern)
	}

	targets := make([]sshpool.Target, len(filtered))
	for i, h := range filtered {
		hc := ledger.ResolveHostCred(h.Name, h.Groups, h.User, h.Port)
		targets[i] = sshpool.Target{
			Name:           h.Name,
			Addr:           h.Addr,
			User:           hc.User,
			Port:           hc.Port,
			Password:       hc.Password,
			BecomePassword: hc.BecomePassword,
			KeyFile:        hc.KeyFile,
			Become:         !opts.NoBecome && hc.User != "root",
		}
	}

	fmt.Fprintf(out, "==> 目录同步计划\n")
	if srcIsLocal {
		fmt.Fprintf(out, "  源端      : 本机:%s\n", srcPath)
	} else {
		fmt.Fprintf(out, "  源端      : %s(%s@%s:%d):%s\n", srcTarget.Name, srcTarget.User, srcTarget.Addr, srcTarget.Port, srcPath)
	}
	fmt.Fprintf(out, "  目标路径  : %s\n", opts.Dest)
	fmt.Fprintf(out, "  目标主机  : %s（共 %d 台，并发=%d，传输=%s）\n", joinTargetNames(targets), len(targets), opts.Forks, opts.Transport)

	if opts.DryRun {
		return nil, nil
	}

	// 3. Space preflight
	if !opts.NoSpaceCheck {
		if err := checkSyncSpace(ctx, pool, srcIsLocal, srcTarget, srcPath, targets, opts.Dest, cfg.SyncSpaceMarginPct, !opts.NoBecome, out); err != nil {
			return nil, err
		}
	}

	// 4. Optional pre-sync backup on targets
	if opts.Backup {
		qDst := sshpool.ShellQuote(opts.Dest)
		qBak := sshpool.ShellQuote(strings.TrimRight(opts.Dest, "/") + ".bak." + opts.RunID)
		sshpool.RunBatch(ctx, targets, opts.Forks, func(ctx context.Context, t sshpool.Target) (string, error) {
			_, err := pool.Exec(ctx, t, fmt.Sprintf("if [ -d %s ]; then cp -a %s %s; fi", qDst, qDst, qBak), sshpool.ExecOpts{Become: !opts.NoBecome})
			return "", err
		})
	}

	// 5. Execute by transport mode (tree/p2p/auto -> stream -> hub)
	var allResults []SyncHostResult
	streamTargets := targets

	if opts.Transport == "auto" || opts.Transport == "tree" || opts.Transport == "p2p" {
		okNames, fallback, treeErr := RunTreeSync(ctx, pool, srcIsLocal, srcTarget, srcPath, targets, opts.Dest, opts.Excludes, opts.Delete, !opts.NoBecome, opts.Forks, cfg.SyncProbeTimeoutSec, out)
		for _, n := range okNames {
			allResults = append(allResults, SyncHostResult{Host: n, OK: true, Transport: "tree"})
		}
		if treeErr != nil {
			fmt.Fprintf(out, "  [WARN] tree 模式不可用（%v），自动降级 stream\n", treeErr)
			streamTargets = targets
		} else {
			streamTargets = fallback
		}
	}

	if len(streamTargets) > 0 {
		var sRes []SyncHostResult
		if opts.Transport == "hub" && !srcIsLocal {
			sRes = runHubSync(ctx, pool, *srcTarget, srcPath, streamTargets, opts, out)
		} else {
			sRes = runStreamSync(ctx, pool, srcIsLocal, srcTarget, srcPath, streamTargets, opts, out)
		}
		allResults = append(allResults, sRes...)
	}

	// 6. Post attributes (--owner / --mode)
	if opts.Owner != "" || opts.Mode != "" {
		okSet := make(map[string]bool)
		for _, r := range allResults {
			if r.OK {
				okSet[r.Host] = true
			}
		}
		var postTargets []sshpool.Target
		for _, t := range targets {
			if okSet[t.Name] {
				postTargets = append(postTargets, t)
			}
		}
		applySyncAttrs(ctx, pool, postTargets, opts.Dest, opts.Owner, opts.Mode, !opts.NoBecome, opts.Forks)
	}

	return allResults, nil
}

func runStreamSync(
	ctx context.Context,
	pool *sshpool.Pool,
	srcIsLocal bool,
	srcTarget *sshpool.Target,
	srcPath string,
	targets []sshpool.Target,
	opts SyncOpts,
	out io.Writer,
) []SyncHostResult {
	var tarPayload []byte
	var tarErr error
	if srcIsLocal {
		tarPayload, tarErr = packDirToTar(srcPath, opts.Excludes, opts.Compress)
	} else {
		tarPayload, tarErr = pullRemoteDirTar(ctx, pool, *srcTarget, srcPath, opts.Excludes, opts.Compress, !opts.NoBecome)
	}
	if tarErr != nil {
		res := make([]SyncHostResult, len(targets))
		for i, t := range targets {
			res[i] = SyncHostResult{Host: t.Name, OK: false, Transport: "stream", Err: tarErr}
		}
		return res
	}

	batch := sshpool.RunBatch(ctx, targets, opts.Forks, func(ctx context.Context, t sshpool.Target) (string, error) {
		var lastErr error
		for attempt := 0; attempt <= opts.Retries; attempt++ {
			if err := pushTarToRemote(ctx, pool, t, tarPayload, opts.Dest, opts.Delete, opts.Compress, !opts.NoBecome); err == nil {
				fmt.Fprintf(out, "  [OK  ] %s (stream)\n", t.Name)
				return "ok", nil
			} else {
				lastErr = err
				if attempt < opts.Retries {
					time.Sleep(time.Duration(minInt(15, (attempt+1)*3)) * time.Second)
				}
			}
		}
		return "", lastErr
	})

	outRes := make([]SyncHostResult, len(batch))
	for i, b := range batch {
		outRes[i] = SyncHostResult{
			Host:      b.Target.Name,
			OK:        b.Err == nil,
			Transport: "stream",
			Dur:       b.Dur,
			Err:       b.Err,
		}
	}
	return outRes
}

func runHubSync(
	ctx context.Context,
	pool *sshpool.Pool,
	srcTarget sshpool.Target,
	srcPath string,
	targets []sshpool.Target,
	opts SyncOpts,
	out io.Writer,
) []SyncHostResult {
	stageDir := opts.TempDir
	if stageDir == "" {
		stageDir = filepath.Join(os.TempDir(), "kt-sync-"+opts.RunID)
	}
	if !opts.KeepTemp {
		defer os.RemoveAll(stageDir)
	}
	if err := os.MkdirAll(stageDir, 0755); err != nil {
		res := make([]SyncHostResult, len(targets))
		for i, t := range targets {
			res[i] = SyncHostResult{Host: t.Name, OK: false, Transport: "hub", Err: err}
		}
		return res
	}

	tarPayload, err := pullRemoteDirTar(ctx, pool, srcTarget, srcPath, opts.Excludes, opts.Compress, !opts.NoBecome)
	if err != nil {
		res := make([]SyncHostResult, len(targets))
		for i, t := range targets {
			res[i] = SyncHostResult{Host: t.Name, OK: false, Transport: "hub", Err: err}
		}
		return res
	}
	stageArchive := filepath.Join(stageDir, "stage.tar")
	if err := os.WriteFile(stageArchive, tarPayload, 0600); err != nil {
		res := make([]SyncHostResult, len(targets))
		for i, t := range targets {
			res[i] = SyncHostResult{Host: t.Name, OK: false, Transport: "hub", Err: err}
		}
		return res
	}

	batch := sshpool.RunBatch(ctx, targets, opts.Forks, func(ctx context.Context, t sshpool.Target) (string, error) {
		data, rErr := os.ReadFile(stageArchive)
		if rErr != nil {
			return "", rErr
		}
		if err := pushTarToRemote(ctx, pool, t, data, opts.Dest, opts.Delete, opts.Compress, !opts.NoBecome); err != nil {
			return "", err
		}
		fmt.Fprintf(out, "  [OK  ] %s (hub)\n", t.Name)
		return "ok", nil
	})

	outRes := make([]SyncHostResult, len(batch))
	for i, b := range batch {
		outRes[i] = SyncHostResult{
			Host:      b.Target.Name,
			OK:        b.Err == nil,
			Transport: "hub",
			Dur:       b.Dur,
			Err:       b.Err,
		}
	}
	return outRes
}

func packDirToTar(rootDir string, excludes []string, compress bool) ([]byte, error) {
	var buf bytes.Buffer
	var tw *tar.Writer
	var gz *gzip.Writer
	if compress {
		gz = gzip.NewWriter(&buf)
		tw = tar.NewWriter(gz)
	} else {
		tw = tar.NewWriter(&buf)
	}

	err := filepath.WalkDir(rootDir, func(cur string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(rootDir, cur)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if matchExclude(relSlash, d.Name(), excludes) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name = relSlash
		if d.IsDir() && !strings.HasSuffix(hdr.Name, "/") {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !d.IsDir() {
			f, err := os.Open(cur)
			if err != nil {
				return err
			}
			_, cErr := io.Copy(tw, f)
			_ = f.Close()
			if cErr != nil {
				return cErr
			}
		}
		return nil
	})
	_ = tw.Close()
	if gz != nil {
		_ = gz.Close()
	}
	return buf.Bytes(), err
}

func pullRemoteDirTar(ctx context.Context, pool *sshpool.Pool, src sshpool.Target, srcPath string, excludes []string, compress, become bool) ([]byte, error) {
	zFlag := ""
	if compress {
		zFlag = "-z"
	}
	var exclParts []string
	for _, pat := range excludes {
		exclParts = append(exclParts, "--exclude="+sshpool.ShellQuote(pat))
	}
	cmd := fmt.Sprintf("tar -cf - %s %s -C %s . | base64 | tr -d '\\n'", zFlag, strings.Join(exclParts, " "), sshpool.ShellQuote(srcPath))
	res, err := pool.Exec(ctx, src, cmd, sshpool.ExecOpts{Become: become, Timeout: 30 * time.Minute})
	if err != nil {
		return nil, fmt.Errorf("%s: 拉取远端目录失败: %w (%s)", src.Name, err, strings.TrimSpace(res.Stderr))
	}
	return base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
}

func pushTarToRemote(ctx context.Context, pool *sshpool.Pool, t sshpool.Target, tarData []byte, destPath string, deleteExtra, compress, become bool) error {
	zFlag := ""
	if compress {
		zFlag = "-z"
	}
	qDst := sshpool.ShellQuote(destPath)
	var prep strings.Builder
	prep.WriteString("set -e\n")
	if deleteExtra {
		prep.WriteString(fmt.Sprintf("rm -rf %s\n", qDst))
	}
	prep.WriteString(fmt.Sprintf("mkdir -p %s\n", qDst))

	tmpTar := fmt.Sprintf("/tmp/.kt-sync-%s.tar", GenerateSessionToken()[:12])
	// Upload archive via SFTP to /tmp then extract with sudo if needed
	tmpLocal, err := os.CreateTemp("", "kt-sync-*.tar")
	if err != nil {
		return err
	}
	tmpLocalPath := tmpLocal.Name()
	defer os.Remove(tmpLocalPath)
	if _, err := tmpLocal.Write(tarData); err != nil {
		_ = tmpLocal.Close()
		return err
	}
	_ = tmpLocal.Close()

	if err := pool.CopyPath(ctx, t, tmpLocalPath, tmpTar, sshpool.CopyOpts{Mode: 0600}); err != nil {
		return err
	}
	extractCmd := fmt.Sprintf("%strap 'rm -f %s' EXIT\ntar -xf %s %s -C %s\n",
		prep.String(), sshpool.ShellQuote(tmpTar), sshpool.ShellQuote(tmpTar), zFlag, qDst)
	res, err := pool.Exec(ctx, t, extractCmd, sshpool.ExecOpts{Become: become, Timeout: 30 * time.Minute})
	if err != nil {
		return fmt.Errorf("%s: 解压同步归档失败: %w (%s)", t.Name, err, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func checkSyncSpace(ctx context.Context, pool *sshpool.Pool, srcIsLocal bool, srcTarget *sshpool.Target, srcPath string, targets []sshpool.Target, destPath string, marginPct int, become bool, out io.Writer) error {
	var srcKB int64
	if srcIsLocal {
		_ = filepath.WalkDir(srcPath, func(_ string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if fi, iErr := d.Info(); iErr == nil {
					srcKB += (fi.Size() + 1023) / 1024
				}
			}
			return nil
		})
	} else if srcTarget != nil {
		res, err := pool.Exec(ctx, *srcTarget, fmt.Sprintf("du -sk %s | awk '{print $1}'", sshpool.ShellQuote(srcPath)), sshpool.ExecOpts{Become: become, Timeout: 60 * time.Second})
		if err != nil {
			return fmt.Errorf("无法读取源目录 %s:%s 大小: %w", srcTarget.Name, srcPath, err)
		}
		srcKB, _ = strconv.ParseInt(strings.TrimSpace(res.Stdout), 10, 64)
	}
	needKB := srcKB + (srcKB*int64(marginPct))/100 + 1024

	res := sshpool.RunBatch(ctx, targets, minInt(8, len(targets)), func(ctx context.Context, t sshpool.Target) (int64, error) {
		q := sshpool.ShellQuote(destPath)
		cmd := fmt.Sprintf("p=%s; cur=0; if [ -d \"$p\" ]; then cur=$(du -sk \"$p\" 2>/dev/null | awk '{print $1}'); fi; chk=\"$p\"; while [ ! -e \"$chk\" ] && [ \"$chk\" != \"/\" ]; do chk=$(dirname \"$chk\"); done; avail=$(df -Pk \"$chk\" 2>/dev/null | tail -n1 | awk '{print $4}'); printf '%%s %%s\\n' \"${avail:--1}\" \"${cur:-0}\"", q)
		r, err := pool.Exec(ctx, t, cmd, sshpool.ExecOpts{Become: become, Timeout: 30 * time.Second})
		if err != nil {
			return -1, err
		}
		fields := strings.Fields(r.Stdout)
		if len(fields) < 2 {
			return -1, nil
		}
		avail, _ := strconv.ParseInt(fields[0], 10, 64)
		cur, _ := strconv.ParseInt(fields[1], 10, 64)
		return avail + cur, nil
	})
	var errs []string
	for _, item := range res {
		if item.Err == nil && item.Value >= 0 && item.Value < needKB {
			errs = append(errs, fmt.Sprintf("%s(%s): 可用+现有 %d KB < 需要 %d KB", item.Target.Name, destPath, item.Value, needKB))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("目标节点磁盘空间不足：\n  - %s", strings.Join(errs, "\n  - "))
	}
	fmt.Fprintf(out, "  [OK  ] 磁盘空间预检通过（需 %d KB）\n", needKB)
	return nil
}

func applySyncAttrs(ctx context.Context, pool *sshpool.Pool, targets []sshpool.Target, destPath, owner, mode string, become bool, forks int) {
	if len(targets) == 0 {
		return
	}
	var cmds []string
	qDst := sshpool.ShellQuote(destPath)
	if owner != "" {
		cmds = append(cmds, fmt.Sprintf("chown -R %s %s", sshpool.ShellQuote(owner), qDst))
	}
	if mode != "" {
		cmds = append(cmds, fmt.Sprintf("chmod -R %s %s", sshpool.ShellQuote(mode), qDst))
	}
	full := strings.Join(cmds, " && ")
	sshpool.RunBatch(ctx, targets, forks, func(ctx context.Context, t sshpool.Target) (string, error) {
		_, err := pool.Exec(ctx, t, full, sshpool.ExecOpts{Become: become, Timeout: 60 * time.Second})
		return "", err
	})
}

func matchInventoryHost(inv *config.Inventory, hostPart string) *config.Host {
	if inv == nil {
		return nil
	}
	if h, ok := inv.LookupHost(hostPart); ok {
		return &h
	}
	for i := range inv.Hosts {
		if inv.Hosts[i].Addr == hostPart {
			return &inv.Hosts[i]
		}
	}
	return nil
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func encodeBase64String(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}
