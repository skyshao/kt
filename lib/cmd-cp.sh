#!/usr/bin/env bash
# ============================================================================
# 批量分发文件到节点（check 场景是「拷检查脚本」，apply 场景是「拷介质」）。
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source ./lib/common.sh

usage() {
  cat <<'EOF'
用法: ./k8s-prep cp <本地路径> <远端路径> [选项]

  -g, --group TARGET   目标主机（默认 all）：
                         k8s_master / bj-test-node01 / 'bj-test-*' / all
                         'all:!bj-test-ix-node01' / 'k8s_master:&bj-test-cpu-*'
  -m, --mode MODE      远端权限，如 0644 / 0755
  -o, --owner USER     远端属主
  -b, --become         提权（写 /etc 等目录时需要）
      --backup         覆盖前在远端留 .bak（控制机侧备份请用 apply）
  -f, --forks N        并发数
      --list-hosts     只列出目标主机

示例:
  ./k8s-prep cp ./files/probe.sh /tmp/probe.sh -m 0755
  ./k8s-prep cp ./conf/chrony.conf /etc/chrony.conf -b --backup -g all
EOF
}

SRC=""; DEST=""; MODE=""; OWNER=""; FORKS=""
BECOME=false; REMOTE_BACKUP=false; LIST_ONLY=false

while [[ $# -gt 0 ]]; do
  case "$1" in
    -g|--group)     k8s_target "$1" "${2:-}"; shift 2 ;;
    -m|--mode)      MODE="$2"; shift 2 ;;
    -o|--owner)     OWNER="$2"; shift 2 ;;
    -f|--forks)     FORKS="$2"; shift 2 ;;
    -b|--become)    BECOME=true; shift ;;
    --backup)       REMOTE_BACKUP=true; shift ;;
    --list-hosts)   LIST_ONLY=true; shift ;;
    -h|--help)      usage; exit 0 ;;
    -l|--limit)     die "-l 已取消，目标主机统一用 -g：
    你写的  -l ${2:-TARGET}
    改成    -g ${2:-TARGET}" ;;
    -*)             die "未知选项：$1（-h 查看帮助）" ;;
    *)
      if   [[ -z "$SRC"  ]]; then SRC="$1"
      elif [[ -z "$DEST" ]]; then DEST="$1"
      else die "多余参数：$1"
      fi
      shift ;;
  esac
done

[[ -n "$SRC" && -n "$DEST" ]] || { usage; exit 1; }
[[ -e "$SRC" ]] || die "本地路径不存在：$SRC"

# ansible 的 -a 只吃 k=v，不能传 JSON —— 传 JSON 会报
#   this task 'copy' has extra params, which is only allowed in the following modules
# （那几个模块都是自由格式的 command/shell/raw）。所以这里按 k=v 拼。
kv_reset
kv_add src  "$(realpath "$SRC")"
kv_add dest "$DEST"
kv_add mode "$MODE"
kv_add owner "$OWNER"
$REMOTE_BACKUP && kv_add backup yes
ARGS="$K8S_KV"

require_ansible
require_inventory
require_vault
ensure_vault_password
mapfile -t VAULT_ARGS < <(vault_args)

CMD=(ansible -i "$K8SPREP_INVENTORY" "$K8SPREP_TARGET" "${VAULT_ARGS[@]}")
[[ -n "$FORKS"  ]] && CMD+=(--forks "$FORKS")
$BECOME && CMD+=(--become)

if $LIST_ONLY; then
  CMD+=(--list-hosts)
  exec "${CMD[@]}"
fi

CMD+=(-m copy -a "$ARGS")
LOG_FILE="${K8SPREP_ROOT}/logs/cp-${K8SPREP_RUN_ID}.log"
info "分发：${SRC}  ->  ${K8SPREP_TARGET}:${DEST}"
set +e
"${CMD[@]}" 2>&1 | tee "$LOG_FILE"
RC=${PIPESTATUS[0]}
set -e
[[ $RC -eq 0 ]] || die "分发失败（rc=${RC}），日志：${LOG_FILE}"
info "分发完成 ✓"
