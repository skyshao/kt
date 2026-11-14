#!/bin/bash
# ============================================================================
# dns 只读采集：/etc/resolv.conf 现状与解析能力。
# KubeKey 会读取节点的 /etc/resolv.conf 作为 kubelet 的 resolv-conf，
# 所以这里出问题会在安装后表现为「Pod 内域名解析失败」，且很难定位。
# 入参：K8SPREP_NAMES（要验证解析的域名，空格分隔）
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

RESOLV=/etc/resolv.conf
kv resolv_exists "$([ -f "$RESOLV" ] && echo yes || echo no)"
if [ ! -f "$RESOLV" ]; then
  exit 0
fi

if [ -L "$RESOLV" ]; then
  kv resolv_symlink yes
  kv resolv_target "$(readlink -f "$RESOLV" 2>/dev/null)"
else
  kv resolv_symlink no
  kv resolv_target ""
fi

kv nameservers "$(awk '/^nameserver/{print $2}' "$RESOLV" 2>/dev/null | paste -sd, -)"
kv ns_count "$(awk '/^nameserver/{c++} END{print c+0}' "$RESOLV" 2>/dev/null)"
kv search "$(awk '/^search/{$1=""; sub(/^ /,""); print}' "$RESOLV" 2>/dev/null)"
kv options "$(awk '/^options/{$1=""; sub(/^ /,""); print}' "$RESOLV" 2>/dev/null)"
kv resolv_mtime "$(stat -c %Y "$RESOLV" 2>/dev/null)"

# ---- 是否用了 systemd-resolved 的 stub（127.0.0.53）----
if grep -qE '^nameserver[[:space:]]+127\.0\.0\.53' "$RESOLV" 2>/dev/null; then
  kv stub_resolver yes
else
  kv stub_resolver no
fi
kv resolved_active "$(systemctl is-active systemd-resolved 2>/dev/null || echo unknown)"
kv nm_active "$(systemctl is-active NetworkManager 2>/dev/null || echo unknown)"
kv nsswitch_hosts "$(awk '/^hosts:/{ $1=""; sub(/^ /,""); print }' /etc/nsswitch.conf 2>/dev/null)"

# ---- nameserver 的 53 端口可达性（TCP 探活，快且不依赖 dig）----
first_ns="$(awk '/^nameserver/{print $2; exit}' "$RESOLV" 2>/dev/null)"
if [ -n "${first_ns:-}" ]; then
  if command -v timeout >/dev/null 2>&1; then
    if timeout 2 bash -c "</dev/tcp/${first_ns}/53" 2>/dev/null; then
      kv ns_tcp_reachable yes
    else
      kv ns_tcp_reachable no
    fi
  else
    kv ns_tcp_reachable unknown
  fi
  # UDP 53 无法用 /dev/tcp 探测，用 dig/nslookup 存在时做一次真实查询
  if command -v dig >/dev/null 2>&1; then
    if timeout 3 dig +short +time=2 +tries=1 @"$first_ns" . NS >/dev/null 2>&1; then
      kv ns_udp_ok yes
    else
      kv ns_udp_ok no
    fi
  elif command -v nslookup >/dev/null 2>&1; then
    if timeout 3 nslookup . "$first_ns" >/dev/null 2>&1; then
      kv ns_udp_ok yes
    else
      kv ns_udp_ok no
    fi
  else
    kv ns_udp_ok unknown
  fi
else
  kv ns_tcp_reachable no
  kv ns_udp_ok unknown
fi

# ---- 指定域名解析（汇总成两行，便于 Ansible 直接判定）----
ok_list=""
fail_list=""
for n in ${K8SPREP_NAMES:-}; do
  ip="$(getent hosts "$n" 2>/dev/null | awk 'NR==1{print $1}')"
  if [ -n "$ip" ]; then
    ok_list="$ok_list $n[$ip]"
  else
    fail_list="$fail_list $n"
  fi
done
kv resolve_ok "$(echo $ok_list | tr -s ' ')"
kv resolve_fail "$(echo $fail_list | tr -s ' ')"

# ---- 本机名与节点名解析（与 hosts 模块呼应，报告里并列展示）----
kv resolve_self "$(getent hosts "$(hostname -s)" 2>/dev/null | awk 'NR==1{print $1}')"
