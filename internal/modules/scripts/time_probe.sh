#!/bin/bash
# ============================================================================
# time 只读采集：时区、NTP 实现（chrony / ntpd / systemd-timesyncd）、同步状态、偏移量。
# 输出统一归一化字段：
#   ntp_family     = chrony | ntpd | timesyncd | none
#   ntp_service    = 实际 systemd 单元名（chronyd / chrony / ntpd / ntp / ntpsec / systemd-timesyncd）
#   ntp_conf       = 对应配置文件路径
#   ntp_offset_sec = 统一换算为「秒」（纯数字，失败为 unknown）
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

kv timezone "$(timedatectl show -p Timezone --value 2>/dev/null || readlink -f /etc/localtime 2>/dev/null | sed 's#.*/zoneinfo/##')"
kv localtime_link "$(readlink -f /etc/localtime 2>/dev/null)"
kv local_clock "$(date '+%Y-%m-%d %H:%M:%S %z')"
kv utc_clock "$(date -u '+%Y-%m-%d %H:%M:%S')"
kv rtc_mode "$(timedatectl show -p LocalRTC --value 2>/dev/null || echo unknown)"

# ---- 1. 识别 NTP 实现（优先取正在运行的 active 服务，其次取已安装的）----
# 跨发行版映射：
#   chrony    -> chronyd (RHEL/CentOS/openEuler/Kylin) | chrony (Debian/Ubuntu)
#   ntpd      -> ntpd (RHEL/CentOS) | ntp / ntpsec (Debian/Ubuntu)
#   timesyncd -> systemd-timesyncd
CANDIDATES=(chronyd chrony ntpd ntp ntpsec systemd-timesyncd)

svc_to_family() {
  case "$1" in
    chronyd|chrony)    echo "chrony" ;;
    ntpd|ntp|ntpsec)   echo "ntpd" ;;
    systemd-timesyncd) echo "timesyncd" ;;
    *)                 echo "none" ;;
  esac
}

service="none"
for u in "${CANDIDATES[@]}"; do
  if systemctl is-active --quiet "${u}.service" 2>/dev/null; then
    service="$u"
    break
  fi
done

if [ "$service" = "none" ]; then
  for u in "${CANDIDATES[@]}"; do
    if systemctl list-unit-files "${u}.service" 2>/dev/null | grep -q "^${u}\.service"; then
      service="$u"
      break
    fi
  done
fi

family="$(svc_to_family "$service")"
kv ntp_family "$family"
kv ntp_service "$service"
kv ntp_impl "$service"
if [ "$service" != "none" ]; then
  kv ntp_active "$(systemctl is-active "${service}.service" 2>/dev/null || echo unknown)"
  kv ntp_enabled "$(systemctl is-enabled "${service}.service" 2>/dev/null || echo unknown)"
else
  kv ntp_active "inactive"
  kv ntp_enabled "disabled"
fi
kv ntp_synced "$(timedatectl show -p NTPSynchronized --value 2>/dev/null || echo unknown)"

# ---- 2. 配置文件路径（按实际 family 匹配，避免错读其它服务的配置）----
cfg=""
case "$family" in
  chrony)
    for c in /etc/chrony.conf /etc/chrony/chrony.conf; do
      [ -f "$c" ] && { cfg="$c"; break; }
    done
    [ -z "$cfg" ] && cfg="/etc/chrony.conf"
    ;;
  ntpd)
    for c in /etc/ntpsec/ntp.conf /etc/ntp.conf; do
      [ -f "$c" ] && { cfg="$c"; break; }
    done
    [ -z "$cfg" ] && cfg="/etc/ntp.conf"
    ;;
  timesyncd)
    cfg="/etc/systemd/timesyncd.conf"
    ;;
esac
kv ntp_conf "$cfg"

# ---- 3. 偏移量（统一换算为秒）与实际在用上游 ----
off=""
sources=""

