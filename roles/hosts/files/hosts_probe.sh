#!/bin/bash
# ============================================================================
# hosts 只读采集：主机名与本地解析现状。
# KubeKey 用 hostname 作为节点名，且依赖 /etc/hosts 或 DNS 让节点互相解析。
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

kv hostname "$(hostname -s 2>/dev/null)"
kv fqdn "$(hostname -f 2>/dev/null || echo unknown)"
if command -v hostnamectl >/dev/null 2>&1; then
  kv static_hostname "$(hostnamectl --static 2>/dev/null)"
  kv chassis "$(hostnamectl --property=Chassis --value 2>/dev/null)"
else
  kv static_hostname "$(cat /etc/hostname 2>/dev/null)"
  kv chassis unknown
fi

# 本机名解析到什么地址（K8s 场景应解析到管理网 IP，而不是 127.0.1.1）
kv hosts_self "$(getent hosts "$(hostname -s)" 2>/dev/null | awk '{print $1}' | paste -sd, -)"
kv hosts_localhost "$(getent hosts localhost 2>/dev/null | awk '{print $1}' | paste -sd, -)"
kv nsswitch_hosts "$(awk '/^hosts:/{ $1=""; print }' /etc/nsswitch.conf 2>/dev/null)"
kv hosts_file_lines "$(grep -vcE '^\s*(#|$)' /etc/hosts 2>/dev/null)"
kv hosts_managed_marker "$(grep -c 'K8S-PREP NODES' /etc/hosts 2>/dev/null || echo 0)"

# 是否存在 127.0.1.1 这类「只给本机看」的映射（不少发行版默认有，K8s 场景应改成真实 IP）
kv hosts_loopback_alias "$(awk -v h="$(hostname -s)" '$1 ~ /^127\./ && $0 ~ h {print $1; exit}' /etc/hosts 2>/dev/null)"

# ---- 节点名互相解析（K8SPREP_PEERS 形如 "host1=10.0.0.1 host2=10.0.0.2"）----
for spec in ${K8SPREP_PEERS:-}; do
  name="${spec%%=*}"
  want="${spec#*=}"
  got="$(getent hosts "$name" 2>/dev/null | awk 'NR==1{print $1}')"
  if [ -z "$got" ]; then
    kv "resolve_${name}" "MISS"
  elif [ "$got" = "$want" ]; then
    kv "resolve_${name}" "ok"
  else
    kv "resolve_${name}" "WRONG:${got}(want:${want})"
  fi
done

