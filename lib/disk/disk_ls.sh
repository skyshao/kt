#!/usr/bin/env bash
# ============================================================================
# 远端只读块设备盘点脚本（由 play-disk.yml 的 disk-ls 调用）
# 枚举节点块设备、分区与挂载情况，识别系统盘并标出可初始化的裸盘（RAW-READY）。
# ============================================================================
set -u

os_disks=" "

add_os_disk_from_source() {
  local src="${1:-}"
  [[ -n "$src" ]] || return 0
  # 剥离 btrfs 子卷后缀，例如 /dev/vda2[/@] -> /dev/vda2
  src="${src%%\[*}"

  # 若是 swapfile 等普通文件，反查其所在挂载设备
  if [[ -f "$src" && ! -b "$src" ]]; then
    src="$(findmnt -rn -o SOURCE -T "$src" 2>/dev/null || true)"
    src="${src%%\[*}"
  fi
  [[ -b "$src" ]] || return 0

  local real_src
  real_src="$(readlink -f "$src" 2>/dev/null || printf '%s' "$src")"

  # 通过 lsblk -sr 反查所有底层 disk 设备（覆盖分区、LVM、multipath 等）
  local name type dev_path found=0
  while read -r name type; do
    [[ -n "$name" ]] || continue
    if [[ "$type" == "disk" ]]; then
      dev_path="/dev/${name##*/}"
      dev_path="$(readlink -f "$dev_path" 2>/dev/null || printf '%s' "$dev_path")"
      if [[ "$os_disks" != *" ${dev_path} "* ]]; then
        os_disks="${os_disks}${dev_path} "
      fi
      found=1
    fi
  done < <(lsblk -srno NAME,TYPE "$real_src" 2>/dev/null || true)

  # 兜底：逐级回溯 PKNAME
  if [[ $found -eq 0 ]]; then
    local cur="$real_src" pk
    for _ in 1 2 3 4 5; do
      pk="$(lsblk -ndo PKNAME "$cur" 2>/dev/null | head -n1 || true)"
      if [[ -z "$pk" ]]; then
        cur="$(readlink -f "$cur" 2>/dev/null || printf '%s' "$cur")"
        if [[ "$os_disks" != *" ${cur} "* ]]; then
          os_disks="${os_disks}${cur} "
        fi
        break
      fi
      cur="/dev/${pk##*/}"
    done
  fi
}

for mp in / /boot /boot/efi; do
  src="$(findmnt -rn -o SOURCE "$mp" 2>/dev/null | head -n1 || true)"
  add_os_disk_from_source "$src"
done

if [[ -r /proc/swaps ]]; then
  while read -r swap_src _; do
    [[ -n "$swap_src" ]] || continue
    add_os_disk_from_source "$swap_src"
  done < <(awk 'NR>1 {print $1}' /proc/swaps 2>/dev/null || true)
fi

