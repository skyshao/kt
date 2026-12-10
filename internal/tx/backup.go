// Package tx implements single-connection remote file backup/restore and
// idempotent atomic multi-file deployment over sshpool.
package tx

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"kt/internal/sshpool"
)

// BackedUpFile records metadata for one file backed up from a remote node.
type BackedUpFile struct {
	Host  string
	Path  string
	Size  int64
	Mtime int64
}

// BackupSummary summarizes backups for one service under backup/<service>.
type BackupSummary struct {
	Service   string
	HostCount int
	LatestRun string
	FileCount int
	SizeBytes int64
}

// BackupFiles fetches all existing remote paths in one pooled SSH round-trip,
// extracts them under <root>/backup/<service>/<host>/<run_id>/, and writes MANIFEST.txt.
func BackupFiles(ctx context.Context, pool *sshpool.Pool, t sshpool.Target, rootDir, service, runID string, paths []string) ([]BackedUpFile, []string, error) {
	if len(paths) == 0 {
		return nil, nil, nil
	}

	// Deduplicate preserving order
	seen := make(map[string]bool, len(paths))
	var unique []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		unique = append(unique, p)
	}

	var sb strings.Builder
	sb.WriteString("set -e\n")
	sb.WriteString("set --\n")
	for _, p := range unique {
		q := sshpool.ShellQuote(p)
		sb.WriteString(fmt.Sprintf("if [ -e %s ]; then\n", q))
		sb.WriteString(fmt.Sprintf("  sz=$(stat -c '%%s' %s 2>/dev/null || wc -c < %s)\n", q, q))
		sb.WriteString(fmt.Sprintf("  mt=$(stat -c '%%Y' %s 2>/dev/null || echo 0)\n", q))
		sb.WriteString(fmt.Sprintf("  printf 'META|%%s|%%s|%%s\\n' %s \"$sz\" \"$mt\"\n", q))
		sb.WriteString(fmt.Sprintf("  set -- \"$@\" %s\n", q))
		sb.WriteString("else\n")
		sb.WriteString(fmt.Sprintf("  printf 'ABSENT|%%s\\n' %s\n", q))
		sb.WriteString("fi\n")
	}
	sb.WriteString("if [ $# -gt 0 ]; then\n")
	sb.WriteString("  echo 'TAR_BEGIN'\n")
	sb.WriteString("  tar -chf - \"$@\" 2>/dev/null | base64 | tr -d '\\n'\n")
	sb.WriteString("  echo ''\n")
	sb.WriteString("  echo 'TAR_END'\n")
	sb.WriteString("fi\n")

	res, err := pool.Exec(ctx, t, sb.String(), sshpool.ExecOpts{
		Become:  true,
		Timeout: 60 * time.Second,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("%s: 备份远端文件失败: %w (%s)", t.Name, err, strings.TrimSpace(res.Stderr))
	}

	meta, absent, tarB64 := parseBackupOutput(res.Stdout)
	for i := range meta {
		meta[i].Host = t.Name
	}

	if len(meta) == 0 {
		return nil, absent, nil
	}

	tarBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(tarB64))
	if err != nil {
		return nil, absent, fmt.Errorf("%s: 解码备份归档失败: %w", t.Name, err)
	}

	destBase := filepath.Join(rootDir, "backup", service, t.Name, runID)
	if err := os.MkdirAll(destBase, 0755); err != nil {
		return nil, absent, err
	}
	if err := extractTarToDir(tarBytes, destBase); err != nil {
		return nil, absent, fmt.Errorf("%s: 解压备份归档失败: %w", t.Name, err)
	}

	if err := writeManifest(destBase, t.Name, runID, meta); err != nil {
		return nil, absent, err
	}
	return meta, absent, nil
}

