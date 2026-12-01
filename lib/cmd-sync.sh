#!/usr/bin/env bash
# ============================================================================
# 批量目录同步（./kt sync）：
#   将其他服务器（集群内主机或外部服务器）或本机的目录同步至所有目标服务器。
#   不打通节点间 SSH 互信，由控制机中转拉取并并发分发；
#   针对模型权重等大文件提供：SSH 保活、rsync 断点续传、磁盘空间预检、
#   低并发限速、自动重试与 --bg 后台持久运行。
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source ./lib/common.sh

usage() {
  cat <<'EOF'
用法: ./kt sync <源主机>:<源目录> [目标目录] [参数]
      ./kt sync <本地目录> [目标目录] [参数]

说明:
  - 省略 [目标目录] 时，默认同步到所有目标机的相同路径。
  - 默认自动提权（与 kt 台账一致：非 root 账号自动 sudo，root 直接执行）；无需手写 -b。
  - 若源主机在 inventory 中，默认自动从目标列表中排除源主机（避免自同步）。
  - 针对大模型权重等大文件：默认走 rsync（断点续传、不压缩）、SSH 心跳保活、
    默认并发 3、自动重试 3 次，并在传输前做磁盘空间预检。

常用参数:
  -g, --group TARGET       目标主机/组（默认 all；支持 'k8s_worker' / 'all:!node2'）
  -f, --forks N            目标机并发分发数（默认 3，大文件建议 2~5）
      --temp-dir DIR       控制机中转目录（默认 /tmp/kt-sync-<run_id>；传大模型请指定大盘）
      --keep-temp          同步完成后保留控制机中转目录（便于中断重跑或扩容节点复用）
      --bwlimit RATE       单连接限速，如 200M / 50000（单位同 rsync --bwlimit）
      --retries N          失败自动重试次数（默认 3，配合断点续传抗网络抖动）
      --delete             镜像模式：删除目标目录中源目录不存在的文件（默认关闭）
      --exclude PATTERN    排除文件/目录（可多次指定，如 --exclude '*.log'）
      --backup             覆盖前在目标机保留备份目录（<目标目录>.bak.<run_id>）
      --compress           启用传输压缩（默认关闭；文本/小文件多时可开启，模型权重建议关闭）
      --owner USER[:GRP]   同步后统一设置目标目录属主
      --mode MODE          同步后统一设置目标目录权限
      --engine TYPE        传输引擎：auto（默认，优先 rsync，缺失自动降级 tar）/ rsync / tar
      --no-become          禁用自动 sudo 提权（-b 保留为兼容参数，默认已自动提权）
      --include-src        目标列表中保留源主机（默认自动排除）
      --no-space-check     跳过传输前磁盘空间预检
      --bg                 前台完成口令输入后转入后台运行（关终端不中断，日志见 logs/）
      --dry-run            演练模式：打印同步计划，不实际传输
      --list-hosts         仅列出将同步的目标主机

外部源主机参数（仅源主机不在 inventory 中时需要）:
      --src-user USER      外部源主机登录用户（也可直接写 user@ip:/path）
      --src-port PORT      外部源主机 SSH 端口（默认 22）
      --src-key FILE       外部源主机 SSH 私钥文件
      --src-pass PASS      外部源主机登录密码（也可不传，运行前安全交互输入）

示例:
  # 1) 把 master1 上的目录同步到所有其他节点（默认同路径、自动提权、自动排除 master1）
  ./kt sync master1:/data/models/qwen-72b

  # 2) 大模型权重推荐用法：指定大盘中转 + 限速 + 后台运行
  ./kt sync master1:/data/models/qwen-72b --temp-dir /data/kt-cache -f 3 --bwlimit 200M --bg

  # 3) 从外部服务器同步到指定分组（不同目标路径）
  ./kt sync ubuntu@192.168.136.200:/data/pkgs /opt/pkgs -g k8s_worker --temp-dir /data/kt-cache

  # 4) 镜像同步配置目录（删除多余文件、排除日志、改前备份）
  ./kt sync master1:/etc/app /etc/app --delete --backup --exclude '*.log'

  # 5) 直接将控制机本机目录分发同步到所有节点（跳过中转阶段）
  ./kt sync /data/models/qwen-72b -g all -f 3 --bwlimit 200M
EOF
}

