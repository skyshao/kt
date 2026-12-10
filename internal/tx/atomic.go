package tx

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"kt/internal/sshpool"
)

// FileSpec describes a target remote file to deploy atomically.
type FileSpec struct {
	Path    string
	Content []byte
	Mode    os.FileMode
	Owner   string
}

// FileChange captures change state and optional diff for one file.
type FileChange struct {
	Path    string
	Changed bool
	IsNew   bool
	Diff    string
}

// ApplyResult summarizes an atomic multi-file deployment.
type ApplyResult struct {
	Changed bool
	Files   []FileChange
}

// ApplyFiles checks remote state in 1 SSH round-trip, computes diffs, and when
// !dryRun deploys all changed files in 1 atomic SSH transaction.
func ApplyFiles(ctx context.Context, pool *sshpool.Pool, t sshpool.Target, specs []FileSpec, dryRun, showDiff bool) (ApplyResult, error) {
	var result ApplyResult
	if len(specs) == 0 {
		return result, nil
	}

	remoteStates, err := fetchRemoteFileStates(ctx, pool, t, specs, showDiff)
	if err != nil {
		return result, err
	}

	var toWrite []FileSpec
	for _, sp := range specs {
		wantSum := sha256Hex(sp.Content)
		st, exists := remoteStates[sp.Path]
		ch := FileChange{
			Path:  sp.Path,
			IsNew: !exists,
		}
		if !exists || st.sha256 != wantSum {
			ch.Changed = true
			result.Changed = true
			toWrite = append(toWrite, sp)
			if showDiff {
				ch.Diff = buildLineDiff(sp.Path, st.content, string(sp.Content), !exists)
			}
		}
		result.Files = append(result.Files, ch)
	}

	if dryRun || len(toWrite) == 0 {
		return result, nil
	}

	if err := deployFilesAtomic(ctx, pool, t, toWrite); err != nil {
		return result, err
	}
	return result, nil
}

type remoteFileState struct {
	exists  bool
	sha256  string
	content string
}

