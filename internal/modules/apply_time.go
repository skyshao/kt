package modules

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"kt/internal/config"
	"kt/internal/sshpool"
	"kt/internal/tx"
)

// ApplyHostOutcome captures the result of an apply module on one host.
type ApplyHostOutcome struct {
	Host    string
	Changed bool
	Notes   []string
	Diffs   []string
	Report  HostReport
}

func formatChronyServerLine(target string, forceFastPoll bool) string {
	if forceFastPoll || net.ParseIP(strings.TrimSpace(target)) != nil {
		return fmt.Sprintf("server %s iburst minpoll 4 maxpoll 6\n", target)
	}
	return fmt.Sprintf("server %s iburst\n", target)
}

// RenderChronyConf renders chrony.conf for the node.
func RenderChronyConf(h config.Host, cfg *config.Config, inv *config.Inventory, runID string) string {
	srvHost, srvIP := ResolveLocalNTPServer(h, inv)
	isServer := isNTPServer(h, srvHost)

	var sb strings.Builder
	sb.WriteString("# 由 kt 生成，请勿手工编辑\n")
	sb.WriteString(fmt.Sprintf("# 生成于 run_id=%s   模式=%s\n", runID, cfg.TimeNTPMode))

	if cfg.TimeNTPMode == "local" && isServer {
		sb.WriteString("# 本机是内网时间源：向上游取时，同时对内网提供授时\n")
		for _, s := range cfg.TimeNTPUpstreams {
			sb.WriteString(formatChronyServerLine(s, true))
		}
		sb.WriteString(fmt.Sprintf("allow %s\n", cfg.TimeNTPAllowCIDR))
		sb.WriteString("local stratum 10\n")
	} else if cfg.TimeNTPMode == "local" {
		sb.WriteString("# 内网时间客户端：只信任内网时间源\n")
		sb.WriteString(formatChronyServerLine(srvIP, true))
	} else {
		sb.WriteString("# external 模式：直接指向上游\n")
		for _, s := range cfg.TimeNTPUpstreams {
			sb.WriteString(formatChronyServerLine(s, false))
		}
		if cfg.TimeNTPFallbackPublic {
			sb.WriteString("# 公网兜底（纯内网环境请把 time_ntp_fallback_public 置为 false）\n")
			sb.WriteString("pool ntp.aliyun.com iburst\n")
		}
	}

	sb.WriteString("\ndriftfile /var/lib/chrony/drift\n")
	sb.WriteString("# 前 3 次校时允许大步长跳变：离线环境上电后时钟可能偏几分钟甚至更多\n")
	sb.WriteString("makestep 1.0 3\n")
	sb.WriteString("rtcsync\n")
	return sb.String()
}

// RenderNTPConf renders ntp.conf for the node.
func RenderNTPConf(h config.Host, cfg *config.Config, inv *config.Inventory, runID string) string {
	srvHost, srvIP := ResolveLocalNTPServer(h, inv)
	isServer := isNTPServer(h, srvHost)
	allowNet, allowMask := cidrToNetAndMask(cfg.TimeNTPAllowCIDR)

	var sb strings.Builder
	sb.WriteString("# 由 kt 生成，请勿手工编辑\n")
	sb.WriteString(fmt.Sprintf("# 生成于 run_id=%s   实现=ntpd   模式=%s\n\n", runID, cfg.TimeNTPMode))
	sb.WriteString("driftfile /var/lib/ntp/ntp.drift\n\n")
	sb.WriteString("restrict default kod nomodify notrap nopeer noquery\n")
	sb.WriteString("restrict -6 default kod nomodify notrap nopeer noquery\n")
	sb.WriteString("restrict 127.0.0.1\n")
	sb.WriteString("restrict -6 ::1\n\n")

	if cfg.TimeNTPMode == "local" && isServer {
		sb.WriteString("# 本机是内网时间源：向上游取时，同时允许内网客户端同步\n")
		for _, s := range cfg.TimeNTPUpstreams {
			sb.WriteString(fmt.Sprintf("server %s iburst\n", s))
		}
		sb.WriteString("# 离线兜底：上游全部不可达时使用本地时钟授时\n")
		sb.WriteString("server 127.127.1.0\n")
		sb.WriteString("fudge 127.127.1.0 stratum 10\n")
		sb.WriteString(fmt.Sprintf("restrict %s mask %s nomodify notrap\n", allowNet, allowMask))
	} else if cfg.TimeNTPMode == "local" {
		sb.WriteString("# 内网时间客户端：仅同步内网时间源\n")
		sb.WriteString(fmt.Sprintf("server %s iburst\n", srvIP))
	} else {
		sb.WriteString("# external 模式：直接指向上游\n")
		for _, s := range cfg.TimeNTPUpstreams {
			sb.WriteString(fmt.Sprintf("server %s iburst\n", s))
		}
		if cfg.TimeNTPFallbackPublic {
			sb.WriteString("pool ntp.aliyun.com iburst\n")
		}
	}
	return sb.String()
}

