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

  -g, --group TARGET   目标主机（默认 all）：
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
  ./k8s-prep exec -g k8s_worker -a 'ss -lntp' -f 30
  ./k8s-prep exec -g 'k8s_master:&bj-test-cpu-master01' -a 'uptime'
  ./k8s-prep exec -g all -m systemd -a 'name=chronyd state=restarted' -b

拷贝 / 收集文件（exec 只负责跑命令；传文件用 cp / fetch，别用 -m copy 手拼参数）:
  ./k8s-prep cp ./local.conf /etc/foo.conf -g k8s_master -b
        分发：控制机的 ./local.conf 覆盖到节点 /etc/foo.conf
        写 /etc 这类目录要 -b（提权）；加 --backup 会先在远端留 .bak
  ./k8s-prep cp ./local.conf /tmp/x.conf -g all -m 0644 -o root
        可指定远端权限（-m）与属主（-o）；源路径是目录时结尾要带 /
  ./k8s-prep cp ./conf/ /etc/app/ -g all -b
        目录递归分发（ansible copy 的目录语义）
  ./k8s-prep fetch /etc/containerd/config.toml -g all -b
        收集：默认落到 reports/fetched/<run_id>/<主机名>/，与 backup/ 分开
  ./k8s-prep fetch /var/log/messages ./reports/logs -g bj-test-node01
        可指定本地目录；加 --flat 让所有主机的文件平铺到一层
  三者区别：
    cp/fetch  只传文件，不留控制机侧备份，适合临时取材料/铺小文件
    apply     改配置的正规路径，改前自动把原样文件备份进 backup/<服务>/<主机>/<run_id>/
EOF
}

MODULE="shell"; ARGS=""; FORKS=""
BECOME=false; I_KNOW=false; LIST_ONLY=false; VERBOSE=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    -g|--group)     k8s_target "$1" "${2:-}"; shift 2 ;;
    -a|--args)      ARGS="$2"; shift 2 ;;
    -m|--module)    MODULE="$2"; shift 2 ;;
    -f|--forks)     FORKS="$2"; shift 2 ;;
    -b|--become)    BECOME=true; shift ;;
    --i-know)       I_KNOW=true; shift ;;
    --list-hosts)   LIST_ONLY=true; shift ;;
    -v|-vv|-vvv|-vvvv) VERBOSE="$1"; shift ;;
    -h|--help)      usage; exit 0 ;;
    -l|--limit)     die "-l 已取消，目标主机统一用 -g：
    你写的  -l ${2:-TARGET}
    改成    -g ${2:-TARGET}" ;;
    -*)             die "未知选项：$1（-h 查看帮助）" ;;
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