SRC=""
DEST=""
ENGINE="auto"
FORKS="3"
RETRIES="3"
BWLIMIT=""
TEMP_DIR=""
KEEP_TEMP=false
DELETE=false
BACKUP=false
COMPRESS=false
NO_BECOME=false
INCLUDE_SRC=false
NO_SPACE_CHECK=false
BG=false
DRY_RUN=false
LIST_ONLY=false
OWNER=""
MODE=""
SRC_USER=""
SRC_PORT=""
SRC_KEY=""
SRC_PASS=""
EXCLUDES=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    -g|--group)       k8s_target "$1" "${2:-}"; shift 2 ;;
    -f|--forks)       FORKS="${2:-}"; shift 2 ;;
    --engine)         ENGINE="${2:-}"; shift 2 ;;
    --retries)        RETRIES="${2:-}"; shift 2 ;;
    --bwlimit)        BWLIMIT="${2:-}"; shift 2 ;;
    --temp-dir)       TEMP_DIR="${2:-}"; shift 2 ;;
    --keep-temp)      KEEP_TEMP=true; shift ;;
    --delete)         DELETE=true; shift ;;
    --backup)         BACKUP=true; shift ;;
    --compress)       COMPRESS=true; shift ;;
    --exclude)        [[ -n "${2:-}" ]] || die "--exclude 需要指定匹配模式"; EXCLUDES+=("$2"); shift 2 ;;
    --owner)          OWNER="${2:-}"; shift 2 ;;
    --mode)           MODE="${2:-}"; shift 2 ;;
    -b|--become)      NO_BECOME=false; shift ;;
    --no-become)      NO_BECOME=true; shift ;;
    --include-src)    INCLUDE_SRC=true; shift ;;
    --no-space-check) NO_SPACE_CHECK=true; shift ;;
    --bg)             BG=true; shift ;;
    --dry-run)        DRY_RUN=true; shift ;;
    --list-hosts)     LIST_ONLY=true; shift ;;
    --src-user)       SRC_USER="${2:-}"; shift 2 ;;
    --src-port)       SRC_PORT="${2:-}"; shift 2 ;;
    --src-key)        SRC_KEY="${2:-}"; shift 2 ;;
    --src-pass)       SRC_PASS="${2:-}"; shift 2 ;;
    -h|--help)        usage; exit 0 ;;
    -l|--limit)       die "-l 已取消，目标主机统一用 -g：
    你写的  -l ${2:-TARGET}
    改成    -g ${2:-TARGET}" ;;
    -*)               die "未知选项：$1（./kt sync -h 查看帮助）" ;;
    *)
      if   [[ -z "$SRC"  ]]; then SRC="$1"
      elif [[ -z "$DEST" ]]; then DEST="$1"
      else die "多余参数：$1"
      fi
      shift ;;
  esac
done

[[ -n "$SRC" ]] || { usage; exit 1; }
[[ "$ENGINE" =~ ^(auto|rsync|tar)$ ]] || die "--engine 仅支持 auto / rsync / tar，当前：$ENGINE"
[[ "$FORKS" =~ ^[1-9][0-9]*$ ]] || die "--forks 必须是正整数，当前：$FORKS"
[[ "$RETRIES" =~ ^[0-9]+$ ]] || die "--retries 必须是非负整数，当前：$RETRIES"

require_ansible
require_inventory
require_vault
prepare_dirs
ensure_vault_password

# 判断是否为外部源主机且未提供私钥/密码：在前台安全询问一次（避免 --bg 后台卡住）
if [[ "$SRC" == *:* && ! -e "$SRC" && -z "$SRC_KEY" && -z "$SRC_PASS" && -z "${KT_SYNC_SRC_PASS:-}" ]]; then
  _src_host_spec="${SRC%%:*}"
  _src_host_only="${_src_host_spec#*@}"
  # 若用户显式指定了 user@ip 或 --src-user，或者主机不在 inventory 中，才询问外部源机密码
  _in_inv="$(ansible-inventory -i "$KT_INVENTORY" --list 2>/dev/null | python3 -c '
