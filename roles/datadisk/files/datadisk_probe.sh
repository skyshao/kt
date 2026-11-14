#!/bin/bash
# ============================================================================
# datadisk 只读采集：把一块盘的「前世今生」全部查清楚，再决定能不能动它。
# 入参（环境变量）：K8SPREP_DATA_DEV（整盘设备）、K8SPREP_DATA_MOUNT（目标挂载点）
# 输出严格为 key=value 单行，不修改任何状态。
# ============================================================================
kv() { printf '%s=%s\n' "$1" "$(printf '%s' "$2" | tr '\n' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"; }

DEV="${K8SPREP_DATA_DEV:-}"
MNT="${K8SPREP_DATA_MOUNT:-/data}"

kv dev "$DEV"
kv target "$MNT"

if [ -z "$DEV" ]; then
  kv dev_configured no
  exit 0
fi
kv dev_configured yes

if [ ! -e "$DEV" ]; then
  kv dev_exists no
  exit 0
fi
kv dev_exists yes

# ---- 盘本身 ----
REAL="$(readlink -f "$DEV" 2>/dev/null)"
kv dev_real "$REAL"
kv dev_type "$(lsblk -dn -o TYPE "$DEV" 2>/dev/null)"
kv dev_size_gb "$(lsblk -bdn -o SIZE "$DEV" 2>/dev/null | awk '{printf "%d", $1/1024/1024/1024}')"
kv dev_rota "$(lsblk -dn -o ROTA "$DEV" 2>/dev/null)"
kv dev_tran "$(lsblk -dn -o TRAN "$DEV" 2>/dev/null)"
kv dev_model "$(lsblk -dn -o MODEL "$DEV" 2>/dev/null)"
kv dev_serial "$(lsblk -dn -o SERIAL "$DEV" 2>/dev/null)"
kv dev_readonly "$(lsblk -dn -o RO "$DEV" 2>/dev/null)"

# ---- 现有内容 ----
kv dev_fstype "$(blkid -o value -s TYPE "$DEV" 2>/dev/null)"
kv dev_uuid "$(blkid -o value -s UUID "$DEV" 2>/dev/null)"
kv dev_parttable "$(blkid -o value -s PTTYPE "$DEV" 2>/dev/null)"
kv dev_parts "$(lsblk -n -o NAME,TYPE "$DEV" 2>/dev/null | awk '$2=="part"' | wc -l | tr -d ' ')"
kv dev_signatures "$(blkid -p "$DEV" 2>/dev/null | sed 's/.*TYPE="\([^"]*\)".*/\1/' | head -1)"
kv dev_mounts "$(lsblk -n -o MOUNTPOINT "$DEV" 2>/dev/null | grep -v '^$' | sort -u | paste -sd, -)"
kv pv_vg "$(pvs --noheadings -o vg_name "$DEV" 2>/dev/null | tr -d ' ')"
PVVG="$(pvs --noheadings -o vg_name "$DEV" 2>/dev/null | tr -d ' ')"
if [ -n "$PVVG" ]; then
  kv lv_path "$(lvs --noheadings -o lv_path --select "vg_name=$PVVG" 2>/dev/null | tr -d ' ' | paste -sd, -)"
  kv lv_size "$(lvs --noheadings -o lv_size --select "vg_name=$PVVG" 2>/dev/null | tr -d ' ' | paste -sd, -)"
else
  kv lv_path ""
  kv lv_size ""
fi
kv md_array "$(lsblk -n -o NAME,TYPE "$DEV" 2>/dev/null | awk '$2=="raid%"{print $1}' | paste -sd, -)"

# ---- 是否系统盘（必须拦死的情形）----
rootsrc="$(findmnt -n -o SOURCE / 2>/dev/null | head -1)"
rootdisk="$(lsblk -no PKNAME "$rootsrc" 2>/dev/null | head -1)"
if [ -n "$rootdisk" ] && [ "$REAL" = "/dev/$rootdisk" ]; then
  kv dev_is_system yes
elif [ -n "$rootsrc" ] && [ "$REAL" = "$(readlink -f "$rootsrc" 2>/dev/null)" ]; then
  kv dev_is_system yes
else
  kv dev_is_system no
fi
kv dev_has_boot "$(lsblk -n -o MOUNTPOINT "$DEV" 2>/dev/null | grep -cE '^/(boot|boot/efi)$')"
kv dev_has_swap "$(lsblk -n -o MOUNTPOINT "$DEV" 2>/dev/null | grep -c '^\[')"

# ---- 目标挂载点现状 ----
if [ -d "$MNT" ]; then
  kv target_dir_exists yes
  kv target_entries "$(ls -A "$MNT" 2>/dev/null | wc -l | tr -d ' ')"
else
  kv target_dir_exists no
  kv target_entries 0
fi

if mountpoint -q "$MNT" 2>/dev/null; then
  kv target_mounted yes
  kv target_src "$(findmnt -n -o SOURCE --target "$MNT" 2>/dev/null)"
  kv target_fs "$(findmnt -n -o FSTYPE --target "$MNT" 2>/dev/null)"
  kv target_opts "$(findmnt -n -o OPTIONS --target "$MNT" 2>/dev/null)"
  kv target_avail_gb "$(df -Pk "$MNT" 2>/dev/null | awk 'NR==2{printf "%d", $4/1024/1024}')"
  kv target_used_pct "$(df -Pk "$MNT" 2>/dev/null | awk 'NR==2{gsub("%","",$5); print $5}')"
else
  kv target_mounted no
fi

# ---- fstab 里是否已有登记 ----
kv fstab_match "$(awk -v d="$DEV" -v m="$MNT" '$1==d || $2==m {print $1" "$2" "$3; exit}' /etc/fstab 2>/dev/null)"
kv fstab_uuid_match "$(awk -v u="UUID=$(blkid -o value -s UUID "$DEV" 2>/dev/null)" '$1==u {print $1" "$2; exit}' /etc/fstab 2>/dev/null)"

# ---- 工具可用性（本工具不代装包，只报告）----
kv tool_pvcreate "$(command -v pvcreate >/dev/null 2>&1 && echo yes || echo no)"
kv tool_mkfs "$(for f in ${K8SPREP_FS:-xfs} ext4; do command -v "mkfs.$f" >/dev/null 2>&1 && echo "$f" && break; done)"

# ---- 同类型其它盘，便于人工核对设备名是否选错 ----
kv other_disks "$(lsblk -dn -o NAME,SIZE,TYPE 2>/dev/null | awk '$3=="disk"{print $1"("$2")"}' | paste -sd, -)"
