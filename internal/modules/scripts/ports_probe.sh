#!/bin/bash
# ============================================================================
# ports 只读采集：K8s TCP/UDP 端口占用（带白名单与进程名）、NodePort 范围冲突、防火墙。
# 入参环境变量：
#   KT_PORTS_TCP : 空格分隔的 TCP 端口或 "起-止" 范围
#   KT_PORTS_UDP : 空格分隔的 UDP 端口或 "起-止" 范围
#   KT_PORTS_ALLOW : 空格分隔的白名单端口（占用不报冲突）
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

# ---- 1. 采集 TCP / UDP 监听端口及进程名 ----
if command -v ss >/dev/null 2>&1; then
  listen_tcp="$(ss -Hltn 2>/dev/null | awk '{print $4}' | sed 's/.*://' | sort -n -u | paste -sd' ' -)"
  listen_udp="$(ss -Hlun 2>/dev/null | awk '{print $4}' | sed 's/.*://' | sort -n -u | paste -sd' ' -)"
  tcp_detail="$(ss -Hltnp 2>/dev/null | awk '{print $4" "$6}' | sed 's/.*:\([0-9]*\) .*users:((\"\([^"]*\)\".*/\1\/\2/' | sort -u -t/ -k1,1n)"
  udp_detail="$(ss -Hlup 2>/dev/null | awk '{print $4" "$6}' | sed 's/.*:\([0-9]*\) .*users:((\"\([^"]*\)\".*/\1\/\2/' | sort -u -t/ -k1,1n)"
else
  listen_tcp="$(netstat -lnt 2>/dev/null | awk 'NR>2{print $4}' | sed 's/.*://' | sort -n -u | paste -sd' ' -)"
  listen_udp="$(netstat -lnu 2>/dev/null | awk 'NR>2{print $4}' | sed 's/.*://' | sort -n -u | paste -sd' ' -)"
  tcp_detail=""
  udp_detail=""
fi

kv listen_tcp "$listen_tcp"
kv listen_udp "$listen_udp"

# ---- 2. 白名单判断辅助 ----
is_allowed() {
  local p="$1"
  for a in ${KT_PORTS_ALLOW:-}; do
    [ "$p" = "$a" ] && return 0
  done
  return 1
}

proc_of() {
  local p="$1" table="$2"
  printf '%s\n' "$table" | awk -F/ -v port="$p" '$1==port && $2!=""{print $2; exit}'
}

check_proto() {
  local proto="$1" specs="$2" listening="$3" detail_table="$4"
  local out=""
  for spec in $specs; do
    case "$spec" in
      *-*) start="${spec%-*}"; end="${spec#*-}" ;;
      *)   start="$spec"; end="$spec" ;;
    esac
    for lp in $listening; do
      [ -z "$lp" ] && continue
      if [ "$lp" -ge "$start" ] 2>/dev/null && [ "$lp" -le "$end" ] 2>/dev/null; then
        is_allowed "$lp" && continue
        pname="$(proc_of "$lp" "$detail_table")"
        if [ -n "$pname" ]; then
          out="$out ${lp}/${proto}(${pname})"
        else
          out="$out ${lp}/${proto}"
        fi
      fi
    done
  done
  printf '%s' "$out"
}

c_tcp="$(check_proto tcp "${KT_PORTS_TCP:-}" "$listen_tcp" "$tcp_detail")"
c_udp="$(check_proto udp "${KT_PORTS_UDP:-}" "$listen_udp" "$udp_detail")"
conflict_all="$(printf '%s %s\n' "$c_tcp" "$c_udp" | tr ' ' '\n' | grep -v '^$' | sort -u | paste -sd' ' -)"
kv conflict_ports "$conflict_all"

# ---- 3. 本地随机端口范围 ----
kv ip_local_port_range "$(sysctl -n net.ipv4.ip_local_port_range 2>/dev/null | tr -s ' ' '-')"

# ---- 4. 防火墙状态 ----
fw=inactive
if systemctl is-active firewalld >/dev/null 2>&1; then
  fw=firewalld
elif systemctl is-active ufw >/dev/null 2>&1; then
  fw=ufw
fi
kv firewall "$fw"

if [ "$fw" = firewalld ]; then
  kv fw_ports "$(firewall-cmd --list-ports 2>/dev/null | tr ' ' ',' | sed 's/,$//')"
  kv fw_services "$(firewall-cmd --list-services 2>/dev/null | tr ' ' ',' | sed 's/,$//')"
elif [ "$fw" = ufw ]; then
  kv fw_ports "$(ufw status 2>/dev/null | awk '/ALLOW/{print $1}' | paste -sd, -)"
  kv fw_services ""
else
  kv fw_ports ""
  kv fw_services ""
fi

kv selinux "$(getenforce 2>/dev/null || echo absent)"
