package modules

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"kt/internal/config"
	"kt/internal/sshpool"
	"kt/internal/tx"
)

// DiskInitOpts holds parameters for ./kt disk init.
type DiskInitOpts struct {
	Device        string
	MountDir      string
	FS            string
	MountOpts     string
	Label         string
	Owner         string
	ModePerm      string
	AllowNonempty bool
	DryRun        bool
	Forks         int
}

// DiskHostOutcome holds disk ls or disk init output for one host.
type DiskHostOutcome struct {
	Host   string
	State  string
	Stdout string
	Stderr string
}

var diskStateRe = regexp.MustCompile(`(?m)^KT_DISK_STATE=([A-Z_]+)$`)

// RunDiskLS executes disk_ls.sh across targets concurrently.
func RunDiskLS(ctx context.Context, pool *sshpool.Pool, targets []sshpool.Target, rootDir string, forks int) ([]DiskHostOutcome, error) {
	script, err := LoadScript(rootDir, "lib/disk/disk_ls.sh", "disk_ls.sh")
	if err != nil {
		return nil, err
	}
	results := sshpool.RunBatch(ctx, targets, forks, func(ctx context.Context, t sshpool.Target) (DiskHostOutcome, error) {
		res, execErr := pool.Exec(ctx, t, stripShebang(script), sshpool.ExecOpts{
			Become:  true,
			Shell:   "/bin/bash",
			Timeout: 30 * time.Second,
		})
		out := DiskHostOutcome{
			Host:   t.Name,
			Stdout: res.Stdout,
			Stderr: res.Stderr,
		}
		if execErr != nil {
			return out, fmt.Errorf("%s: 磁盘盘点失败: %w (%s)", t.Name, execErr, strings.TrimSpace(res.Stderr))
		}
		return out, nil
	})
	outcomes := make([]DiskHostOutcome, len(results))
	var firstErr error
	for i, r := range results {
		outcomes[i] = r.Value
		if r.Err != nil && firstErr == nil {
			firstErr = r.Err
		}
	}
	return outcomes, firstErr
}

// ValidateDiskInitOpts performs local safety validation matching 60-disk.yml and cmd-disk.sh.
func ValidateDiskInitOpts(opts *DiskInitOpts, cfg *config.Config) error {
	if opts.Device == "" {
		return fmt.Errorf("未指定块设备")
	}
	if !strings.HasPrefix(opts.Device, "/") {
		opts.Device = "/dev/" + opts.Device
	}
	devRe := regexp.MustCompile(`^/dev/[A-Za-z0-9_./-]+$`)
	if !devRe.MatchString(opts.Device) || strings.Contains(opts.Device, "..") {
		return fmt.Errorf("非法块设备路径：%s（示例：vdd 或 /dev/vdd）", opts.Device)
	}

	for opts.MountDir != "/" && strings.HasSuffix(opts.MountDir, "/") {
		opts.MountDir = strings.TrimSuffix(opts.MountDir, "/")
	}
	if !strings.HasPrefix(opts.MountDir, "/") || strings.ContainsAny(opts.MountDir, " \t\n\r") || strings.Contains(opts.MountDir, "..") {
		return fmt.Errorf("挂载点必须是合法的绝对路径且不能包含空白：%s", opts.MountDir)
	}
	for _, prot := range cfg.DiskProtectedMountDirs {
		if opts.MountDir == prot {
			return fmt.Errorf("禁止将磁盘挂载到系统关键目录：%s", opts.MountDir)
		}
	}
	if opts.FS != "xfs" && opts.FS != "ext4" {
		return fmt.Errorf("--fs 仅支持 xfs 或 ext4，当前：%s", opts.FS)
	}
	if opts.MountOpts == "" || strings.ContainsAny(opts.MountOpts, " \t\n\r") {
		return fmt.Errorf("--opts 不能为空且不能包含空白字符，当前：%s", opts.MountOpts)
	}
	if opts.ModePerm != "" {
		if !regexp.MustCompile(`^[0-7]{3,4}$`).MatchString(opts.ModePerm) {
			return fmt.Errorf("--mode 必须是 3~4 位八进制权限（如 0755），当前：%s", opts.ModePerm)
		}
	}
	return nil
}

