#!/usr/bin/env bash
# ============================================================================
# 磁盘盘点与初始化（./kt disk）：
#   1) ls   : 只读盘点目标节点的块设备、分区与挂载情况，标出可初始化裸盘 (RAW-READY)
#   2) init : 安全预检 -> 备份 /etc/fstab -> 格式化 -> 建目录 -> 写 fstab -> 挂载验证
#
# 安全设计：
#   - init 强制要求显式指定 -g，避免误操作全集群；
#   - 绝不操作承载 /、/boot、/boot/efi、swap 的系统盘；
#   - 遇到已有文件系统/分区/LVM/RAID 的非空盘默认一律拒绝，绝不自动清盘；
#   - 改动 /etc/fstab 前自动调用 backup.yml 备份至 backup/disk/<主机>/<run_id>/。
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source ./lib/common.sh

usage() {
  cat <<'EOF'
用法: ./kt disk <子命令> [参数]

子命令:
  ls   [选项]                        只读盘点节点块设备，标出可初始化裸盘
  init <设备> [挂载点] -g TARGET     安全预检、格式化并挂载磁盘（挂载点默认 /data）

常用示例:
  ./kt disk ls -g all
  ./kt disk init vdd /qingstor -g k8s_worker --dry-run
  ./kt disk init vdd -g k8s_worker
  ./kt disk init /dev/nvme1n1 /data --fs xfs -g 'k8s_worker:&gpu-*' --yes

查看子命令详细参数:
  ./kt disk ls -h
  ./kt disk init -h
EOF
}

usage_ls() {
  cat <<'EOF'
用法: ./kt disk ls [选项]

只读盘点目标节点的块设备、分区、文件系统与挂载状态，标出系统盘 (OS-DISK)
与可直接初始化的裸盘 (RAW-READY)。不会对节点做任何改动。

参数:
  -g, --group TARGET      目标主机/组（默认 all）
  -i, --inventory FILE    主机清单（默认 inventory/hosts.yml）
  -f, --forks N           并发数
      --list-hosts        只列出目标主机
  -v|-vv|-vvv             详细输出
  -h, --help              帮助

示例:
  ./kt disk ls
  ./kt disk ls -g k8s_worker
EOF
}

usage_init() {
  cat <<'EOF'
用法: ./kt disk init <设备> [挂载点] -g TARGET [选项]

对目标节点执行安全预检、备份 /etc/fstab、格式化、写入 fstab (UUID) 并挂载。
遇到系统盘或已有文件系统/分区的非空盘一律拒绝（绝不自动清盘）。

参数:
  <设备>                  块设备名或路径（如 vdd、/dev/vdd、nvme1n1）
  [挂载点]                绝对路径（省略时默认 /data）
  -g, --group TARGET      目标主机/组（必填，全集群请显式写 -g all）
  -i, --inventory FILE    主机清单（默认 inventory/hosts.yml）
  -f, --forks N           并发数
      --fs TYPE           文件系统：xfs（默认，自动加 -n ftype=1）或 ext4
      --opts OPTS         写入 /etc/fstab 的挂载选项（默认 defaults,nofail）
      --label LABEL       格式化时设置卷标（可选）
      --owner USER[:GRP]  挂载后设置挂载点目录属主（可选）
      --mode MODE         挂载后设置挂载点目录权限，如 0755（可选）
      --allow-nonempty    挂载点目录已存在且非空时允许挂载（默认拒绝）
      --dry-run           演练模式：远端跑完安全预检并输出计划，不落盘
      --yes               跳过交互式二次确认
      --list-hosts        只列出将影响的主机
  -v|-vv|-vvv             详细输出
  -h, --help              帮助

示例:
  ./kt disk init vdd /qingstor -g k8s_worker --dry-run
  ./kt disk init vdd -g k8s_worker
  ./kt disk init /dev/nvme1n1 /data --fs ext4 --opts defaults,nofail --yes -g node2
EOF
}

