#!/bin/bash
# ============================================================================
# runtime 只读采集：containerd（区分 1.x / 2.x）与 docker（运行态 + daemon.json）。
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

# ---- cgroup 版本 ----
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
  major="${ver%%.*}"
  [[ "$major" =~ ^[0-9]+$ ]] || major="unknown"
  kv containerd_ver "${ver:-unknown}"
  kv containerd_major "$major"
  kv containerd_active "$(systemctl is-active containerd 2>/dev/null || echo unknown)"
  kv containerd_enabled "$(systemctl is-enabled containerd 2>/dev/null || echo unknown)"

  conf="${KT_CONTAINERD_CONF:-/etc/containerd/config.toml}"
  [ -f "$conf" ] || conf="$(ls /etc/containerd/*.toml 2>/dev/null | head -1)"
  kv containerd_conf "${conf:-none}"

  if [ -n "${conf:-}" ] && [ -f "$conf" ]; then
    kv containerd_conf_version "$(awk -F= '/^[[:space:]]*version[[:space:]]*=/{gsub(/[^0-9]/,"",$2); print $2; exit}' "$conf")"
    if grep -q 'io\.containerd\.cri\.v1' "$conf" 2>/dev/null; then
      kv cri_style "v2"
    elif grep -q 'io\.containerd\.grpc\.v1\.cri' "$conf" 2>/dev/null; then
      kv cri_style "v1"
    else
      kv cri_style "unset"
    fi
    kv containerd_root "$(awk -F'["\x27]' '/^[[:space:]]*root[[:space:]]*=/{print $2; exit}' "$conf")"
    # 1.x 使用 sandbox_image，2.x 使用 pinned_images 下的 sandbox
    sb="$(awk -F'["\x27]' '/^[[:space:]]*sandbox_image[[:space:]]*=/{print $2; exit}' "$conf")"
    [ -z "$sb" ] && sb="$(awk -F'["\x27]' '/^[[:space:]]*sandbox[[:space:]]*=/{print $2; exit}' "$conf")"
    kv sandbox_image "$sb"
    kv config_path "$(awk -F'["\x27]' '/^[[:space:]]*config_path[[:space:]]*=/{print $2; exit}' "$conf")"
    if grep -qE '^[[:space:]]*SystemdCgroup[[:space:]]*=[[:space:]]*true' "$conf" 2>/dev/null; then
      kv systemd_cgroup true
    elif grep -qE '^[[:space:]]*SystemdCgroup[[:space:]]*=[[:space:]]*false' "$conf" 2>/dev/null; then
      kv systemd_cgroup false
    else
      kv systemd_cgroup absent
    fi
  else
    kv containerd_conf_version absent
    kv cri_style absent
    kv containerd_root ""
    kv sandbox_image ""
    kv config_path ""
    kv systemd_cgroup absent
  fi

  kv certs_d "$([ -d "${KT_CERTS_DIR:-/etc/containerd/certs.d}" ] && echo yes || echo no)"
else
  kv containerd_ver none
  kv containerd_major none
  kv containerd_active none
  kv containerd_enabled none
  kv containerd_conf none
  kv containerd_conf_version none
  kv cri_style none
  kv systemd_cgroup none
  kv certs_d no
fi

# ---- docker（同时采运行态与 daemon.json 静态配置）----
DOCKER="$(command -v docker 2>/dev/null || echo none)"
kv docker_bin "$DOCKER"
if [ "$DOCKER" != none ]; then
  kv docker_ver "$(docker --version 2>/dev/null | awk '{print $3}' | tr -d ',')"
  d_active="$(systemctl is-active docker 2>/dev/null || echo unknown)"
  kv docker_active "$d_active"
  if [ "$d_active" = "active" ]; then
    kv docker_cgroup_driver "$(docker info --format '{{.CgroupDriver}}' 2>/dev/null || echo unknown)"
    kv docker_data_root "$(docker info --format '{{.DockerRootDir}}' 2>/dev/null || echo unknown)"
  else
    kv docker_cgroup_driver "stopped"
    kv docker_data_root "stopped"
  fi
  djson="${KT_DOCKER_DAEMON_JSON:-/etc/docker/daemon.json}"
  if [ -f "$djson" ]; then
    kv docker_daemon_json "present"
    if grep -q 'native\.cgroupdriver=systemd' "$djson" 2>/dev/null; then
      kv docker_conf_cgroup "systemd"
    elif grep -q 'native\.cgroupdriver=cgroupfs' "$djson" 2>/dev/null; then
      kv docker_conf_cgroup "cgroupfs"
    else
      kv docker_conf_cgroup "unset"
    fi
  else
    kv docker_daemon_json "absent"
    kv docker_conf_cgroup "unset"
  fi
else
  kv docker_ver none
  kv docker_active none
  kv docker_cgroup_driver none
  kv docker_data_root none
  kv docker_daemon_json none
  kv docker_conf_cgroup none
fi

# ---- 存量节点识别 ----
kv kubelet_bin "$(command -v kubelet 2>/dev/null || echo none)"
kv kubelet_active "$(systemctl is-active kubelet 2>/dev/null || echo unknown)"
kv kubeconfig "$([ -f /etc/kubernetes/kubelet.conf ] && echo yes || echo no)"