// RunDiskInit executes remote safety preflight -> /etc/fstab backup -> mkfs & mount.
func RunDiskInit(ctx context.Context, pool *sshpool.Pool, targets []sshpool.Target, rootDir, runID string, cfg *config.Config, opts DiskInitOpts) ([]DiskHostOutcome, error) {
	if err := ValidateDiskInitOpts(&opts, cfg); err != nil {
		return nil, err
	}
	script, err := LoadScript(rootDir, "lib/disk/disk_init.sh", "disk_init.sh")
	if err != nil {
		return nil, err
	}
	body := stripShebang(script)

	results := sshpool.RunBatch(ctx, targets, opts.Forks, func(ctx context.Context, t sshpool.Target) (DiskHostOutcome, error) {
		checkCmd := buildDiskScriptCmd(body, "check", opts)
		res, execErr := pool.Exec(ctx, t, checkCmd, sshpool.ExecOpts{
			Become:  true,
			Shell:   "/bin/bash",
			Timeout: 45 * time.Second,
		})
		state := parseDiskState(res.Stdout)
		out := DiskHostOutcome{
			Host:   t.Name,
			State:  state,
			Stdout: res.Stdout,
			Stderr: res.Stderr,
		}
		if execErr != nil || state == "BLOCKED" {
			return out, fmt.Errorf("%s: 磁盘预检未通过 (state=%s): %s", t.Name, state, strings.TrimSpace(res.Stdout+" "+res.Stderr))
		}
		if opts.DryRun || (state != "READY" && state != "FIX_FSTAB") {
			return out, nil
		}

		if _, _, bErr := tx.BackupFiles(ctx, pool, t, rootDir, "disk", runID, []string{"/etc/fstab"}); bErr != nil {
			return out, bErr
		}

		applyCmd := buildDiskScriptCmd(body, "apply", opts)
		aRes, aErr := pool.Exec(ctx, t, applyCmd, sshpool.ExecOpts{
			Become:  true,
			Shell:   "/bin/bash",
			Timeout: 300 * time.Second,
		})
		out.Stdout = aRes.Stdout
		out.Stderr = aRes.Stderr
		if aState := parseDiskState(aRes.Stdout); aState != "" {
			out.State = aState
		}
		if aErr != nil {
			return out, fmt.Errorf("%s: 磁盘初始化失败: %w (%s)", t.Name, aErr, strings.TrimSpace(aRes.Stderr))
		}
		return out, nil
	})

	outcomes := make([]DiskHostOutcome, len(results))
	var firstErr error
	for i, r := range results {
		outcomes[i] = r.Value
		if r.Err != nil && firstErr == nil {
			firstErr = r.Err
		}
	}
	return outcomes, firstErr
}

func buildDiskScriptCmd(body, mode string, opts DiskInitOpts) string {
	allowStr := "false"
	if opts.AllowNonempty {
		allowStr = "true"
	}
	args := []string{
		"set --",
		"--mode", sshpool.ShellQuote(mode),
		"--device", sshpool.ShellQuote(opts.Device),
		"--mount-dir", sshpool.ShellQuote(opts.MountDir),
		"--fs", sshpool.ShellQuote(opts.FS),
		"--opts", sshpool.ShellQuote(opts.MountOpts),
		"--label", sshpool.ShellQuote(opts.Label),
		"--owner", sshpool.ShellQuote(opts.Owner),
		"--mode-perm", sshpool.ShellQuote(opts.ModePerm),
		"--allow-nonempty", sshpool.ShellQuote(allowStr),
	}
	return strings.Join(args, " ") + "\n" + body
}

func parseDiskState(stdout string) string {
	matches := diskStateRe.FindAllStringSubmatch(strings.ReplaceAll(stdout, "\r\n", "\n"), -1)
	if len(matches) == 0 {
		return "BLOCKED"
	}
	return matches[len(matches)-1][1]
}
