#!/usr/bin/env bash
# ============================================================================
# 备份管理。所有 apply 动作在改文件之前，都会把原文件拉到：
#     backup/<服务>/<主机名>/<run_id>/<文件的绝对路径>
# 并在该 run 目录写 MANIFEST.txt（来源主机、原路径、时间、模块）。
# 恢复时按同样结构反向推回，不做任何猜测。
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source ./lib/common.sh

usage() {
  cat <<'EOF'
用法: ./k8s-prep backup <子命令>

  list                     列出已备份的服务、涉及主机数与最近一次 run
  show <服务> [run_id]      列出某服务某次备份的文件清单
  restore <服务> [run_id]   把备份推回原路径（默认只预览，加 --yes 才执行）

  --hosts PATTERN          只恢复部分主机（restore 时可用，如 '10.0.0.5*'）
  --yes                    确认执行 restore

示例:
  ./k8s-prep backup list
  ./k8s-prep backup show time
  ./k8s-prep backup restore time 20261114-093000 --yes
EOF
}

SUB="${1:-list}"
shift || true
HOSTS_PAT=""
CONFIRM=false
if [[ "${1:-}" == "--hosts" ]]; then HOSTS_PAT="$2"; shift 2; fi
while [[ $# -gt 0 ]]; do
  case "$1" in
    --hosts) HOSTS_PAT="$2"; shift 2 ;;
    --yes)   CONFIRM=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) break ;;
  esac
done
SVC="${1:-}"; RUN="${2:-}"

BROOT="$(backup_root)"

case "$SUB" in
  list)
    [[ -d "$BROOT" ]] || { info "还没有任何备份（backup/ 为空）"; exit 0; }
    printf '%-14s %-8s %-20s %-8s %s\n' "服务" "主机数" "最近run" "文件数" "占用"
    printf -- '-%.0s' {1..72}; echo
    for svc_dir in "$BROOT"/*/; do
      [[ -d "$svc_dir" ]] || continue
      svc="$(basename "$svc_dir")"
      hosts=$(find "$svc_dir" -mindepth 1 -maxdepth 1 -type d | wc -l | tr -d ' ')
      run=$(find "$svc_dir" -mindepth 2 -maxdepth 2 -type d -printf '%f\n' 2>/dev/null | sort | tail -1)
      files=$(find "$svc_dir" -type f ! -name MANIFEST.txt | wc -l | tr -d ' ')
      size=$(du -sh "$svc_dir" 2>/dev/null | cut -f1)
      printf '%-14s %-8s %-20s %-8s %s\n' "$svc" "$hosts" "${run:--}" "$files" "$size"
    done
    ;;

  show)
    [[ -n "$SVC" ]] || die "用法：./k8s-prep backup show <服务> [run_id]"
    [[ -d "$BROOT/$SVC" ]] || die "没有 $SVC 的备份（backup/$SVC 不存在）"
    if [[ -z "$RUN" ]]; then
      RUN=$(find "$BROOT/$SVC" -mindepth 2 -maxdepth 2 -type d -printf '%f\n' | sort | tail -1)
    fi
    [[ -n "$RUN" ]] || die "$SVC 下没有任何 run 目录"
    step "$SVC / $RUN"
    find "$BROOT/$SVC" -mindepth 3 -path "*/$RUN/*" -type f ! -name MANIFEST.txt \
      | sed "s#$BROOT/$SVC/##" | sort
    ;;

  restore)
    [[ -n "$SVC" ]] || die "用法：./k8s-prep backup restore <服务> [run_id] [--yes]"
    [[ -d "$BROOT/$SVC" ]] || die "没有 $SVC 的备份"
    if [[ -z "$RUN" ]]; then
      RUN=$(find "$BROOT/$SVC" -mindepth 2 -maxdepth 2 -type d -printf '%f\n' | sort | tail -1)
      warn "未指定 run_id，使用最近一次：$RUN"
    fi
    [[ -d "$BROOT/$SVC" ]] || die "缺少 backup/$SVC"

    PB=".restore-${SVC}-${RUN}.yml"
    python3 - "$BROOT/$SVC" "$RUN" "$HOSTS_PAT" "$PB" <<'PY'
import os, sys, yaml

root, run, pattern, out = sys.argv[1:5]
plays = []
for host in sorted(os.listdir(root)):
    host_dir = os.path.join(root, host)
    run_dir = os.path.join(host_dir, run)
    if not os.path.isdir(run_dir):
        continue
    if pattern:
        import fnmatch
        if not fnmatch.fnmatch(host, pattern):
            continue
    tasks = []
    for dirpath, _dirs, files in os.walk(run_dir):
        for fn in sorted(files):
            if fn == "MANIFEST.txt":
                continue
            local = os.path.join(dirpath, fn)
            remote = "/" + os.path.relpath(local, run_dir).replace(os.sep, "/")
            tasks.append({
                "name": "恢复 %s" % remote,
                "ansible.builtin.copy": {
                    "src": local,
                    "dest": remote,
                    "mode": "preserve",
                    "backup": True,
                },
            })
    if tasks:
        plays.append({
            "name": "恢复 %s 的 %s 备份" % (host, run),
            "hosts": host,
            "gather_facts": False,
            "become": True,
            "tasks": tasks,
        })
if not plays:
    sys.stderr.write("没有可恢复的文件（检查 run_id 与 --hosts 条件）\n")
    sys.exit(1)
with open(out, "w", encoding="utf-8") as fh:
    yaml.safe_dump(plays, fh, allow_unicode=True, sort_keys=False)
print("生成恢复计划：%s（%d 台主机，%d 个文件）" % (
    out, len(plays), sum(len(p["tasks"]) for p in plays)))
PY

    if ! $CONFIRM; then
      warn "以上为预览。确认要覆盖回去请加 --yes 重跑："
      dim "./k8s-prep backup restore ${SVC} ${RUN} --yes"
      rm -f "$PB"
      exit 0
    fi

    require_inventory
    require_vault
    ensure_vault_password
    mapfile -t VAULT_ARGS < <(vault_args)
    warn "即将把 $SVC/$RUN 的备份推回节点原路径，当前内容会被覆盖（节点上会留 .bak）"
    ansible-playbook -i "$K8SPREP_INVENTORY" "${VAULT_ARGS[@]}" "$PB"
    RC=$?
    rm -f "$PB"
    [[ $RC -eq 0 ]] || die "恢复失败（rc=$RC）"
    info "恢复完成 ✓"
    ;;

  -h|--help|help|*) usage ;;
esac
