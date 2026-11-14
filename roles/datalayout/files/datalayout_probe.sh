#!/bin/bash
# ============================================================================
# datalayout 只读采集：容器/节点数据目录现状与数据盘落位条件。
# 涉及 /var/lib/{containerd,docker,kubelet} 三种目录的当前形态（目录/软链/不存在）。
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

DATAROOT="${K8SPREP_DATA_ROOT:-/data}"
kv data_root "$DATAROOT"

# ---- 数据盘是否可用 ----
if mountpoint -q "$DATAROOT" 2>/dev/null; then
  kv data_mounted yes
  kv data_avail_gb "$(df -Pk "$DATAROOT" 2>/dev/null | awk 'NR==2{printf "%d", $4/1024/1024}')"
  kv data_src "$(findmnt -n -o SOURCE --target "$DATAROOT" 2>/dev/null)"
else
  kv data_mounted no
  kv data_avail_gb 0
  kv data_src ""
fi

# ---- /var/lib 所在分区 ----
kv var_lib_src "$(findmnt -n -o SOURCE --target /var/lib 2>/dev/null)"
kv var_lib_avail_gb "$(df -Pk /var/lib 2>/dev/null | awk 'NR==2{printf "%d", $4/1024/1024}')"

# ---- 三个目录的形态 ----
probe_dir() {
  local name="$1" path="$2"
  if [ -L "$path" ]; then
    kv "${name}_type" symlink
    kv "${name}_link" "$(readlink -f "$path" 2>/dev/null)"
    kv "${name}_has_data" "$([ -d "$(readlink -f "$path" 2>/dev/null)" ] && [ -n "$(ls -A "$(readlink -f "$path")" 2>/dev/null)" ] && echo yes || echo no)"
  elif [ -d "$path" ]; then
    kv "${name}_type" dir
    kv "${name}_link" ""
    kv "${name}_has_data" "$([ -n "$(ls -A "$path" 2>/dev/null)" ] && echo yes || echo no)"
  else
    kv "${name}_type" missing
    kv "${name}_link" ""
    kv "${name}_has_data" no
  fi
}
probe_dir containerd /var/lib/containerd
probe_dir docker     /var/lib/docker
probe_dir kubelet    /var/lib/kubelet

# ---- 运行时是否已装、是否已有容器在跑（决定能否安全切换）----
kv containerd_bin "$(command -v containerd 2>/dev/null || echo none)"
kv docker_bin "$(command -v docker 2>/dev/null || echo none)"
kv containerd_active "$(systemctl is-active containerd 2>/dev/null || echo unknown)"
kv docker_active "$(systemctl is-active docker 2>/dev/null || echo unknown)"

runpods=0
if command -v crictl >/dev/null 2>&1; then
  runpods=$(crictl ps -q 2>/dev/null | wc -l | tr -d ' ')
elif command -v docker >/dev/null 2>&1; then
  runpods=$(docker ps -q 2>/dev/null | wc -l | tr -d ' ')
fi
kv running_pods "$runpods"

# ---- fstab 里是否已有 bind 挂载 ----
kv fstab_bind "$(awk '$4 ~ /bind/ {print $2}' /etc/fstab 2>/dev/null | paste -sd, -)"

# ---- 运行时当前的数据根目录配置（只读提取）----
kv containerd_conf_root "$(awk -F'=' '/^[[:space:]]*root[[:space:]]*=/{gsub(/[ "]/,"",$2); print $2; exit}' /etc/containerd/config.toml 2>/dev/null)"
kv docker_data_root "$(awk -F'"' '/data-root/{print $4; exit}' /etc/docker/daemon.json 2>/dev/null)"