func parseBackupOutput(stdout string) (meta []BackedUpFile, absent []string, tarB64 string) {
	lines := strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n")
	inTar := false
	var b64 strings.Builder
	for _, line := range lines {
		if line == "TAR_BEGIN" {
			inTar = true
			continue
		}
		if line == "TAR_END" {
			inTar = false
			continue
		}
		if inTar {
			b64.WriteString(strings.TrimSpace(line))
			continue
		}
		if strings.HasPrefix(line, "META|") {
			parts := strings.SplitN(line, "|", 4)
			if len(parts) == 4 {
				sz, _ := strconv.ParseInt(parts[2], 10, 64)
				mt, _ := strconv.ParseInt(parts[3], 10, 64)
				meta = append(meta, BackedUpFile{
					Path:  parts[1],
					Size:  sz,
					Mtime: mt,
				})
			}
		} else if strings.HasPrefix(line, "ABSENT|") {
			absent = append(absent, strings.TrimPrefix(line, "ABSENT|"))
		}
	}
	return meta, absent, b64.String()
}

func extractTarToDir(tarBytes []byte, destBase string) error {
	tr := tar.NewReader(bytes.NewReader(tarBytes))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		clean := path.Clean("/" + strings.TrimPrefix(hdr.Name, "./"))
		clean = strings.TrimPrefix(clean, "/")
		if clean == "" || clean == "." {
			continue
		}
		targetPath := filepath.Join(destBase, filepath.FromSlash(clean))
		if !strings.HasPrefix(targetPath, filepath.Clean(destBase)+string(os.PathSeparator)) {
			return fmt.Errorf("unsafe tar path: %s", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode) & 0777
			if mode == 0 {
				mode = 0644
			}
			f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		}
	}
}

func writeManifest(destBase, host, runID string, meta []BackedUpFile) error {
	manifestPath := filepath.Join(destBase, "MANIFEST.txt")
	existing, _ := os.ReadFile(manifestPath)
	seenLines := make(map[string]bool)
	for _, l := range strings.Split(string(existing), "\n") {
		if t := strings.TrimSpace(l); t != "" {
			seenLines[t] = true
		}
	}

	var buf bytes.Buffer
	if len(existing) > 0 {
		buf.Write(existing)
		if existing[len(existing)-1] != '\n' {
			buf.WriteByte('\n')
		}
	}
	for _, m := range meta {
		line := fmt.Sprintf("%s %s size=%d mtime=%d run=%s", host, m.Path, m.Size, m.Mtime, runID)
		if !seenLines[line] {
			buf.WriteString(line)
			buf.WriteByte('\n')
			seenLines[line] = true
		}
	}
	return os.WriteFile(manifestPath, buf.Bytes(), 0644)
}

// ListBackups enumerates backup summaries across all services under <root>/backup.
func ListBackups(rootDir string) ([]BackupSummary, error) {
	broot := filepath.Join(rootDir, "backup")
	entries, err := os.ReadDir(broot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []BackupSummary
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		svc := e.Name()
		svcDir := filepath.Join(broot, svc)
		hostEntries, err := os.ReadDir(svcDir)
		if err != nil {
			continue
		}
		sum := BackupSummary{Service: svc}
		var runs []string
		for _, he := range hostEntries {
			if !he.IsDir() {
				continue
			}
			sum.HostCount++
			hostDir := filepath.Join(svcDir, he.Name())
			runEntries, _ := os.ReadDir(hostDir)
			for _, re := range runEntries {
				if re.IsDir() {
					runs = append(runs, re.Name())
				}
			}
		}
		if len(runs) > 0 {
			sort.Strings(runs)
			sum.LatestRun = runs[len(runs)-1]
		}
		_ = filepath.WalkDir(svcDir, func(_ string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() || d.Name() == "MANIFEST.txt" {
				return nil
			}
			sum.FileCount++
			if fi, err := d.Info(); err == nil {
				sum.SizeBytes += fi.Size()
			}
			return nil
		})
		out = append(out, sum)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out, nil
}

// LatestRunForService finds the latest run_id directory for a service.
func LatestRunForService(rootDir, service string) (string, error) {
	svcDir := filepath.Join(rootDir, "backup", service)
	hostEntries, err := os.ReadDir(svcDir)
	if err != nil {
		return "", err
	}
	var runs []string
	for _, he := range hostEntries {
		if !he.IsDir() {
			continue
		}
		runEntries, _ := os.ReadDir(filepath.Join(svcDir, he.Name()))
		for _, re := range runEntries {
			if re.IsDir() {
				runs = append(runs, re.Name())
			}
		}
	}
	if len(runs) == 0 {
		return "", fmt.Errorf("%s 下没有任何 run 目录", service)
	}
	sort.Strings(runs)
	return runs[len(runs)-1], nil
}

// ShowBackup lists all backed-up relative paths (host/run_id/...) for a service and run_id.
func ShowBackup(rootDir, service, runID string) ([]string, string, error) {
	svcDir := filepath.Join(rootDir, "backup", service)
	if _, err := os.Stat(svcDir); err != nil {
		return nil, "", fmt.Errorf("没有 %s 的备份（%s 不存在）", service, svcDir)
	}
	if runID == "" {
		var err error
		runID, err = LatestRunForService(rootDir, service)
		if err != nil {
			return nil, "", err
		}
	}

	var files []string
	hostEntries, err := os.ReadDir(svcDir)
	if err != nil {
		return nil, runID, err
	}
	for _, he := range hostEntries {
		if !he.IsDir() {
			continue
		}
		runDir := filepath.Join(svcDir, he.Name(), runID)
		if _, err := os.Stat(runDir); err != nil {
			continue
		}
		_ = filepath.WalkDir(runDir, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() || d.Name() == "MANIFEST.txt" {
				return nil
			}
			rel, err := filepath.Rel(svcDir, p)
			if err == nil {
				files = append(files, filepath.ToSlash(rel))
			}
			return nil
		})
	}
	sort.Strings(files)
	return files, runID, nil
}