func fetchRemoteFileStates(ctx context.Context, pool *sshpool.Pool, t sshpool.Target, specs []FileSpec, includeContent bool) (map[string]remoteFileState, error) {
	var sb strings.Builder
	sb.WriteString("set -e\n")
	for i, sp := range specs {
		q := sshpool.ShellQuote(sp.Path)
		sb.WriteString(fmt.Sprintf("if [ -f %s ]; then\n", q))
		sb.WriteString(fmt.Sprintf("  sum=$(sha256sum %s 2>/dev/null | awk '{print $1}' || shasum -a 256 %s 2>/dev/null | awk '{print $1}')\n", q, q))
		sb.WriteString(fmt.Sprintf("  printf 'F|%d|1|%%s\\n' \"$sum\"\n", i))
		if includeContent {
			sb.WriteString(fmt.Sprintf("  sz=$(stat -c '%%s' %s 2>/dev/null || wc -c < %s)\n", q, q))
			sb.WriteString("  if [ \"${sz:-0}\" -le 524288 ]; then\n")
			sb.WriteString(fmt.Sprintf("    printf 'C_BEGIN|%d\\n'\n", i))
			sb.WriteString(fmt.Sprintf("    base64 %s | tr -d '\\n'\n", q))
			sb.WriteString(fmt.Sprintf("    printf '\\nC_END|%d\\n'\n", i))
			sb.WriteString("  fi\n")
		}
		sb.WriteString("else\n")
		sb.WriteString(fmt.Sprintf("  printf 'F|%d|0|\\n'\n", i))
		sb.WriteString("fi\n")
	}

	res, err := pool.Exec(ctx, t, sb.String(), sshpool.ExecOpts{
		Become:  true,
		Timeout: 30 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("%s: 读取远端文件状态失败: %w (%s)", t.Name, err, strings.TrimSpace(res.Stderr))
	}

	out := make(map[string]remoteFileState, len(specs))
	lines := strings.Split(strings.ReplaceAll(res.Stdout, "\r\n", "\n"), "\n")
	curIdx := -1
	var b64 strings.Builder
	for _, line := range lines {
		if strings.HasPrefix(line, "C_BEGIN|") {
			_, _ = fmt.Sscanf(line, "C_BEGIN|%d", &curIdx)
			b64.Reset()
			continue
		}
		if strings.HasPrefix(line, "C_END|") {
			if curIdx >= 0 && curIdx < len(specs) {
				if raw, decErr := base64.StdEncoding.DecodeString(b64.String()); decErr == nil {
					p := specs[curIdx].Path
					st := out[p]
					st.content = string(raw)
					out[p] = st
				}
			}
			curIdx = -1
			b64.Reset()
			continue
		}
		if curIdx >= 0 {
			b64.WriteString(strings.TrimSpace(line))
			continue
		}
		if strings.HasPrefix(line, "F|") {
			parts := strings.SplitN(line, "|", 4)
			if len(parts) == 4 {
				var idx int
				_, _ = fmt.Sscanf(parts[1], "%d", &idx)
				if idx >= 0 && idx < len(specs) {
					p := specs[idx].Path
					st := out[p]
					st.exists = parts[2] == "1"
					st.sha256 = strings.TrimSpace(parts[3])
					out[p] = st
				}
			}
		}
	}
	return out, nil
}

func deployFilesAtomic(ctx context.Context, pool *sshpool.Pool, t sshpool.Target, specs []FileSpec) error {
	var sb strings.Builder
	sb.WriteString("set -e\n")
	for _, sp := range specs {
		mode := sp.Mode
		if mode == 0 {
			mode = 0644
		}
		dir := path.Dir(sp.Path)
		qDir := sshpool.ShellQuote(dir)
		qDst := sshpool.ShellQuote(sp.Path)
		b64 := base64.StdEncoding.EncodeToString(sp.Content)

		sb.WriteString(fmt.Sprintf("mkdir -p %s\n", qDir))
		sb.WriteString(fmt.Sprintf("_kt_tmp=$(mktemp %s/.kt-tmp.XXXXXX)\n", qDir))
		sb.WriteString("trap 'rm -f \"$_kt_tmp\"' EXIT\n")
		sb.WriteString(fmt.Sprintf("printf '%%s' %s | base64 -d > \"$_kt_tmp\"\n", sshpool.ShellQuote(b64)))
		sb.WriteString(fmt.Sprintf("chmod %04o \"$_kt_tmp\"\n", mode))
		if sp.Owner != "" {
			sb.WriteString(fmt.Sprintf("chown %s \"$_kt_tmp\"\n", sshpool.ShellQuote(sp.Owner)))
		}
		sb.WriteString(fmt.Sprintf("mv -f \"$_kt_tmp\" %s\n", qDst))
		sb.WriteString("trap - EXIT\n")
	}

	res, err := pool.Exec(ctx, t, sb.String(), sshpool.ExecOpts{
		Become:  true,
		Timeout: 60 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("%s: 原子写入文件失败: %w (%s)", t.Name, err, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func buildLineDiff(filePath, oldText, newText string, isNew bool) string {
	var out strings.Builder
	if isNew {
		fmt.Fprintf(&out, "--- /dev/null\n+++ %s\n", filePath)
		for _, line := range strings.Split(strings.TrimSuffix(newText, "\n"), "\n") {
			if newText == "" {
				break
			}
			fmt.Fprintf(&out, "+ %s\n", line)
		}
		return out.String()
	}

	oldLines := strings.Split(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n")
	newLines := strings.Split(strings.ReplaceAll(newText, "\r\n", "\n"), "\n")
	fmt.Fprintf(&out, "--- %s (before)\n+++ %s (after)\n", filePath, filePath)

	oldSet := make(map[string]bool, len(oldLines))
	for _, l := range oldLines {
		oldSet[l] = true
	}
	newSet := make(map[string]bool, len(newLines))
	for _, l := range newLines {
		newSet[l] = true
	}
	for _, l := range oldLines {
		if l != "" && !newSet[l] {
			fmt.Fprintf(&out, "- %s\n", l)
		}
	}
	for _, l := range newLines {
		if l != "" && !oldSet[l] {
			fmt.Fprintf(&out, "+ %s\n", l)
		}
	}
	return out.String()
}
