#!/bin/bash
# ============================================================================
# time 只读采集：时区、NTP 实现、同步状态、偏移量。
# K8s 对时钟敏感：etcd 选举、证书校验、日志排查都依赖一致的时间。
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

kv timezone "$(timedatectl show -p Timezone --value 2>/dev/null || readlink -f /etc/localtime 2>/dev/null | sed 's#.*/zoneinfo/##')"
kv localtime_link "$(readlink -f /etc/localtime 2>/dev/null)"
kv local_clock "$(date '+%Y-%m-%d %H:%M:%S %z')"
kv utc_clock "$(date -u '+%Y-%m-%d %H:%M:%S')"
kv rtc_mode "$(timedatectl show -p LocalRTC --value 2>/dev/null || echo unknown)"

# ---- NTP 实现 ----
impl=none
for u in chronyd ntpd systemd-timesyncd; do
  if systemctl list-unit-files "${u}.service" >/dev/null 2>&1 && systemctl cat "${u}.service" >/dev/null 2>&1; then
    impl="$u"
    break
  fi
done
kv ntp_impl "$impl"
kv ntp_active "$(systemctl is-active "$impl" 2>/dev/null || echo unknown)"
kv ntp_enabled "$(systemctl is-enabled "$impl" 2>/dev/null || echo unknown)"
kv ntp_synced "$(timedatectl show -p NTPSynchronized --value 2>/dev/null || echo unknown)"

# ---- 配置文件位置（发行版差异）----
cfg=""
for c in /etc/chrony.conf /etc/chrony/chrony.conf /etc/ntp.conf; do
  [ -f "$c" ] && { cfg="$c"; break; }
done
kv ntp_conf "$cfg"

# ---- 偏移量：优先 chronyc，其次 timedatectl ----
off=""
if command -v chronyc >/dev/null 2>&1; then
  off=$(chronyc tracking 2>/dev/null | awk -F: '/System time/{gsub(/^ +| +$/,"",$2); split($2,a," "); print a[1]; exit}')
  kv chrony_stratum "$(chronyc tracking 2>/dev/null | awk -F: '/Stratum/{gsub(/ /,"",$2); print $2; exit}')"
  kv chrony_ref "$(chronyc tracking 2>/dev/null | awk -F: '/Reference ID/{gsub(/^ +| +$/,"",$2); print $2; exit}')"
fi
if [ -z "${off:-}" ] && command -v timedatectl >/dev/null 2>&1; then
  off=$(timedatectl timesync-status 2>/dev/null | awk -F: '/Offset/{gsub(/^ +| +$/,"",$2); split($2,a," "); print a[1]; exit}')
fi
# chronyc 的 System time 形如 "0.000012345 seconds fast of NTP time"，单位是秒
kv ntp_offset_sec "${off:-unknown}"

# ---- 配置里声明的上游 ----
if [ -n "$cfg" ] && [ -f "$cfg" ]; then
  kv ntp_conf_servers "$(awk '$1=="server"||$1=="pool"||$1=="ntpdate"{print $2}' "$cfg" 2>/dev/null | paste -sd, -)"
fi

# ---- 实际在用的上游 ----
if command -v chronyc >/dev/null 2>&1; then
  kv ntp_sources "$(chronyc -n sources 2>/dev/null | awk 'NR>2 && $2!=""{print $2}' | paste -sd, -)"
fi