# 把带单位的时间字符串（如 -1.234ms / +500us / 0.12s）换算成纯秒数
to_sec() {
  awk -v v="$1" 'BEGIN {
    if (v ~ /^-?[0-9.]+us$/) { sub(/us$/,"",v); printf "%.6f", v / 1000000 }
    else if (v ~ /^-?[0-9.]+ms$/) { sub(/ms$/,"",v); printf "%.6f", v / 1000 }
    else if (v ~ /^-?[0-9.]+s$/)  { sub(/s$/,"",v);  printf "%.6f", v + 0 }
    else if (v ~ /^-?[0-9.]+min$/){ sub(/min$/,"",v);printf "%.6f", v * 60 }
    else if (v ~ /^-?[0-9.]+([eE][-+]?[0-9]+)?$/) { printf "%.6f", v + 0 }
  }'
}

if [ "$family" = "chrony" ] && command -v chronyc >/dev/null 2>&1; then
  trk_csv="$(chronyc -n -c tracking 2>/dev/null || true)"
  if [ -n "$trk_csv" ]; then
    raw_off="$(printf '%s\n' "$trk_csv" | awk -F, 'NR==1{print $5}')"
    off="$(to_sec "$raw_off")"
    kv chrony_stratum "$(printf '%s\n' "$trk_csv" | awk -F, 'NR==1{print $3}')"
    c_ref="$(printf '%s\n' "$trk_csv" | awk -F, 'NR==1{if($2!="") print $2; else print $1}')"
    kv chrony_ref "$c_ref"
    kv chrony_leap "$(printf '%s\n' "$trk_csv" | awk -F, 'NR==1{print $14}')"
  else
    raw_off="$(chronyc tracking 2>/dev/null | awk -F: '/System time/{gsub(/^ +| +$/,"",$2); split($2,a," "); print a[1]; exit}')"
    off="$(to_sec "$raw_off")"
    kv chrony_stratum "$(chronyc tracking 2>/dev/null | awk -F: '/Stratum/{gsub(/ /,"",$2); print $2; exit}')"
    kv chrony_ref "$(chronyc tracking 2>/dev/null | awk -F: '/Reference ID/{gsub(/^ +| +$/,"",$2); print $2; exit}')"
  fi
  sources="$(chronyc -n sources 2>/dev/null | awk 'NR>2 && $2!=""{print $2}' | paste -sd, -)"
elif [ "$family" = "ntpd" ] && command -v ntpq >/dev/null 2>&1; then
  # ntpq -pn 第 9 列 offset 单位是毫秒；优先取当前同步源（* 开头）
  raw_ms="$(ntpq -pn 2>/dev/null | awk '/^\*/{print $9; exit}')"
  if [ -n "$raw_ms" ]; then
    off="$(awk -v v="$raw_ms" 'BEGIN { printf "%.6f", v / 1000 }')"
  fi
  sources="$(ntpq -pn 2>/dev/null | awk 'NR>2 && $1 ~ /^[*+ -]?[0-9a-zA-Z]/{gsub(/^[*+o#-]/,"",$1); print $1}' | paste -sd, -)"
elif [ "$family" = "timesyncd" ] && command -v timedatectl >/dev/null 2>&1; then
  raw_off="$(timedatectl timesync-status 2>/dev/null | awk -F: '/Offset/{gsub(/^ +| +$/,"",$2); split($2,a," "); print a[1]; exit}')"
  off="$(to_sec "$raw_off")"
  sources="$(timedatectl timesync-status 2>/dev/null | awk -F: '/Server/{gsub(/^ +| +$/,"",$2); print $2; exit}')"
fi

kv ntp_offset_sec "${off:-unknown}"
kv ntp_sources "${sources:-}"

# ---- 4. 配置文件中声明的上游 ----
conf_servers=""
if [ -n "$cfg" ] && [ -f "$cfg" ]; then
  if [ "$family" = "timesyncd" ]; then
    conf_servers="$(awk -F= '/^[[:space:]]*(NTP|FallbackNTP)[[:space:]]*=/{gsub(/^[[:space:]]+|[[:space:]]+$/,"",$2); if($2!="") print $2}' "$cfg" 2>/dev/null | tr ' ' '\n' | grep -v '^$' | paste -sd, -)"
  else
    conf_servers="$(awk '$1=="server"||$1=="pool"{print $2}' "$cfg" 2>/dev/null | paste -sd, -)"
  fi
fi
kv ntp_conf_servers "$conf_servers"