# 公共连通性与台账预检（对齐主入口 kt）
disk_preflight() {
  require_ansible
  require_inventory
  require_groupvars
  require_vault
  prepare_dirs
  ensure_vault_password

  local _led_rc=0
  ledger_preflight || _led_rc=$?
  if ((_led_rc == 1)); then
    printf '\n'
    if [[ "${KT_SKIP_LEDGER_CHECK:-0}" == "1" ]]; then
      warn "登录台账为空（KT_SKIP_LEDGER_CHECK=1，按 ssh-agent/免密登录继续）：${KT_LEDGER_MSG}"
    else
      die "登录台账里没有可用凭据，节点认证将失败：
  ${KT_LEDGER_MSG}
  文件：${KT_VAULT_FILE}
  检查：./kt vault status  |  编辑：./kt vault edit"
    fi
  elif ((_led_rc == 3 || _led_rc == 4)); then
    warn "登录台账：${KT_LEDGER_MSG}"
  fi

  if ! sshpass_preflight; then
    printf '\n'
    if [[ "${KT_SKIP_LEDGER_CHECK:-0}" == "1" ]]; then
      warn "控制机没有 sshpass，但已指定跳过台账检查（假定走 ssh-agent 免密）"
    else
      die "控制机缺少 sshpass，口令登录无法进行（与节点账号无关）：
$(sshpass_hint)"
    fi
  fi
}

cmd_ls() {
  local FORKS="" LIST_ONLY=false VERBOSE=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      -g|--group)     k8s_target "$1" "${2:-}"; shift 2 ;;
      -i|--inventory) [[ -n "${2:-}" ]] || die "$1 需要指定清单文件"; KT_INVENTORY="$2"; shift 2 ;;
      -f|--forks)     [[ -n "${2:-}" ]] || die "$1 需要指定并发数"; FORKS="$2"; shift 2 ;;
      --list-hosts)   LIST_ONLY=true; shift ;;
      -v|-vv|-vvv|-vvvv) VERBOSE="$1"; shift ;;
      -h|--help)      usage_ls; exit 0 ;;
      -l|--limit)     die "-l 已取消，目标主机统一用 -g：
    你写的  -l ${2:-TARGET}
    改成    -g ${2:-TARGET}" ;;
      -*)             die "未知选项：$1（./kt disk ls -h 查看帮助）" ;;
      *)              die "多余参数：$1（./kt disk ls -h 查看帮助）" ;;
    esac
  done

  if [[ -n "$FORKS" ]]; then
    [[ "$FORKS" =~ ^[1-9][0-9]*$ ]] || die "--forks 必须是正整数，当前：${FORKS}"
  fi

  disk_preflight
  local -a VAULT_ARGS=()
  mapfile -t VAULT_ARGS < <(vault_args)

  local -a CMD=(ansible-playbook -i "$KT_INVENTORY" "${VAULT_ARGS[@]}" play-disk.yml --tags disk-ls --limit "$KT_TARGET")
  [[ -n "$FORKS" ]]   && CMD+=(--forks "$FORKS")
  [[ -n "$VERBOSE" ]] && CMD+=("$VERBOSE")

  if $LIST_ONLY; then
    exec "${CMD[@]}" --list-hosts
  fi

  local LOG_FILE="${KT_ROOT}/logs/disk-ls-${KT_RUN_ID}.log"
  step "磁盘盘点 | 目标：${KT_TARGET}"
  dim "日志：${LOG_FILE}"

  set +e
  "${CMD[@]}" -e "prep_run_id=${KT_RUN_ID}" 2>&1 | tee "$LOG_FILE"
  local RC=${PIPESTATUS[0]}
  set -e

  [[ $RC -eq 0 ]] || die "磁盘盘点失败（rc=${RC}），日志：${LOG_FILE}"
  info "磁盘盘点完成 ✓"
}