import json, sys
h = sys.argv[1]
d = json.load(sys.stdin)
hv = d.get("_meta", {}).get("hostvars", {}) or {}
if h in hv or any(isinstance(v, dict) and str(v.get("ansible_host", "")) == h for v in hv.values()):
    print("yes")
' "$_src_host_only" 2>/dev/null || true)"
  if [[ "$_in_inv" != "yes" || -n "$SRC_USER" ]]; then
    if ! $LIST_ONLY && ! $DRY_RUN; then
      read -r -s -p "外部源主机 (${_src_host_spec}) 登录密码（直接回车表示走免密/ssh-agent）: " _p
      printf '\n'
      SRC_PASS="$_p"
    fi
  fi
fi

if [[ -n "$SRC_PASS" ]]; then
  export KT_SYNC_SRC_PASS="$SRC_PASS"
fi

RUNNER_ARGS=(
  python3 "${KT_ROOT}/lib/sync_runner.py"
  --inventory "$KT_INVENTORY"
  --vault-file "$KT_VAULT_FILE"
  --vault-client "$KT_VAULT_CLIENT"
  --target "$KT_TARGET"
  --src "$SRC"
  --engine "$ENGINE"
  --forks "$FORKS"
  --retries "$RETRIES"
  --run-id "$KT_RUN_ID"
)
[[ -n "$DEST" ]]      && RUNNER_ARGS+=(--dest "$DEST")
[[ -n "$BWLIMIT" ]]   && RUNNER_ARGS+=(--bwlimit "$BWLIMIT")
[[ -n "$TEMP_DIR" ]]  && RUNNER_ARGS+=(--temp-dir "$TEMP_DIR")
[[ -n "$OWNER" ]]     && RUNNER_ARGS+=(--owner "$OWNER")
[[ -n "$MODE" ]]      && RUNNER_ARGS+=(--mode "$MODE")
[[ -n "$SRC_USER" ]]  && RUNNER_ARGS+=(--src-user "$SRC_USER")
[[ -n "$SRC_PORT" ]]  && RUNNER_ARGS+=(--src-port "$SRC_PORT")
[[ -n "$SRC_KEY" ]]   && RUNNER_ARGS+=(--src-key "$SRC_KEY")
$KEEP_TEMP      && RUNNER_ARGS+=(--keep-temp)
$DELETE         && RUNNER_ARGS+=(--delete)
$BACKUP         && RUNNER_ARGS+=(--backup)
$COMPRESS       && RUNNER_ARGS+=(--compress)
$NO_BECOME      && RUNNER_ARGS+=(--no-become)
$INCLUDE_SRC    && RUNNER_ARGS+=(--include-src)
$NO_SPACE_CHECK && RUNNER_ARGS+=(--no-space-check)
$DRY_RUN        && RUNNER_ARGS+=(--dry-run)
$LIST_ONLY      && RUNNER_ARGS+=(--list-hosts)
for pat in "${EXCLUDES[@]}"; do
  RUNNER_ARGS+=(--exclude "$pat")
done

if $LIST_ONLY || $DRY_RUN; then
  exec "${RUNNER_ARGS[@]}"
fi

LOG_FILE="${KT_ROOT}/logs/sync-${KT_RUN_ID}.log"

if $BG; then
  nohup "${RUNNER_ARGS[@]}" >"$LOG_FILE" 2>&1 </dev/null &
  BG_PID=$!
  info "已转入后台运行（PID: ${BG_PID}），关闭终端不会中断"
  info "查看实时进度：tail -f ${LOG_FILE}"
  info "中止后台任务：kill ${BG_PID}"
  exit 0
fi

set +e
"${RUNNER_ARGS[@]}" 2>&1 | tee "$LOG_FILE"
RC=${PIPESTATUS[0]}
set -e
[[ $RC -eq 0 ]] || die "同步未全部成功（rc=${RC}），完整日志：${LOG_FILE}"
info "完整日志：${LOG_FILE}"