extract_pair() {
  local line="$1" key="$2"
  if [[ "$line" =~ ${key}=\"([^\"]*)\" ]]; then
    printf '%s' "${BASH_REMATCH[1]}"
  fi
}

printf '%-20s %-8s %-6s %-10s %-22s %s\n' "DEVICE" "SIZE" "TYPE" "FSTYPE" "MOUNTPOINT" "STATUS"
printf '%-20s %-8s %-6s %-10s %-22s %s\n' "--------------------" "--------" "------" "----------" "----------------------" "---------"

raw_candidates=()

while IFS= read -r disk_line; do
  [[ -n "$disk_line" ]] || continue
  dev="$(extract_pair "$disk_line" "NAME")"
  size="$(extract_pair "$disk_line" "SIZE")"
  dtype="$(extract_pair "$disk_line" "TYPE")"
  ro="$(extract_pair "$disk_line" "RO")"

  [[ "$dtype" == "disk" ]] || continue
  case "$dev" in
    /dev/loop*|/dev/ram*|/dev/zram*|/dev/sr*|/dev/fd*) continue ;;
  esac

  real_dev="$(readlink -f "$dev" 2>/dev/null || printf '%s' "$dev")"
  base_dev="${real_dev##*/}"

  # 收集该磁盘及其子设备行
  child_lines=()
  while IFS= read -r cl; do
    [[ -n "$cl" ]] && child_lines+=("$cl")
  done < <(lsblk -nrpo NAME,TYPE,SIZE,FSTYPE,MOUNTPOINT -P "$real_dev" 2>/dev/null || true)

  # 读取磁盘自身属性（blkid 优先补充，避免旧版 lsblk 未识别新签名）
  disk_fstype=""
  disk_pttype=""
  disk_mnt=""
  if ((${#child_lines[@]} > 0)); then
    disk_fstype="$(extract_pair "${child_lines[0]}" "FSTYPE")"
    disk_mnt="$(extract_pair "${child_lines[0]}" "MOUNTPOINT")"
  fi
  blk_fs="$(blkid -o value -s TYPE "$real_dev" 2>/dev/null | head -n1 || true)"
  blk_pt="$(blkid -o value -s PTTYPE "$real_dev" 2>/dev/null | head -n1 || true)"
  [[ -n "$blk_fs" ]] && disk_fstype="$blk_fs"
  [[ -n "$blk_pt" ]] && disk_pttype="$blk_pt"

  holders_count=0
  if [[ -d "/sys/block/${base_dev}/holders" ]]; then
    holders_count="$(ls -1A "/sys/block/${base_dev}/holders" 2>/dev/null | wc -l | tr -d ' ')"
  fi

  is_os=0
  if [[ "$os_disks" == *" ${real_dev} "* || "$os_disks" == *" ${dev} "* ]]; then
    is_os=1
  fi

  status="RAW-READY"
  if [[ $is_os -eq 1 ]]; then
    status="OS-DISK"
  elif [[ "$ro" == "1" ]]; then
    status="READ-ONLY"
  elif [[ -n "$disk_mnt" ]]; then
    status="MOUNTED"
  elif ((${#child_lines[@]} > 1)) || [[ "$holders_count" != "0" ]] || [[ -n "$disk_fstype" ]] || [[ -n "$disk_pttype" ]]; then
    status="IN-USE"
  else
    raw_candidates+=("${dev}(${size})")
  fi

  shown_fs="${disk_fstype:-${disk_pttype:--}}"
  shown_mnt="${disk_mnt:--}"
  printf '%-20s %-8s %-6s %-10s %-22s %s\n' "$dev" "${size:--}" "$dtype" "$shown_fs" "$shown_mnt" "$status"

  # 打印子分区 / LVM 成员
  if ((${#child_lines[@]} > 1)); then
    for ((i = 1; i < ${#child_lines[@]}; i++)); do
      c_line="${child_lines[$i]}"
      c_name="$(extract_pair "$c_line" "NAME")"
      c_type="$(extract_pair "$c_line" "TYPE")"
      c_size="$(extract_pair "$c_line" "SIZE")"
      c_fs="$(extract_pair "$c_line" "FSTYPE")"
      c_mnt="$(extract_pair "$c_line" "MOUNTPOINT")"
      c_status=""
      if [[ $is_os -eq 1 ]]; then
        c_status="OS-PART"
      elif [[ -n "$c_mnt" ]]; then
        c_status="MOUNTED"
      else
        c_status="IN-USE"
      fi
      printf '  %-18s %-8s %-6s %-10s %-22s %s\n' "└─${c_name##*/}" "${c_size:--}" "${c_type:--}" "${c_fs:--}" "${c_mnt:--}" "$c_status"
    done
  fi
done < <(lsblk -dnpo NAME,SIZE,TYPE,RO -P 2>/dev/null || true)

echo "--------------------------------------------------------------------------------"
if ((${#raw_candidates[@]} > 0)); then
  echo "可初始化裸盘 (RAW-READY): ${raw_candidates[*]}"
else
  echo "可初始化裸盘 (RAW-READY): 无"
fi
