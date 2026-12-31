#!/bin/bash
# ============================================================================
# lb 只读采集：容器运行时、LB 镜像、网卡与前缀、sysctl、VIP 持有与冲突、服务状态与统计。
# 入参环境变量：
#   KT_LB_SELF_IP         : 本节点管理 IP（ansible_host）
#   KT_LB_DATA_DIR        : LB 配置根目录（默认 /etc/kt-lb）
#   KT_LB_NS              : containerd 命名空间（默认 kt-lb）
#   KT_LB_HAPROXY_IMAGE   : 规范化后的 HAProxy 镜像引用
#   KT_LB_KEEPALIVED_IMAGE: 规范化后的 Keepalived 镜像引用
#   KT_LB_VIPS            : 空格分隔的 name:ip:iface 列表
#   KT_LB_PORTS           : 空格分隔的监听端口列表
#   KT_LB_STATS_BIND      : HAProxy healthz/stats 绑定地址
#   KT_LB_STATS_PORT      : HAProxy healthz/stats 监听端口
#   KT_LB_FETCH_STATS     : 1=附加采集 HAProxy /stats;csv
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

data_dir="${KT_LB_DATA_DIR:-/etc/kt-lb}"
lb_ns="${KT_LB_NS:-kt-lb}"
self_ip="${KT_LB_SELF_IP:-}"
ha_img="${KT_LB_HAPROXY_IMAGE:-}"
ka_img="${KT_LB_KEEPALIVED_IMAGE:-}"
stats_bind="${KT_LB_STATS_BIND:-127.0.0.1}"
stats_port="${KT_LB_STATS_PORT:-8404}"

# ---- 1. 容器运行时与 CLI ----
CONTAINERD_BIN="$(command -v containerd 2>/dev/null || echo none)"
CTR_BIN="$(command -v ctr 2>/dev/null || echo none)"
DOCKER_BIN="$(command -v docker 2>/dev/null || echo none)"
kv containerd_bin "$CONTAINERD_BIN"
kv ctr_bin "$CTR_BIN"
kv containerd_active "$(systemctl is-active containerd 2>/dev/null || echo inactive)"
kv docker_bin "$DOCKER_BIN"
kv docker_active "$(systemctl is-active docker 2>/dev/null || echo inactive)"

# 匹配完整镜像名或去 docker.io/library/ 前缀的短名
match_ctr_image() {
  local img="$1" list="$2" short1="" short2=""
  [ -z "$img" ] && { echo no; return; }
  short1="${img#docker.io/library/}"
  short2="${img#docker.io/}"
  if printf '%s\n' "$list" | grep -qxF "$img" || \
     printf '%s\n' "$list" | grep -qxF "$short1" || \
     printf '%s\n' "$list" | grep -qxF "$short2"; then
    echo yes
  else
    echo no
  fi
}

if [ "$CTR_BIN" != "none" ]; then
  ctr_imgs="$($CTR_BIN -n "$lb_ns" images ls -q 2>/dev/null || true)"
  kv ctr_haproxy_image "$(match_ctr_image "$ha_img" "$ctr_imgs")"
  kv ctr_keepalived_image "$(match_ctr_image "$ka_img" "$ctr_imgs")"
else
  kv ctr_haproxy_image no
  kv ctr_keepalived_image no
fi

check_docker_image() {
  local img="$1" short1="" short2=""
  [ -z "$img" ] && { echo no; return; }
  short1="${img#docker.io/library/}"
  short2="${img#docker.io/}"
  if $DOCKER_BIN image inspect "$img" >/dev/null 2>&1 || \
     $DOCKER_BIN image inspect "$short1" >/dev/null 2>&1 || \
     $DOCKER_BIN image inspect "$short2" >/dev/null 2>&1; then
    echo yes
  else
    echo no
  fi
}

if [ "$DOCKER_BIN" != "none" ] && [ "$(systemctl is-active docker 2>/dev/null)" = "active" ]; then
  kv docker_haproxy_image "$(check_docker_image "$ha_img")"
  kv docker_keepalived_image "$(check_docker_image "$ka_img")"
else
  kv docker_haproxy_image no
  kv docker_keepalived_image no
fi

# ---- 2. 自动识别本机网卡与子网前缀 ----
det_iface=""
det_prefix=""
if [ -n "$self_ip" ] && command -v ip >/dev/null 2>&1; then
  line="$(ip -o -4 addr show 2>/dev/null | awk -v ip="$self_ip" '$4 ~ "^"ip"/" {print $2" "$4; exit}')"
  if [ -n "$line" ]; then
    det_iface="$(printf '%s' "$line" | awk '{print $1}')"
    cidr="$(printf '%s' "$line" | awk '{print $2}')"
    det_prefix="${cidr#*/}"
  fi
fi
if [ -z "$det_iface" ] && command -v ip >/dev/null 2>&1; then
  det_iface="$(ip -4 route show default 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="dev"){print $(i+1); exit}}')"
  if [ -n "$det_iface" ]; then
    cidr="$(ip -o -4 addr show dev "$det_iface" 2>/dev/null | awk '{print $4; exit}')"
    [ -n "$cidr" ] && det_prefix="${cidr#*/}"
  fi
fi
kv detected_iface "$det_iface"
kv detected_prefix "${det_prefix:-24}"

