#!/usr/bin/env bash
# ============================================================================
# 批量从节点收集文件（日志、检查输出、配置快照）。
# 默认落到 reports/fetched/<run_id>/ ，与 backup/ 分开：backup 是「改前的原样」，
# fetched 是「随手收集的现场材料」。
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source ./lib/common.sh

usage() {
  cat <<'EOF'
用法: ./k8s-prep fetch <远端路径> [本地目录] [选项]

  -g, --group TARGET   目标主机（默认 all）：
                         k8s_master / bj-test-node01 / 'bj-test-*' / all
                         'all:!bj-test-ix-node01' / 'k8s_master:&bj-test-cpu-*'
  -b, --become         提权（读 root 专属文件时需要）
  -f, --forks N        并发数
      --flat           所有主机的文件平铺到一个目录（默认按主机名分子目录）
      --list-hosts     只列出目标主机

本地目录默认：reports/fetched/<run_id>/

示例:
  ./k8s-prep fetch /etc/containerd/config.toml -g all -b
  ./k8s-prep fetch /var/log/messages ./reports/logs -g 10.0.0.51
EOF
}

SRC=""; DEST=""; FORKS=""
BECOME=false; FLAT=false; LIST_ONLY=false

while [[ $# -gt 0 ]]; do
  case "$1" in
    -g|--group)     k8s_target "$1" "${2:-}"; shift 2 ;;
    -f|--forks)     FORKS="$2"; shift 2 ;;
    -b|--become)    BECOME=true; shift ;;
    --flat)         FLAT=true; shift ;;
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

[[ -n "$SRC" ]] || { usage; exit 1; }
DEST="${DEST:-${K8SPREP_ROOT}/reports/fetched/${K8SPREP_RUN_ID}}"
mkdir -p "$DEST"

jesc() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'; }
ARGS="{\"src\":\"$(jesc "$SRC")\",\"dest\":\"$(jesc "$(realpath "$DEST")")/\""
$FLAT && ARGS+=",\"flat\":true"
ARGS+="}"

require_ansible
require_inventory
require_vault
ensure_vault_password
mapfile -t VAULT_ARGS < <(vault_args)

CMD=(ansible -i "$K8SPREP_INVENTORY" "$K8SPREP_TARGET" "${VAULT_ARGS[@]}")
[[ -n "$FORKS" ]] && CMD+=(--forks "$FORKS")
$BECOME && CMD+=(--become)

if $LIST_ONLY; then
  CMD+=(--list-hosts)
  exec "${CMD[@]}"
fi

CMD+=(-m fetch -a "$ARGS")
LOG_FILE="${K8SPREP_ROOT}/logs/fetch-${K8SPREP_RUN_ID}.log"
info "收集：${K8SPREP_TARGET}:${SRC}  ->  ${DEST}"
set +e
"${CMD[@]}" 2>&1 | tee "$LOG_FILE"
RC=${PIPESTATUS[0]}
set -e
[[ $RC -eq 0 ]] || die "收集失败（rc=${RC}），日志：${LOG_FILE}"
info "收集完成 ✓  位置：${DEST}"
