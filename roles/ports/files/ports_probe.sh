#!/bin/bash
# ============================================================================
# ports 只读采集：K8s 依赖端口的占用情况与防火墙放行情况。
# 入参：K8SPREP_PORTS（本机按角色应关注的端口，空格分隔，支持 "起-止" 范围）
# 说明：kubekey 自己会在安装时检查端口，但那时发现问题已经晚了；
#       这里提前查，避免装到一半卡在 apiserver 起不来。
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

# ---- 监听端口（TCP）----
if command -v ss >/dev/null 2>&1; then
  listen_tcp="$(ss -Hltn 2>/dev/null | awk '{print $4}' | sed 's/.*://' | sort -n -u | paste -sd' ' -)"
  listen_udp="$(ss -Hlun 2>/dev/null | awk '{print $4}' | sed 's/.*://' | sort -n -u | paste -sd' ' -)"
  detail="$(ss -Hltnp 2>/dev/null | awk '{print $4" "$6}' | sed 's/.*:\([0-9]*\) .*users:((\"\([^"]*\)\".*/\1\/\2/' | sort -u -t/ -k1,1n | paste -sd';' -)"
else
  listen_tcp="$(netstat -lnt 2>/dev/null | awk 'NR>2{print $4}' | sed 's/.*://' | sort -n -u | paste -sd' ' -)"
  listen_udp=""
  detail=""
fi
kv listen_tcp "$listen_tcp"
kv listen_udp "$listen_udp"
kv listen_detail "$(echo "$detail" | head -c 1200)"

# ---- 与预期端口比对（范围项按区间展开判断）----
conflict=""
for spec in ${K8SPREP_PORTS:-}; do
  case "$spec" in
    *-*) start="${spec%-*}"; end="${spec#*-}" ;;
    *)   start="$spec"; end="$spec" ;;
  esac
  for lp in $listen_tcp; do
    [ -z "$lp" ] && continue
    if [ "$lp" -ge "$start" ] 2>/dev/null && [ "$lp" -le "$end" ] 2>/dev/null; then
      conflict="$conflict $lp"
      break
    fi
  done
done
kv conflict_ports "$(echo $conflict | tr ' ' '\n' | sort -n -u | paste -sd' ' -)"

# ---- 本地端口范围（与 NodePort 冲突会导致节点上 NodePort 偶发不可用）----
kv ip_local_port_range "$(sysctl -n net.ipv4.ip_local_port_range 2>/dev/null | tr -s ' ' '-')"

# ---- 防火墙 ----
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
  kv fw_default_zone "$(firewall-cmd --get-default-zone 2>/dev/null)"
elif [ "$fw" = ufw ]; then
  kv fw_ports "$(ufw status 2>/dev/null | awk '/ALLOW/{print $1}' | paste -sd, -)"
  kv fw_services ""
  kv fw_default_zone ""
else
  kv fw_ports ""
  kv fw_services ""
  kv fw_default_zone ""
fi

# ---- 端口是否可达性相关：是否有 SELinux 拦截（仅提示）----
kv selinux "$(getenforce 2>/dev/null || echo absent)"