// RestoreFilePlan maps one backed-up local file to its original remote path.
type RestoreFilePlan struct {
	LocalPath  string
	RemotePath string
	Mode       os.FileMode
}

// CollectRestorePlan builds per-host restore file lists matching hostPattern (glob, empty=all).
func CollectRestorePlan(rootDir, service, runID, hostPattern string) (map[string][]RestoreFilePlan, string, error) {
	if runID == "" {
		var err error
		runID, err = LatestRunForService(rootDir, service)
		if err != nil {
			return nil, "", err
		}
	}
	svcDir := filepath.Join(rootDir, "backup", service)
	hostEntries, err := os.ReadDir(svcDir)
	if err != nil {
		return nil, runID, err
	}
	plan := make(map[string][]RestoreFilePlan)
	for _, he := range hostEntries {
		if !he.IsDir() {
			continue
		}
		host := he.Name()
		if hostPattern != "" {
			if ok, _ := path.Match(hostPattern, host); !ok {
				continue
			}
		}
		runDir := filepath.Join(svcDir, host, runID)
		if _, err := os.Stat(runDir); err != nil {
			continue
		}
		var items []RestoreFilePlan
		_ = filepath.WalkDir(runDir, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() || d.Name() == "MANIFEST.txt" {
				return nil
			}
			rel, err := filepath.Rel(runDir, p)
			if err != nil {
				return nil
			}
			var mode os.FileMode = 0644
			if fi, err := d.Info(); err == nil {
				mode = fi.Mode().Perm()
			}
			items = append(items, RestoreFilePlan{
				LocalPath:  p,
				RemotePath: "/" + filepath.ToSlash(rel),
				Mode:       mode,
			})
			return nil
		})
		if len(items) > 0 {
			sort.Slice(items, func(i, j int) bool { return items[i].RemotePath < items[j].RemotePath })
			plan[host] = items
		}
	}
	return plan, runID, nil
}

// RestoreBackup pushes backed-up files back to target hosts concurrently via sshpool.
func RestoreBackup(ctx context.Context, pool *sshpool.Pool, targets []sshpool.Target, plan map[string][]RestoreFilePlan, forks int, dryRun bool) []sshpool.HostResult[int] {
	return sshpool.RunBatch(ctx, targets, forks, func(ctx context.Context, t sshpool.Target) (int, error) {
		items := plan[t.Name]
		if len(items) == 0 || dryRun {
			return len(items), nil
		}
		for _, it := range items {
			if err := pool.CopyPath(ctx, t, it.LocalPath, it.RemotePath, sshpool.CopyOpts{
				Become: true,
				Mode:   it.Mode,
				Backup: true,
			}); err != nil {
				return 0, err
			}
		}
		return len(items), nil
	})
}
