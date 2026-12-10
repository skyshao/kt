#!/usr/bin/env bash
# ============================================================================
# 远端磁盘安全预检、格式化与挂载脚本（由 play-disk.yml 的 disk-init 调用）
# 输出固定状态行：KT_DISK_STATE=<READY|SKIP|FIX_FSTAB|BLOCKED>
#
# 安全红线：
#   1) 绝对禁止操作任何承载 /、/boot、/boot/efi 或 swap 的系统盘；
#   2) 遇到已有文件系统、分区表、LVM/RAID 或残余签名的非空盘一律拒绝（绝不自动擦除）；
#   3) 支持幂等检查：已按目标文件系统挂载到目标目录时，视情况 SKIP 或仅补写 fstab。
# ============================================================================
set -Eeuo pipefail

MODE=""
DEVICE=""
MOUNT_DIR="/data"
FS="xfs"
OPTS="defaults,nofail"
LABEL=""
OWNER=""
MODE_PERM=""
ALLOW_NONEMPTY="false"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode)           MODE="${2:-}"; shift 2 ;;
    --device)         DEVICE="${2:-}"; shift 2 ;;
    --mount-dir)      MOUNT_DIR="${2:-}"; shift 2 ;;
    --fs)             FS="${2:-}"; shift 2 ;;
    --opts)           OPTS="${2:-}"; shift 2 ;;
    --label)          LABEL="${2:-}"; shift 2 ;;
    --owner)          OWNER="${2:-}"; shift 2 ;;
    --mode-perm)      MODE_PERM="${2:-}"; shift 2 ;;
    --allow-nonempty) ALLOW_NONEMPTY="${2:-}"; shift 2 ;;
    *)
      echo "[ERROR] 未知参数：$1" >&2
      echo "KT_DISK_STATE=BLOCKED"
      exit 1
      ;;
  esac
done

block_fail() {
  echo "[BLOCKED] $*"
  echo "KT_DISK_STATE=BLOCKED"
  exit 1
}

[[ "$MODE" == "check" || "$MODE" == "apply" ]] || block_fail "无效执行模式：${MODE}（仅支持 check / apply）"
[[ -n "$DEVICE" ]] || block_fail "未指定目标块设备"
[[ "$FS" == "xfs" || "$FS" == "ext4" ]] || block_fail "不支持的文件系统：${FS}（仅支持 xfs / ext4）"
[[ -n "$OPTS" && ! "$OPTS" =~ [[:space:]] ]] || block_fail "挂载选项无效：${OPTS}"

# 规范化设备名与挂载点路径
if [[ "$DEVICE" != /* ]]; then
  DEVICE="/dev/${DEVICE}"
fi
[[ "$DEVICE" =~ ^/dev/[A-Za-z0-9_./-]+$ && "$DEVICE" != *".."* ]] || block_fail "非法设备路径：${DEVICE}"

while [[ "$MOUNT_DIR" != "/" && "$MOUNT_DIR" == */ ]]; do
  MOUNT_DIR="${MOUNT_DIR%/}"
