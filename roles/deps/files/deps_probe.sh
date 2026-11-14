#!/bin/bash
# ============================================================================
# deps 只读采集：K8s / KubeKey 依赖是否齐全。
# 按约定「只检查不安装」：只输出 ok / missing，装不装由安装方决定。
# 入参：K8SPREP_REQ_RPM / K8SPREP_REQ_DEB / K8SPREP_OPT_RPM / K8SPREP_OPT_DEB / K8SPREP_CMDS
# 脚本按本机包管理器自行挑选对应清单，避免 Ansible 侧的循环依赖。
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

if command -v rpm >/dev/null 2>&1; then
  PM=rpm
elif command -v dpkg >/dev/null 2>&1; then
  PM=dpkg
else
  PM=none
fi
kv pkg_mgr "$PM"

if [ "$PM" = rpm ]; then
  REQ="${K8SPREP_REQ_RPM:-}"
  OPT="${K8SPREP_OPT_RPM:-}"
else
  REQ="${K8SPREP_REQ_DEB:-}"
  OPT="${K8SPREP_OPT_DEB:-}"
fi

pkg_present() {
  case "$PM" in
    rpm)  rpm -q "$1" >/dev/null 2>&1 ;;
    dpkg) dpkg -s "$1" >/dev/null 2>&1 ;;
    *)    return 1 ;;
  esac
}

for p in $REQ; do
  if pkg_present "$p"; then kv "req_${p}" ok; else kv "req_${p}" missing; fi
done

for p in $OPT; do
  if pkg_present "$p"; then kv "opt_${p}" ok; else kv "opt_${p}" missing; fi
done

for c in ${K8SPREP_CMDS:-}; do
  if command -v "$c" >/dev/null 2>&1; then kv "cmd_${c}" ok; else kv "cmd_${c}" missing; fi
done

# 软件源可用性：离线环境常见「包已齐但源不可用」，会影响后续装 containerd/kubelet
if [ "$PM" = rpm ] && command -v yum >/dev/null 2>&1; then
  kv repo_count "$(yum repolist -q 2>/dev/null | tail -1 | awk '{print $2}')"
else
  kv repo_count unknown
fi
kv os_release "$(. /etc/os-release 2>/dev/null && echo "${VERSION_ID:-unknown}")"
