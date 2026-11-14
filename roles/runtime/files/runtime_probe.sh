#!/bin/bash
# ============================================================================
# runtime 只读采集：containerd / docker / cri-o 的存在性、版本、关键配置。
# 注意 containerd 1.x 与 2.x 的 CRI 配置结构不同：
#   1.x: [plugins."io.containerd.grpc.v1.cri"...]   （CRI 是一个插件）
#   2.x: [plugins."io.containerd.cri.v1.runtime"] 与 [...cri.v1.images]（拆成两个）
# 这里只报告结构，不做改写；certs.d 目录在 1.5+ 与 2.x 都适用。
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

# ---- cgroup 版本（决定 kubelet 与运行时的 cgroup driver 组合）----
cg="$(stat -fc %T /sys/fs/cgroup 2>/dev/null)"
case "$cg" in
  cgroup2fs) kv cgroup_version v2 ;;
  tmpfs)     kv cgroup_version v1 ;;
  *)         kv cgroup_version unknown ;;
esac

# ---- containerd ----
CTR="$(command -v containerd 2>/dev/null || echo none)"
kv containerd_bin "$CTR"
if [ "$CTR" != none ]; then
  ver="$($CTR --version 2>/dev/null | awk '{for(i=1;i<=NF;i++) if ($i ~ /^v?[0-9]+\.[0-9]+/) {print $i; exit}}' | sed 's/^v//')"
  kv containerd_ver "${ver:-unknown}"
  kv containerd_active "$(systemctl is-active containerd 2>/dev/null || echo unknown)"
  kv containerd_enabled "$(systemctl is-enabled containerd 2>/dev/null || echo unknown)"

  conf=/etc/containerd/config.toml
  [ -f "$conf" ] || conf=$(ls /etc/containerd/*.toml 2>/dev/null | head -1)
  kv containerd_conf "${conf:-none}"

  if [ -n "${conf:-}" ] && [ -f "$conf" ]; then
    kv containerd_conf_version "$(awk -F= '/^[[:space:]]*version[[:space:]]*=/{gsub(/ /,"",$2); print $2; exit}' "$conf")"
    if grep -q 'io\.containerd\.cri\.v1' "$conf" 2>/dev/null; then
      kv cri_style "v2(拆分式)"
    elif grep -q 'io\.containerd\.grpc\.v1\.cri' "$conf" 2>/dev/null; then
      kv cri_style "v1(单插件)"
    else
      kv cri_style "未显式配置"
    fi
    kv containerd_root "$(awk -F'"' '/^[[:space:]]*root[[:space:]]*=/{print $2; exit}' "$conf")"
    kv sandbox_image "$(awk -F'"' '/sandbox_image/{print $2; exit}' "$conf")"
    kv config_path "$(awk -F'"' '/config_path/{print $2; exit}' "$conf")"
    if grep -qE 'SystemdCgroup[[:space:]]*=[[:space:]]*true' "$conf" 2>/dev/null; then
      kv systemd_cgroup true
    elif grep -qE 'SystemdCgroup[[:space:]]*=[[:space:]]*false' "$conf" 2>/dev/null; then
      kv systemd_cgroup false
    else
      kv systemd_cgroup absent
    fi
  else
    kv containerd_conf_version absent
    kv cri_style "无配置文件"
    kv containerd_root ""
    kv sandbox_image ""
    kv config_path ""
    kv systemd_cgroup absent
  fi

  kv certs_d "$([ -d "${K8SPREP_CERTS_DIR:-/etc/containerd/certs.d}" ] && echo yes || echo no)"
  kv containerd_socket "$(ls /run/containerd/containerd.sock /run/k3s/containerd/containerd.sock 2>/dev/null | head -1)"
else
  kv containerd_ver none
  kv containerd_active none
  kv containerd_enabled none
  kv containerd_conf none
  kv containerd_conf_version none
  kv cri_style none
  kv systemd_cgroup none
  kv certs_d no
fi

# ---- docker ----
DOCKER="$(command -v docker 2>/dev/null || echo none)"
kv docker_bin "$DOCKER"
if [ "$DOCKER" != none ]; then
  kv docker_ver "$(docker --version 2>/dev/null | awk '{print $3}' | tr -d ',')"
  kv docker_active "$(systemctl is-active docker 2>/dev/null || echo unknown)"
  kv docker_cgroup_driver "$(docker info --format '{{.CgroupDriver}}' 2>/dev/null || echo unknown)"
  kv docker_data_root "$(docker info --format '{{.DockerRootDir}}' 2>/dev/null || echo unknown)"
  if [ -f /etc/docker/daemon.json ]; then
    kv docker_daemon_json "$(tr -d '\n ' < /etc/docker/daemon.json 2>/dev/null | head -c 400)"
  else
    kv docker_daemon_json absent
  fi
else
  kv docker_ver none
  kv docker_active none
  kv docker_cgroup_driver none
  kv docker_data_root none
  kv docker_daemon_json none
fi

# ---- cri-o / crictl ----
kv crio_bin "$(command -v crio 2>/dev/null || echo none)"
[ "$(command -v crio 2>/dev/null)" ] && kv crio_ver "$(crio --version 2>/dev/null | head -1 | awk '{print $3}')" || kv crio_ver none
kv crictl_bin "$(command -v crictl 2>/dev/null || echo none)"

# ---- 是否已有节点在集群里（判断这是新机还是存量机）----
kv kubelet_bin "$(command -v kubelet 2>/dev/null || echo none)"
kv kubelet_active "$(systemctl is-active kubelet 2>/dev/null || echo unknown)"
kv kubeconfig "$([ -f /etc/kubernetes/kubelet.conf ] && echo yes || echo no)"
