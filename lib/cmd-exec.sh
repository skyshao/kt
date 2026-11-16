#!/usr/bin/env bash
# ============================================================================
# 批量执行：给几十台机器同时查状态、改配置、跑脚本，不必写 playbook。
# 这是「基于台账批量下发」的基础能力，其余模块在它之上做标准化。
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source ./lib/common.sh

usage() {
  cat <<'EOF'
用法: ./k8s-prep exec -a "命令" [选项]        或  ./k8s-prep exec "命令"

  -g, --group TARGET   目标主机（默认 all）。-l / --limit 是同一个参数的别名：
                         k8s_master                  组
                         bj-test-node01              单机
                         'bj-test-*'                 通配
                         'all:!bj-test-ix-node01'    排除
                         'k8s_master:&bj-test-cpu-*' 交集
  -a, --args ARGS      要执行的命令（shell 模块）
  -m, --module MODULE  改用其它模块：shell / command / ping / setup / systemd / service / stat
  -f, --forks N        并发数（默认 50）
  -b, --become         提权执行（sudo）
      --i-know         允许执行高危命令（mkfs/wipefs/rm -rf/reboot 等）
      --list-hosts     只列出目标主机，不执行
  -v|-vv|-vvv          详细输出

示例:
  ./k8s-prep exec -g all -a 'uptime'
  ./k8s-prep exec -l all -a 'uptime'                 # -l 与 -g 等价
  ./k8s-prep exec -g k8s_worker -a 'ss -lntp' -f 30
  ./k8s-prep exec -g 'k8s_master:&bj-test-cpu-master01' -a 'uptime'
  ./k8s-prep exec -g all -m systemd -a 'name=chronyd state=restarted' -b
EOF
}

MODULE="shell"; ARGS=""; FORKS=""
BECOME=false; I_KNOW=false; LIST_ONLY=false; VERBOSE=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    -g|--group|-l|--limit) k8s_target "$1" "${2:-}"; shift 2 ;;
    -a|--args)      ARGS="$2"; shift 2 ;;
    -m|--module)    MODULE="$2"; shift 2 ;;
    -f|--forks)     FORKS="$2"; shift 2 ;;
    -b|--become)    BECOME=true; shift ;;
    --i-know)       I_KNOW=true; shift ;;
    --list-hosts)   LIST_ONLY=true; shift ;;
    -v|-vv|-vvv|-vvvv) VERBOSE="$1"; shift ;;
    -h|--help)      usage; exit 0 ;;
    -*)             die "未知选项：$1" ;;
    *)              [[ -z "$ARGS" ]] && { ARGS="$1"; shift; } || die "多余参数：$1" ;;
  esac
done

[[ -n "$ARGS" ]] || { usage; exit 1; }

# 高危命令护栏：批量误删/误格式化/误重启的代价太大
if [[ "$MODULE" == "shell" || "$MODULE" == "command" ]] && ! $I_KNOW; then
  if printf '%s' "$ARGS" | grep -Eq '(mkfs|wipefs|dd[[:space:]]+if=|rm[[:space:]]+-[a-zA-Z]*[rf]|reboot|shutdown|poweroff|init[[:space:]]+0|>[[:space:]]*/dev/(sd|nvme|vd)|chmod[[:space:]]+-R[[:space:]]+777)'; then
    die "检测到高危命令，拒绝批量执行。
  确认无误请追加 --i-know；涉及磁盘的操作请优先走：./k8s-prep apply datadisk --yes-wipe"
  fi
fi

require_ansible
require_inventory
require_vault
ensure_vault_password
mapfile -t VAULT_ARGS < <(vault_args)

CMD=(ansible -i "$K8SPREP_INVENTORY" "$K8SPREP_TARGET" "${VAULT_ARGS[@]}")
[[ -n "$FORKS" ]]   && CMD+=(--forks "$FORKS")
[[ -n "$VERBOSE" ]] && CMD+=("$VERBOSE")
$BECOME && CMD+=(--become)

if $LIST_ONLY; then
  CMD+=(--list-hosts)
  exec "${CMD[@]}"
fi

CMD+=(-m "$MODULE" -a "$ARGS")
LOG_FILE="${K8SPREP_ROOT}/logs/exec-${K8SPREP_RUN_ID}.log"
info "目标：${K8SPREP_TARGET} | 模块：${MODULE}"
dim "命令：${ARGS}"
dim "日志：${LOG_FILE}"
set +e
"${CMD[@]}" 2>&1 | tee "$LOG_FILE"
RC=${PIPESTATUS[0]}
set -e
[[ $RC -eq 0 ]] || die "批量执行失败（rc=${RC}），日志：${LOG_FILE}"
info "批量执行完成 ✓"