# ---- 3. 内核参数 ----
kv ip_nonlocal_bind "$(sysctl -n net.ipv4.ip_nonlocal_bind 2>/dev/null || echo 0)"
kv ip_forward "$(sysctl -n net.ipv4.ip_forward 2>/dev/null || echo 0)"

# ---- 4. systemd 服务状态 ----
kv haproxy_unit_active "$(systemctl is-active kt-lb-haproxy.service 2>/dev/null || echo inactive)"
kv haproxy_unit_enabled "$(systemctl is-enabled kt-lb-haproxy.service 2>/dev/null || echo disabled)"
kv keepalived_unit_active "$(systemctl is-active kt-lb-keepalived.service 2>/dev/null || echo inactive)"
kv keepalived_unit_enabled "$(systemctl is-enabled kt-lb-keepalived.service 2>/dev/null || echo disabled)"

# ---- 5. HAProxy 本地 healthz 探测 ----
http_get_local() {
  local path="$1"
  if command -v curl >/dev/null 2>&1; then
    curl -fsS --noproxy '*' --max-time 2 "http://${stats_bind}:${stats_port}${path}" 2>/dev/null
    return $?
  elif command -v wget >/dev/null 2>&1; then
    http_proxy= https_proxy= HTTP_PROXY= HTTPS_PROXY= all_proxy= ALL_PROXY= wget -qO- -T 2 "http://${stats_bind}:${stats_port}${path}" 2>/dev/null
    return $?
  elif command -v nc >/dev/null 2>&1; then
    printf 'GET %s HTTP/1.0\r\nHost: %s\r\n\r\n' "$path" "$stats_bind" | nc -w 2 "$stats_bind" "$stats_port" 2>/dev/null
    return $?
  elif [ -n "${BASH_VERSION:-}" ]; then
    exec 3<>"/dev/tcp/${stats_bind}/${stats_port}" 2>/dev/null || return 1
    printf 'GET %s HTTP/1.0\r\nHost: %s\r\n\r\n' "$path" "$stats_bind" >&3
    cat <&3
    local rc=$?
    exec 3>&- 3<&-
    return $rc
  fi
  return 1
}

hz_out="$(http_get_local /healthz 2>/dev/null || true)"
if printf '%s' "$hz_out" | grep -qiE '200 OK|OK'; then
  kv haproxy_healthz ok
else
  kv haproxy_healthz fail
fi

# ---- 6. 维护排空标记（drain.*）----
drains=""
if [ -d "${data_dir}/keepalived" ]; then
  for f in "${data_dir}/keepalived"/drain.*; do
    [ -e "$f" ] || continue
    dname="${f##*/drain.}"
    drains="${drains:+${drains},}${dname}"
  done
fi
kv drain_flags "$drains"

# ---- 7. VIP 持有与 ARP 冲突探测 ----
local_addrs=""
if command -v ip >/dev/null 2>&1; then
  local_addrs="$(ip -o -4 addr show 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | sort -u)"
fi
held_vips=""
arping_conflicts=""
for item in ${KT_LB_VIPS:-}; do
  vname="${item%%:*}"
  rest="${item#*:}"
  vip="${rest%%:*}"
  viface="${rest#*:}"
  [ "$viface" = "$rest" ] && viface=""
  [ -z "$viface" ] && viface="$det_iface"
  if printf '%s\n' "$local_addrs" | grep -qxF "$vip"; then
    held_vips="${held_vips:+${held_vips},}${vname}"
  else
    if command -v arping >/dev/null 2>&1 && [ -n "$viface" ]; then
      if ! arping -c 1 -w 1 -D -I "$viface" "$vip" >/dev/null 2>&1; then
        arping_conflicts="${arping_conflicts:+${arping_conflicts},}${vname}(${vip})"
      fi
    fi
  fi
done
kv held_vips "$held_vips"
kv arping_conflicts "$arping_conflicts"

# ---- 8. 监听端口冲突（忽略 haproxy 自身）----
port_conflicts=""
if [ -n "${KT_LB_PORTS:-}" ]; then
  if command -v ss >/dev/null 2>&1; then
    ss_out="$(ss -Hltnp 2>/dev/null || true)"
    for p in $KT_LB_PORTS; do
      line="$(printf '%s\n' "$ss_out" | awk -v port="$p" '$4 ~ ":"port"$" {print}')"
      [ -z "$line" ] && continue
      if printf '%s\n' "$line" | grep -q 'haproxy'; then
        continue
      fi
      pname="$(printf '%s\n' "$line" | sed -n 's/.*users:(("\([^"]*\)".*/\1/p' | head -1)"
      if [ -n "$pname" ]; then
        port_conflicts="${port_conflicts:+${port_conflicts},}${p}(${pname})"
      else
        port_conflicts="${port_conflicts:+${port_conflicts},}${p}"
      fi
    done
  fi
fi
kv port_conflicts "$port_conflicts"

# ---- 9. 可选：采集 HAProxy CSV 统计（kt lb status 使用）----
if [ "${KT_LB_FETCH_STATS:-0}" = "1" ]; then
  echo "===KT_LB_STATS_BEGIN==="
  http_get_local '/stats;csv' 2>/dev/null || true
  echo ""
  echo "===KT_LB_STATS_END==="
fi