cmd_init() {
  local DEV_ARG="" MOUNT_DIR="/data" MOUNT_SET=false
  local FS="xfs" OPTS="defaults,nofail" LABEL="" OWNER="" MODE_PERM=""
  local ALLOW_NONEMPTY=false DRY_RUN=false YES=false LIST_ONLY=false
  local FORKS="" VERBOSE=""

  while [[ $# -gt 0 ]]; do
    case "$1" in
      -g|--group)     k8s_target "$1" "${2:-}"; shift 2 ;;
      -i|--inventory) [[ -n "${2:-}" ]] || die "$1 需要指定清单文件"; KT_INVENTORY="$2"; shift 2 ;;
      -f|--forks)     [[ -n "${2:-}" ]] || die "$1 需要指定并发数"; FORKS="$2"; shift 2 ;;
      --fs)           [[ -n "${2:-}" ]] || die "--fs 需要指定 xfs 或 ext4"; FS="$2"; shift 2 ;;
      --opts)         [[ -n "${2:-}" ]] || die "--opts 不能为空"; OPTS="$2"; shift 2 ;;
      --label)        [[ -n "${2:-}" ]] || die "--label 不能为空"; LABEL="$2"; shift 2 ;;
      --owner)        [[ -n "${2:-}" ]] || die "--owner 不能为空"; OWNER="$2"; shift 2 ;;
      --mode)         [[ -n "${2:-}" ]] || die "--mode 不能为空"; MODE_PERM="$2"; shift 2 ;;
      --allow-nonempty) ALLOW_NONEMPTY=true; shift ;;
      --dry-run)      DRY_RUN=true; shift ;;
      --yes)          YES=true; shift ;;
      --list-hosts)   LIST_ONLY=true; shift ;;
      -v|-vv|-vvv|-vvvv) VERBOSE="$1"; shift ;;
      -h|--help)      usage_init; exit 0 ;;
      -l|--limit)     die "-l 已取消，目标主机统一用 -g：
    你写的  -l ${2:-TARGET}
    改成    -g ${2:-TARGET}" ;;
      -*)             die "未知选项：$1（./kt disk init -h 查看帮助）" ;;
      *)
        if [[ -z "$DEV_ARG" ]]; then
          DEV_ARG="$1"
        elif ! $MOUNT_SET; then
          MOUNT_DIR="$1"
          MOUNT_SET=true
        else
          die "多余参数：$1（./kt disk init -h 查看帮助）"
        fi
        shift ;;
    esac
  done

  [[ -n "$DEV_ARG" ]] || { usage_init; exit 1; }

  # 1. 本地参数校验（连节点前先把明显错误拦住）
  if [[ "$DEV_ARG" != /* ]]; then
    DEV_ARG="/dev/${DEV_ARG}"
  fi
  [[ "$DEV_ARG" =~ ^/dev/[A-Za-z0-9_./-]+$ && "$DEV_ARG" != *".."* ]] || \
    die "非法块设备路径：${DEV_ARG}（示例：vdd 或 /dev/vdd）"

  while [[ "$MOUNT_DIR" != "/" && "$MOUNT_DIR" == */ ]]; do
    MOUNT_DIR="${MOUNT_DIR%/}"
  done
  [[ "$MOUNT_DIR" == /* && ! "$MOUNT_DIR" =~ [[:space:]] && "$MOUNT_DIR" != *".."* ]] || \
    die "挂载点必须是合法的绝对路径且不能包含空白：${MOUNT_DIR}"

  case "$MOUNT_DIR" in
    /|/bin|/boot|/boot/efi|/dev|/etc|/lib|/lib64|/proc|/root|/run|/sbin|/sys|/tmp|/usr|/var)
      die "禁止将磁盘挂载到系统关键目录：${MOUNT_DIR}"
      ;;
  esac

  [[ "$FS" == "xfs" || "$FS" == "ext4" ]] || die "--fs 仅支持 xfs 或 ext4，当前：${FS}"
  [[ -n "$OPTS" && ! "$OPTS" =~ [[:space:]] ]] || die "--opts 不能为空且不能包含空白字符，当前：${OPTS}"
  if [[ -n "$FORKS" ]]; then
    [[ "$FORKS" =~ ^[1-9][0-9]*$ ]] || die "--forks 必须是正整数，当前：${FORKS}"
  fi
  if [[ -n "$MODE_PERM" ]]; then
    [[ "$MODE_PERM" =~ ^[0-7]{3,4}$ ]] || die "--mode 必须是 3~4 位八进制权限（如 0755），当前：${MODE_PERM}"
  fi

  # 2. 强制显式 -g
  if [[ -z "${_KT_TARGET_SET}" ]]; then
    die "disk init 属于不可逆磁盘操作，必须显式指定目标主机 -g：
  示例：./kt disk init ${DEV_ARG} ${MOUNT_DIR} -g k8s_worker
  （若确认覆盖全集群，请显式写 -g all；建议先用 ./kt disk ls 查看各节点裸盘）"
  fi

  # 3. 环境与台账预检
  disk_preflight
  local -a VAULT_ARGS=()
  mapfile -t VAULT_ARGS < <(vault_args)

  local EXTRA_JSON
  EXTRA_JSON="$(python3 -c '
import json, sys
print(json.dumps({
    "prep_run_id": sys.argv[1],
    "disk_device": sys.argv[2],
    "disk_mount_dir": sys.argv[3],
    "disk_fs": sys.argv[4],
    "disk_mount_opts": sys.argv[5],
    "disk_label": sys.argv[6],
    "disk_owner": sys.argv[7],
    "disk_mode": sys.argv[8],
    "disk_allow_nonempty": sys.argv[9] == "true",
    "disk_dry_run": sys.argv[10] == "true",
}, ensure_ascii=False))
' "$KT_RUN_ID" "$DEV_ARG" "$MOUNT_DIR" "$FS" "$OPTS" "$LABEL" "$OWNER" "$MODE_PERM" "$ALLOW_NONEMPTY" "$DRY_RUN")"

  local -a CMD=(ansible-playbook -i "$KT_INVENTORY" "${VAULT_ARGS[@]}" play-disk.yml --tags disk-init --limit "$KT_TARGET")
  [[ -n "$FORKS" ]]   && CMD+=(--forks "$FORKS")
  [[ -n "$VERBOSE" ]] && CMD+=("$VERBOSE")

  if $LIST_ONLY; then
    exec "${CMD[@]}" --list-hosts -e "$EXTRA_JSON"
  fi

  # 4. 正式执行前打印清单并要求二次确认
  if ! $DRY_RUN && ! $YES; then
    local hosts_preview
    hosts_preview="$(ansible-playbook -i "$KT_INVENTORY" "${VAULT_ARGS[@]}" play-disk.yml --tags disk-init --limit "$KT_TARGET" --list-hosts -e "$EXTRA_JSON" 2>/dev/null || true)"
    printf '\n'
    warn "即将执行磁盘初始化操作（格式化属于不可逆变更）："
    echo "  目标模式 : ${KT_TARGET}"
    echo "  目标设备 : ${DEV_ARG}"
    echo "  挂载目录 : ${MOUNT_DIR}"
    echo "  文件系统 : ${FS}"
    echo "  fstab选项: ${OPTS}"
    echo "  非空盘策略: 严格拒绝（不自动清盘）"
    if [[ -n "$hosts_preview" ]]; then
      echo "  匹配主机 :"
      printf '%s\n' "$hosts_preview" | grep -E '^[[:space:]]{4,}' | sed 's/^/  /' || true
    fi
    printf '\n'

    if [[ ! -t 0 ]]; then
      die "非交互终端执行 disk init 必须追加 --yes（建议先跑 --dry-run 确认）"
    fi

    local ans=""
    read -r -p "确认继续执行? 请输入 yes 确认: " ans
    if [[ "$ans" != "yes" ]]; then
      warn "已取消执行"
      exit 0
    fi
  fi

  local LOG_FILE="${KT_ROOT}/logs/disk-init-${KT_RUN_ID}.log"
  step "磁盘初始化 | 目标：${KT_TARGET} | 设备：${DEV_ARG} -> ${MOUNT_DIR} (${FS})"
  $DRY_RUN && warn "演练模式：在目标节点跑完安全预检并输出计划，不落盘"
  dim "run_id: ${KT_RUN_ID}    日志: ${LOG_FILE}"

  set +e
  "${CMD[@]}" -e "$EXTRA_JSON" 2>&1 | tee "$LOG_FILE"
  local RC=${PIPESTATUS[0]}
  set -e

  [[ $RC -eq 0 ]] || die "磁盘初始化失败（rc=${RC}），日志：${LOG_FILE}"

  if $DRY_RUN; then
    info "磁盘预检演练完成 ✓（未对节点做任何改动）"
    dim "日志：${LOG_FILE}"
  else
    info "磁盘初始化完成 ✓"
    dim "日志：${LOG_FILE}"
    dim "备份：backup/disk/<主机>/${KT_RUN_ID}/etc/fstab（可用 ./kt backup show disk 查看）"
  fi
}

SUB="${1:-}"
if [[ -z "$SUB" ]]; then
  usage
  exit 1
fi

case "$SUB" in
  -h|--help|help)
    usage
    exit 0
    ;;
  ls)
    shift
    cmd_ls "$@"
    ;;
  init)
    shift
    cmd_init "$@"
    ;;
  *)
    die "未知子命令：${SUB}（仅支持 ls / init，./kt disk -h 查看帮助）"
    ;;
esac