// RenderTimesyncdConf renders timesyncd.conf for the node.
func RenderTimesyncdConf(h config.Host, cfg *config.Config, inv *config.Inventory, runID string) string {
	_, srvIP := ResolveLocalNTPServer(h, inv)
	var sb strings.Builder
	sb.WriteString("# 由 kt 生成，请勿手工编辑\n")
	sb.WriteString(fmt.Sprintf("# 生成于 run_id=%s   实现=systemd-timesyncd   模式=%s\n", runID, cfg.TimeNTPMode))
	sb.WriteString("[Time]\n")
	if cfg.TimeNTPMode == "local" {
		sb.WriteString(fmt.Sprintf("NTP=%s\n", srvIP))
	} else {
		sb.WriteString(fmt.Sprintf("NTP=%s\n", strings.Join(cfg.TimeNTPUpstreams, " ")))
		if cfg.TimeNTPFallbackPublic {
			sb.WriteString("FallbackNTP=ntp.aliyun.com\n")
		}
	}
	return sb.String()
}

func isNTPServer(h config.Host, srvHost string) bool {
	if h.Name == srvHost {
		return true
	}
	for _, g := range h.Groups {
		if g == "ntp_server" {
			return true
		}
	}
	return false
}

func cidrToNetAndMask(cidr string) (string, string) {
	if cidr == "" {
		cidr = "10.0.0.0/8"
	}
	parts := strings.SplitN(cidr, "/", 2)
	netIP := parts[0]
	prefix := 24
	if len(parts) == 2 {
		if p, err := strconv.Atoi(parts[1]); err == nil && p >= 0 && p <= 32 {
			prefix = p
		}
	}
	mask := net.CIDRMask(prefix, 32)
	return netIP, fmt.Sprintf("%d.%d.%d.%d", mask[0], mask[1], mask[2], mask[3])
}