done
[[ "$MOUNT_DIR" == /* && ! "$MOUNT_DIR" =~ [[:space:]] && "$MOUNT_DIR" != *".."* ]] || block_fail "非法挂载点路径：${MOUNT_DIR}"

case "$MOUNT_DIR" in
  /|/bin|/boot|/boot/efi|/dev|/etc|/lib|/lib64|/proc|/root|/run|/sbin|/sys|/tmp|/usr|/var)
    block_fail "禁止将磁盘挂载到系统关键目录：${MOUNT_DIR}"
    ;;
esac

# ---------------------------------------------------------------- 块设备基础校验
[[ -b "$DEVICE" ]] || block_fail "块设备不存在或不是块设备：${DEVICE}"
REAL_DEV="$(readlink -f "$DEVICE" 2>/dev/null || printf '%s' "$DEVICE")"
BASE_DEV="${REAL_DEV##*/}"

RO_FLAG="$(lsblk -ndo RO "$REAL_DEV" 2>/dev/null | head -n1 | tr -d '[:space:]' || true)"
[[ "$RO_FLAG" != "1" ]] || block_fail "目标设备为只读设备 (RO=1)：${DEVICE} (${REAL_DEV})"

# ---------------------------------------------------------------- 系统盘红线收集
collect_underlying_disks() {
  local target_src="${1:-}"
  [[ -n "$target_src" ]] || return 0
  target_src="${target_src%%\[*}"
  if [[ -f "$target_src" && ! -b "$target_src" ]]; then
    target_src="$(findmnt -rn -o SOURCE -T "$target_src" 2>/dev/null || true)"
    target_src="${target_src%%\[*}"
  fi
  [[ -b "$target_src" ]] || return 0
  local rsrc name type dp found=0
  rsrc="$(readlink -f "$target_src" 2>/dev/null || printf '%s' "$target_src")"
  while read -r name type; do
    [[ -n "$name" ]] || continue
    if [[ "$type" == "disk" ]]; then
      dp="$(readlink -f "/dev/${name##*/}" 2>/dev/null || printf '/dev/%s' "${name##*/}")"
      printf '%s\n' "$dp"
      found=1
    fi
  done < <(lsblk -srno NAME,TYPE "$rsrc" 2>/dev/null || true)
  if [[ $found -eq 0 ]]; then
    local cur="$rsrc" pk
    for _ in 1 2 3 4 5; do
      pk="$(lsblk -ndo PKNAME "$cur" 2>/dev/null | head -n1 || true)"
      if [[ -z "$pk" ]]; then
        readlink -f "$cur" 2>/dev/null || printf '%s\n' "$cur"
        break
      fi
      cur="/dev/${pk##*/}"
    done
  fi
}

OS_DISKS=" "
for mp in / /boot /boot/efi; do
  mp_src="$(findmnt -rn -o SOURCE "$mp" 2>/dev/null | head -n1 || true)"
  while IFS= read -r d; do
    [[ -n "$d" && "$OS_DISKS" != *" ${d} "* ]] && OS_DISKS="${OS_DISKS}${d} "
  done < <(collect_underlying_disks "$mp_src")
done

if [[ -r /proc/swaps ]]; then
  while read -r sw_src _; do
    [[ -n "$sw_src" ]] || continue
    while IFS= read -r d; do
      [[ -n "$d" && "$OS_DISKS" != *" ${d} "* ]] && OS_DISKS="${OS_DISKS}${d} "
    done < <(collect_underlying_disks "$sw_src")
  done < <(awk 'NR>1 {print $1}' /proc/swaps 2>/dev/null || true)
fi

while IFS= read -r target_base_disk; do
  [[ -n "$target_base_disk" ]] || continue
  if [[ "$OS_DISKS" == *" ${target_base_disk} "* ]]; then
    block_fail "目标设备 ${DEVICE} (${REAL_DEV}) 属于系统盘/Swap 底层磁盘 (${target_base_disk})，严禁操作！"
  fi
done < <(collect_underlying_disks "$REAL_DEV")

# 读取 /etc/fstab 生效行工具函数
fstab_has_mount_dir() {
  local dir="$1"
  [[ -r /etc/fstab ]] || return 1
  awk -v d="$dir" '$0 !~ /^[[:space:]]*#/ && NF >= 2 && $2 == d { found=1; exit } END { exit !found }' /etc/fstab
}

fstab_has_uuid() {
  local uuid="$1"
  [[ -n "$uuid" && -r /etc/fstab ]] || return 1
  awk -v u="UUID=${uuid}" '$0 !~ /^[[:space:]]*#/ && NF >= 1 && $1 == u { found=1; exit } END { exit !found }' /etc/fstab
}

fstab_mount_for_uuid() {
  local uuid="$1"
  [[ -n "$uuid" && -r /etc/fstab ]] || return 0
  awk -v u="UUID=${uuid}" '$0 !~ /^[[:space:]]*#/ && NF >= 2 && $1 == u { print $2; exit }' /etc/fstab
}

# ---------------------------------------------------------------- 幂等性检测
CURRENT_MNT="$(findmnt -rn -o TARGET -S "$REAL_DEV" 2>/dev/null | head -n1 || true)"
if [[ -z "$CURRENT_MNT" && "$DEVICE" != "$REAL_DEV" ]]; then
  CURRENT_MNT="$(findmnt -rn -o TARGET -S "$DEVICE" 2>/dev/null | head -n1 || true)"
fi

if [[ -n "$CURRENT_MNT" ]]; then
  if [[ "$CURRENT_MNT" != "$MOUNT_DIR" ]]; then
    block_fail "设备 ${DEVICE} (${REAL_DEV}) 已挂载到其他目录 ${CURRENT_MNT}（目标目录为 ${MOUNT_DIR}）"
  fi
  CURRENT_FS="$(findmnt -rn -o FSTYPE -T "$MOUNT_DIR" 2>/dev/null | head -n1 || true)"
  if [[ "$CURRENT_FS" != "$FS" ]]; then
    block_fail "设备 ${DEVICE} 已挂载到 ${MOUNT_DIR}，但当前文件系统为 ${CURRENT_FS:-未知}，与目标 ${FS} 不一致"
  fi

  CUR_UUID="$(blkid -s UUID -o value "$REAL_DEV" 2>/dev/null | head -n1 || true)"
  [[ -n "$CUR_UUID" ]] || block_fail "设备 ${DEVICE} 已挂载到 ${MOUNT_DIR}，但无法读取 UUID"

  if fstab_has_uuid "$CUR_UUID"; then
    F_MNT="$(fstab_mount_for_uuid "$CUR_UUID")"
    if [[ "$F_MNT" != "$MOUNT_DIR" ]]; then
      block_fail "/etc/fstab 中 UUID=${CUR_UUID} 对应的挂载点为 ${F_MNT}，与当前目标 ${MOUNT_DIR} 不一致"
    fi
    echo "[SKIP] ${DEVICE} (${REAL_DEV}) 已格式化为 ${FS} 并挂载到 ${MOUNT_DIR}，且 /etc/fstab 已存在持久化配置，跳过。"
    df -hT "$MOUNT_DIR"
    echo "KT_DISK_STATE=SKIP"
    exit 0
  fi

  if fstab_has_mount_dir "$MOUNT_DIR"; then
    block_fail "/etc/fstab 中挂载点 ${MOUNT_DIR} 已被其他条目占用，请人工核对后处理"
  fi

  if [[ "$MODE" == "check" ]]; then
    echo "[FIX_FSTAB] ${DEVICE} (${REAL_DEV}) 已挂载 ${FS} 到 ${MOUNT_DIR}，仅缺 /etc/fstab 条目；apply 将直接补写（不重新格式化）。"
    echo "  计划写入: UUID=${CUR_UUID} ${MOUNT_DIR} ${FS} ${OPTS} 0 0"
    echo "KT_DISK_STATE=FIX_FSTAB"
    exit 0
  fi

  # --mode apply: 仅补写 /etc/fstab
  if [[ -s /etc/fstab && "$(tail -c1 /etc/fstab 2>/dev/null || true)" != "" ]]; then
    printf '\n' >> /etc/fstab
  fi
  printf 'UUID=%s %s %s %s 0 0\n' "$CUR_UUID" "$MOUNT_DIR" "$FS" "$OPTS" >> /etc/fstab
  if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload 2>/dev/null || true
  fi
  echo "[OK] 已补写 /etc/fstab 持久化配置：UUID=${CUR_UUID} ${MOUNT_DIR} ${FS} ${OPTS} 0 0"
  df -hT "$MOUNT_DIR"
  echo "KT_DISK_STATE=FIX_FSTAB"
  exit 0
fi

# ---------------------------------------------------------------- 挂载点冲突校验
if mountpoint -q "$MOUNT_DIR" 2>/dev/null; then
  OTHER_SRC="$(findmnt -rn -o SOURCE "$MOUNT_DIR" 2>/dev/null | head -n1 || true)"
  block_fail "挂载点 ${MOUNT_DIR} 已被其他设备占用（${OTHER_SRC:-未知设备}）"
fi

if fstab_has_mount_dir "$MOUNT_DIR"; then
  block_fail "/etc/fstab 中已存在挂载点 ${MOUNT_DIR} 的配置，请先核对 /etc/fstab"
fi

if [[ -e "$MOUNT_DIR" && ! -d "$MOUNT_DIR" ]]; then
  block_fail "目标路径 ${MOUNT_DIR} 已存在且不是目录"
fi

if [[ -d "$MOUNT_DIR" && "$ALLOW_NONEMPTY" != "true" ]]; then
  if [[ -n "$(ls -A "$MOUNT_DIR" 2>/dev/null || true)" ]]; then
    block_fail "挂载点目录 ${MOUNT_DIR} 非空（为防止遮蔽原有数据已拒绝；确认可挂载请追加 --allow-nonempty）"
  fi
fi

# ---------------------------------------------------------------- 严格裸盘校验（绝不自动清盘）
CHILD_CNT="$(lsblk -nrpo NAME "$REAL_DEV" 2>/dev/null | wc -l | tr -d ' ')"
if [[ -n "$CHILD_CNT" && "$CHILD_CNT" -gt 1 ]]; then
  CHILDREN="$(lsblk -nrpo NAME "$REAL_DEV" 2>/dev/null | tail -n +2 | paste -sd, -)"
  block_fail "设备 ${DEVICE} (${REAL_DEV}) 已有分区或子设备（${CHILDREN}），默认严格拒绝！"
fi

if [[ -d "/sys/block/${BASE_DEV}/holders" ]]; then
  HOLDERS="$(ls -1A "/sys/block/${BASE_DEV}/holders" 2>/dev/null | paste -sd, - || true)"
  if [[ -n "$HOLDERS" ]]; then
    block_fail "设备 ${DEVICE} (${REAL_DEV}) 正在被上层映射占用（holders: ${HOLDERS}），默认严格拒绝！"
  fi
fi

EXIST_FS="$(blkid -o value -s TYPE "$REAL_DEV" 2>/dev/null | head -n1 || true)"
EXIST_PT="$(blkid -o value -s PTTYPE "$REAL_DEV" 2>/dev/null | head -n1 || true)"
if [[ -n "$EXIST_FS" || -n "$EXIST_PT" ]]; then
  block_fail "设备 ${DEVICE} (${REAL_DEV}) 已存在文件系统/分区表（FSTYPE=${EXIST_FS:-无}, PTTYPE=${EXIST_PT:-无}），默认严格拒绝！"
fi

if command -v wipefs >/dev/null 2>&1; then
  WIPE_SIGS="$(wipefs --noheadings "$REAL_DEV" 2>/dev/null || true)"
  if [[ -n "$WIPE_SIGS" ]]; then
    block_fail "设备 ${DEVICE} (${REAL_DEV}) 检测到残余磁盘签名（${WIPE_SIGS//$'\n'/; }），默认严格拒绝！"
  fi
fi

# ---------------------------------------------------------------- 格式化工具校验
MKFS_BIN="mkfs.${FS}"
if ! command -v "$MKFS_BIN" >/dev/null 2>&1; then
  if [[ "$FS" == "xfs" ]]; then
    block_fail "节点缺少 ${MKFS_BIN}，请先安装 xfsprogs 软件包"
  else
    block_fail "节点缺少 ${MKFS_BIN}，请先安装 e2fsprogs 软件包"
  fi
fi

DISK_SIZE="$(lsblk -ndo SIZE "$REAL_DEV" 2>/dev/null | head -n1 || true)"
DISK_MODEL="$(lsblk -ndo MODEL "$REAL_DEV" 2>/dev/null | head -n1 || true)"

# ---------------------------------------------------------------- check 模式输出
if [[ "$MODE" == "check" ]]; then
  echo "[READY] 预检通过（未做任何写入）"
  echo "  设备    : ${DEVICE} (真实设备: ${REAL_DEV}, 容量: ${DISK_SIZE:-未知}, 型号: ${DISK_MODEL:-未知})"
  echo "  挂载点  : ${MOUNT_DIR}"
  echo "  文件系统: ${FS}${LABEL:+ (label=${LABEL})}"
  echo "  fstab   : UUID=<格式化后生成> ${MOUNT_DIR} ${FS} ${OPTS} 0 0"
  [[ -n "$OWNER" ]]     && echo "  属主    : ${OWNER}"
  [[ -n "$MODE_PERM" ]] && echo "  权限    : ${MODE_PERM}"
  echo "KT_DISK_STATE=READY"
  exit 0
fi

# ---------------------------------------------------------------- apply 模式：格式化与挂载
echo "[STEP 1/4] 格式化 ${REAL_DEV} (${FS})"
if [[ "$FS" == "xfs" ]]; then
  # 严格裸盘检查已通过，且不传 -f 留作最后一层兜底保护
  if [[ -n "$LABEL" ]]; then
    mkfs.xfs -n ftype=1 -L "$LABEL" "$REAL_DEV"
  else
    mkfs.xfs -n ftype=1 "$REAL_DEV"
  fi
else
  # ext4 对整盘（无分区表）格式化时必须带 -F，否则会交互式等待输入导致挂起
  if [[ -n "$LABEL" ]]; then
    mkfs.ext4 -F -L "$LABEL" "$REAL_DEV"
  else
    mkfs.ext4 -F "$REAL_DEV"
  fi
fi

if command -v udevadm >/dev/null 2>&1; then
  udevadm settle 2>/dev/null || true
fi

UUID="$(blkid -s UUID -o value "$REAL_DEV" 2>/dev/null | head -n1 || true)"
if [[ -z "$UUID" ]]; then
  sleep 1
  UUID="$(blkid -s UUID -o value "$REAL_DEV" 2>/dev/null | head -n1 || true)"
fi
[[ -n "$UUID" ]] || block_fail "格式化后未能读取 ${REAL_DEV} 的 UUID"

if fstab_has_uuid "$UUID"; then
  block_fail "/etc/fstab 中已存在 UUID=${UUID}，中止写入以防重复条目"
fi

echo "[STEP 2/4] 创建挂载点 ${MOUNT_DIR} 并写入 /etc/fstab"
mkdir -p "$MOUNT_DIR"
if [[ -s /etc/fstab && "$(tail -c1 /etc/fstab 2>/dev/null || true)" != "" ]]; then
  printf '\n' >> /etc/fstab
fi
printf 'UUID=%s %s %s %s 0 0\n' "$UUID" "$MOUNT_DIR" "$FS" "$OPTS" >> /etc/fstab

if command -v systemctl >/dev/null 2>&1; then
  systemctl daemon-reload 2>/dev/null || true
fi

echo "[STEP 3/4] 执行挂载 ${MOUNT_DIR}"
mount "$MOUNT_DIR"

if [[ -n "$OWNER" ]]; then
  chown "$OWNER" "$MOUNT_DIR"
fi
if [[ -n "$MODE_PERM" ]]; then
  chmod "$MODE_PERM" "$MOUNT_DIR"
fi

echo "[STEP 4/4] 验证挂载结果"
findmnt -rn -o SOURCE,TARGET,FSTYPE,OPTIONS "$MOUNT_DIR"
df -hT "$MOUNT_DIR"
echo "[OK] 初始化磁盘 ${DEVICE} (${REAL_DEV}, UUID=${UUID}) -> ${MOUNT_DIR} 完成。"
echo "KT_DISK_STATE=READY"