// RunApplyTime executes time check -> backup -> atomic config apply -> service restart -> makestep.
func RunApplyTime(
	ctx context.Context,
	pool *sshpool.Pool,
	hosts []config.Host,
	targets []sshpool.Target,
	inv *config.Inventory,
	cfg *config.Config,
	rootDir, runID string,
	forks int,
	dryRun, showDiff bool,
) ([]ApplyHostOutcome, error) {
	if forks <= 0 {
		forks = cfg.ExecDefaultForks
	}
	timeScript, err := LoadScript("time_probe.sh")
	if err != nil {
		return nil, err
	}
	hostByName := make(map[string]config.Host, len(hosts))
	for _, h := range hosts {
		hostByName[h.Name] = h
	}

	results := sshpool.RunBatch(ctx, targets, forks, func(ctx context.Context, t sshpool.Target) (ApplyHostOutcome, error) {
		h := hostByName[t.Name]
		out := ApplyHostOutcome{Host: t.Name}

		// 1. Probe current state
		res, err := pool.Exec(ctx, t, stripShebang(timeScript), sshpool.ExecOpts{
			Become:  true,
			Shell:   "/bin/bash",
			Timeout: 30 * time.Second,
		})
		if err != nil && strings.TrimSpace(res.Stdout) == "" {
			return out, fmt.Errorf("%s: 采集时间状态失败: %w (%s)", t.Name, err, strings.TrimSpace(res.Stderr))
		}
		sections, _ := ParseSections(sectionPrefix + "time===\n" + res.Stdout)
		probe := sections["time"]
		findings, ti := EvaluateTime(h, probe, cfg, inv)
		out.Report = HostReport{Name: t.Name, Addr: t.Addr, Findings: findings, TimeInfo: ti}

		family := probe["ntp_family"]
		if cfg.TimeSyncImpl != "" && cfg.TimeSyncImpl != "auto" {
			family = cfg.TimeSyncImpl
		}
		if family != "chrony" && family != "ntpd" && family != "timesyncd" {
			return out, fmt.Errorf("%s 未识别到可用的时间同步实现（当前：%s）", t.Name, family)
		}

		srvHost, _ := ResolveLocalNTPServer(h, inv)
		if family == "timesyncd" && cfg.TimeNTPMode == "local" && isNTPServer(h, srvHost) {
			return out, fmt.Errorf("%s 被选为 local 模式内网时间源，但 systemd-timesyncd 仅支持客户端模式", t.Name)
		}

		confPath := probe["ntp_conf"]
		if confPath == "" || family != probe["ntp_family"] {
			switch family {
			case "chrony":
				confPath = "/etc/chrony.conf"
			case "ntpd":
				confPath = "/etc/ntp.conf"
			default:
				confPath = "/etc/systemd/timesyncd.conf"
			}
		}

		var rendered string
		switch family {
		case "chrony":
			rendered = RenderChronyConf(h, cfg, inv, runID)
		case "ntpd":
			rendered = RenderNTPConf(h, cfg, inv, runID)
		case "timesyncd":
			rendered = RenderTimesyncdConf(h, cfg, inv, runID)
		}

		// 2. Backup before writing
		if !dryRun {
			if _, _, bErr := tx.BackupFiles(ctx, pool, t, rootDir, "time", runID, []string{confPath, "/etc/localtime"}); bErr != nil {
				return out, bErr
			}
		}

		// 3. Apply NTP config atomically
		applyRes, err := tx.ApplyFiles(ctx, pool, t, []tx.FileSpec{{
			Path:    confPath,
			Content: []byte(rendered),
			Mode:    0644,
		}}, dryRun, showDiff)
		if err != nil {
			return out, err
		}
		for _, fc := range applyRes.Files {
			if fc.Changed {
				out.Changed = true
				out.Notes = append(out.Notes, fmt.Sprintf("写入 %s", fc.Path))
				if fc.Diff != "" {
					out.Diffs = append(out.Diffs, fc.Diff)
				}
			}
		}

		// 4. Timezone + service restart + makestep + verify in 1 pooled SSH call
		svc := probe["ntp_service"]
		if svc == "" || svc == "none" {
			switch family {
			case "chrony":
				svc = "chronyd"
			case "ntpd":
				svc = "ntpd"
			default:
				svc = "systemd-timesyncd"
			}
		}

		tzChanged := probe["timezone"] != cfg.Timezone
		if tzChanged {
			out.Changed = true
			out.Notes = append(out.Notes, fmt.Sprintf("设置时区 %s -> %s", probe["timezone"], cfg.Timezone))
		}

		if dryRun {
			return out, nil
		}

		var post strings.Builder
		post.WriteString("set -e\n")
		if tzChanged {
			post.WriteString(fmt.Sprintf("if command -v timedatectl >/dev/null 2>&1; then timedatectl set-timezone %s; else ln -sf /usr/share/zoneinfo/%s /etc/localtime; fi\n",
				sshpool.ShellQuote(cfg.Timezone), cfg.Timezone))
		}
		if applyRes.Changed {
			post.WriteString(fmt.Sprintf("systemctl enable %s >/dev/null 2>&1 || true\n", sshpool.ShellQuote(svc+".service")))
			post.WriteString(fmt.Sprintf("systemctl restart %s\n", sshpool.ShellQuote(svc+".service")))
		}
		if family == "chrony" {
			post.WriteString("chronyc burst 4/4 >/dev/null 2>&1 || true\n")
			post.WriteString("chronyc makestep >/dev/null 2>&1 || true\n")
		} else if family == "timesyncd" {
			post.WriteString("timedatectl set-ntp true >/dev/null 2>&1 || true\n")
		}
		post.WriteString("timedatectl show -p NTPSynchronized -p Timezone --value 2>/dev/null | paste -sd' ' - || true\n")

		pRes, err := pool.Exec(ctx, t, post.String(), sshpool.ExecOpts{
			Become:  true,
			Timeout: 30 * time.Second,
		})
		if err != nil {
			return out, fmt.Errorf("%s: 应用时区/重启 %s 失败: %w (%s)", t.Name, svc, err, strings.TrimSpace(pRes.Stderr))
		}
		if verify := strings.TrimSpace(pRes.Stdout); verify != "" {
			out.Notes = append(out.Notes, "复核: "+verify)
		}
		return out, nil
	})

	outcomes := make([]ApplyHostOutcome, len(results))
	var firstErr error
	for i, r := range results {
		outcomes[i] = r.Value
		if r.Err != nil && firstErr == nil {
			firstErr = r.Err
		}
	}
	return outcomes, firstErr
}
