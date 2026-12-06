#!/usr/bin/env bash
# ============================================================================
# 镜像管理（./kt images，后台依赖 skopeo + kt 加密台账批量分发）：
#   1) 原生能力：支持全部 skopeo 原生命令（inspect / list-tags / login / delete ...）
#   2) 仓库/归档拷贝：./kt images copy（仓库间拷贝、tar 推仓库、仓库导出 tar）
#   3) 批量同步：./kt images sync
#   4) 镜像导入：./kt images load（支持本机导入，也支持 -g 批量分发并导入到指定主机）
#   5) 架构控制：copy 默认多架构（--all），支持 --no-all 切回单架构；load/sync 支持 --all 或 --arch <amd64|arm64|...>
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source ./lib/common.sh

usage() {
  cat <<'EOF'
用法: ./kt images <子命令> [参数]

增强子命令:
  copy <SRC> <DEST> [选项]     镜像拷贝：仓库间拷贝 / tar 推仓库 / 仓库导出 tar
  load <SRC> [选项]            导入镜像到本地或指定远程主机（支持 tar 与 docker:// 源）
  sync [选项] <SRC> <DEST>     批量同步镜像到仓库或本地目录
  raw  <skopeo原生参数...>     显式透传给后台 skopeo

原生透传:
  inspect / list-tags / login / logout / delete / standalone-sign / ...
  未在上方列出的子命令会直接原样透传给后台 skopeo。

常用选项（copy / load / sync 通用）:
  --all                        多架构模式（copy 默认开启；load / sync 需显式指定）
  --arch ARCH                  指定架构，如 amd64 / arm64（可配合 --os，默认 linux；copy 指定时自动关闭默认 --all）
  --os OS                      指定 OS（默认 linux，仅与 --arch 配合生效）
  --insecure                   跳过源和目标 TLS 校验（内网 HTTP / 自签 Harbor）
  --src-creds USER:PASS        源仓库认证
  --dest-creds USER:PASS       目标仓库认证
  --use-vault-creds            从加密台账读取 vault_registry_username/password 作为目标认证

load 专用选项:
  -g, --group TARGET           目标主机（不指定则导入本机；指定则通过台账分发并导入远端）
  -f, --forks N                远程并发数
  --runtime TYPE               目标运行时：auto（默认，优先 containerd）/ containerd / docker
  --namespace NS               containerd 命名空间（默认 k8s.io）
  --remote-dir DIR             远端临时目录（默认 /tmp/kt-images）
  --keep-remote                导入后保留远端临时 tar 文件（默认自动清理）
  --no-extract-arch            远程 load 指定 --arch 时不在控制机预裁剪，直接分发原 tar
  --list-hosts                 仅列出将导入的目标主机
  --dry-run                    演练模式，打印计划不实际执行

copy 专用选项:
  --no-all                     关闭 copy 默认的多架构模式，仅拷贝当前主机单架构
  --format FMT                 导出本地 tar 时的格式：多架构默认 oci，单架构默认 docker
  --                           之后的参数原样追加给后台 skopeo

示例:
  # 1) 不同镜像仓库间拷贝（默认多架构，无需再传 --all）
  ./kt images copy docker://registry.k8s.io/pause:3.10 docker://harbor.local/k8s/pause:3.10 --insecure --use-vault-creds

  # 2) 不同镜像仓库间拷贝（指定 arm64 架构）
  ./kt images copy docker://nginx:1.25 docker://harbor.local/lib/nginx:1.25 --arch arm64 --insecure

  # 3) 本地镜像 tar 推送到镜像仓库
  ./kt images copy ./app.tar docker://harbor.local/proj/app:v1 --insecure --dest-creds admin:Harbor12345

  # 4) 批量 load 镜像 tar 到指定主机（多架构）
  ./kt images load ./k8s-images.tar -g k8s_worker --all

  # 5) 批量 load 镜像 tar 到指定主机（仅导入 arm64 架构）
  ./kt images load ./multi-arch.tar -g 'k8s_worker:&arm-*' --arch arm64

  # 6) 直接从仓库拉指定架构并 load 到目标主机
  ./kt images load docker://harbor.local/proj/app:v1 -g master1 --arch amd64 --insecure

  # 7) 原生 skopeo 命令直接透传
  ./kt images inspect docker://nginx:1.25 --override-arch arm64
EOF
}

# 优先顺序：KT_SKOPEO_BIN 环境变量 > 仓库随包 bin/skopeo > 系统 PATH 中的 skopeo
SKOPEO_BIN=""
resolve_skopeo() {
  if [[ -n "${KT_SKOPEO_BIN:-}" && -x "${KT_SKOPEO_BIN}" ]]; then
    SKOPEO_BIN="${KT_SKOPEO_BIN}"
  elif [[ -x "${KT_ROOT}/bin/skopeo" ]]; then
    SKOPEO_BIN="${KT_ROOT}/bin/skopeo"
  elif command -v skopeo >/dev/null 2>&1; then
    SKOPEO_BIN="$(command -v skopeo)"
  else
    SKOPEO_BIN=""
  fi
}

require_skopeo() {
  resolve_skopeo
  [[ -n "${SKOPEO_BIN}" ]] || die "控制机未找到 skopeo（目标节点不需要安装）。
  任选一种方式解决：
    1) 随包携带（推荐离线环境）：将对应架构的静态 skopeo 放入 ${KT_ROOT}/bin/skopeo 并 chmod +x
    2) 系统安装：sudo apt-get install -y skopeo  或  sudo dnf install -y skopeo"
}

# 当控制机未配置 ~/.config/containers/policy.json 或 /etc/containers/policy.json 时
# （例如离线环境直接放入 bin/skopeo 静态二进制），自动使用随包默认策略，避免报
# "Error loading trust policy: no policy.json file found"。
SKOPEO_POLICY_ARGS=()
resolve_skopeo_policy() {
  SKOPEO_POLICY_ARGS=()
  local arg
  for arg in "$@"; do
    case "$arg" in
      --policy|--policy=*|--insecure-policy)
        return 0
        ;;
    esac
  done

  if [[ -n "${KT_SKOPEO_POLICY:-}" ]]; then
    [[ -f "${KT_SKOPEO_POLICY}" ]] || die "KT_SKOPEO_POLICY 指向的文件不存在：${KT_SKOPEO_POLICY}"
    SKOPEO_POLICY_ARGS=(--policy "${KT_SKOPEO_POLICY}")
    return 0
  fi

  if [[ -f "${HOME:-}/.config/containers/policy.json" || -f "/etc/containers/policy.json" ]]; then
    return 0
  fi

  if [[ -f "${KT_ROOT}/lib/skopeo-policy.json" ]]; then
    SKOPEO_POLICY_ARGS=(--policy "${KT_ROOT}/lib/skopeo-policy.json")
  else
    SKOPEO_POLICY_ARGS=(--insecure-policy)
  fi
}

# 从加密台账读取仓库凭据：优先按目标域名匹配 vault_registry_credentials，其次回退全局 vault_registry_username/password
read_vault_registry_creds() {
  local target_ref="${1:-}"
  require_vault
  require_python
  ensure_vault_password
  local content creds
  content="$(ledger_view)" || die "无法解密台账读取仓库凭据"
  creds="$(python3 - "$target_ref" <<'PY' <<<"$content"
import re, sys, yaml
target = sys.argv[1]
host = re.sub(r'^[a-zA-Z0-9+.-]+://', '', target).split('/')[0]
data = yaml.safe_load(sys.stdin.read()) or {}
reg_map = data.get('vault_registry_credentials') or {}
u = p = ''
if isinstance(reg_map, dict) and reg_map:
    entry = reg_map.get(host) if host in reg_map else (next(iter(reg_map.values())) if len(reg_map) == 1 else {})
    if isinstance(entry, dict):
        u = str(entry.get('username') or '')
        p = str(entry.get('password') or '')
if not u:
    u = str(data.get('vault_registry_username') or '')
    p = str(data.get('vault_registry_password') or '')
if u:
    print(f'{u}:{p}')
PY
)"
  [[ -n "$creds" ]] || die "台账中未找到匹配的仓库凭据（请检查 vault_registry_credentials），请先 ./kt vault edit 填写或改用 --dest-creds"
  printf '%s' "$creds"
}

# 自动补全源/目标的 skopeo 传输前缀：
normalize_ref() {
  local ref="$1" role="$2" fmt="${3:-docker}"
  case "$ref" in
    docker://*|docker-archive:*|oci-archive:*|oci:*|dir:*|docker-daemon:*|containers-storage:*|sif:*)
      printf '%s' "$ref"
      return 0
      ;;
  esac

  if [[ "$role" == "src" ]]; then
    [[ -e "$ref" ]] || die "源路径不存在（若为镜像仓库请加 docker:// 前缀）：$ref"
    if [[ -d "$ref" ]]; then
      if [[ -f "$ref/oci-layout" ]]; then
        printf 'oci:%s' "$ref"
      else
        printf 'dir:%s' "$ref"
      fi
    else
      if tar -tf "$ref" 2>/dev/null | grep -qx 'oci-layout'; then
        printf 'oci-archive:%s' "$ref"
      else
        printf 'docker-archive:%s' "$ref"
      fi
    fi
  else
    if [[ "$fmt" == "oci" ]]; then
      printf 'oci-archive:%s' "$ref"
    else
      printf 'docker-archive:%s' "$ref"
    fi
  fi
}

# ============================================================================
# 子命令：copy
# ============================================================================
cmd_copy() {
  require_skopeo
  local SRC="" DEST="" ARCH="" OS="linux" FORMAT=""
  local FORMAT_SET=false
  local ALL_ARCH=true EXPLICIT_ALL=false NO_ALL=false
  local INSECURE=false USE_VAULT=false DRY_RUN=false
  local SRC_CREDS="" DEST_CREDS="" AUTO_SINGLE_REASON=""
  local -a EXTRA=()

  while [[ $# -gt 0 ]]; do
    case "$1" in
      --all)             ALL_ARCH=true; EXPLICIT_ALL=true; shift ;;
      --no-all)          ALL_ARCH=false; NO_ALL=true; shift ;;
      --arch)            ARCH="$2"; shift 2 ;;
      --os)              OS="$2"; shift 2 ;;
      --format)          FORMAT="$2"; FORMAT_SET=true; shift 2 ;;
      --insecure)        INSECURE=true; shift ;;
      --src-creds)       SRC_CREDS="$2"; shift 2 ;;
      --dest-creds)      DEST_CREDS="$2"; shift 2 ;;
      --use-vault-creds) USE_VAULT=true; shift ;;
      --dry-run)         DRY_RUN=true; shift ;;
      -h|--help)         usage; exit 0 ;;
      --)                shift; EXTRA+=("$@"); break ;;
      -*)                EXTRA+=("$1"); shift ;;
      *)
        if [[ -z "$SRC" ]]; then SRC="$1"
        elif [[ -z "$DEST" ]]; then DEST="$1"
        else EXTRA+=("$1")
        fi
        shift ;;
    esac
  done

  [[ -n "$SRC" && -n "$DEST" ]] || die "用法：./kt images copy <SRC> <DEST> [选项]"
  if $EXPLICIT_ALL && $NO_ALL; then
    die "--all 与 --no-all 不能同时指定"
  fi
  if $EXPLICIT_ALL && [[ -n "$ARCH" ]]; then
    die "--all 与 --arch 不能同时指定"
  fi
  if [[ -n "$ARCH" ]]; then
    ALL_ARCH=false
  fi
  if $ALL_ARCH && ! $EXPLICIT_ALL && ((${#EXTRA[@]} > 0)); then
    local extra_arg
    for extra_arg in "${EXTRA[@]}"; do
      case "$extra_arg" in
        --multi-arch|--multi-arch=*)
          ALL_ARCH=false
          break
          ;;
      esac
    done
  fi
  if $USE_VAULT && [[ -z "$DEST_CREDS" ]]; then
    DEST_CREDS="$(read_vault_registry_creds "$DEST")"
  fi

  if ! $FORMAT_SET; then
    if $ALL_ARCH; then
      FORMAT="oci"
    else
      FORMAT="docker"
    fi
  fi

  local norm_src norm_dest
  norm_src="$(normalize_ref "$SRC" src "$FORMAT")"
  norm_dest="$(normalize_ref "$DEST" dest "$FORMAT")"

  if $ALL_ARCH; then
    case "$norm_dest" in
      docker-archive:*|docker-daemon:*|dir:*)
        if $EXPLICIT_ALL; then
          die "目标传输格式（${norm_dest%%:*}:）不支持多架构 --all；导出多架构本地包请用 --format oci，或指定 --arch / --no-all"
        fi
        ALL_ARCH=false
        AUTO_SINGLE_REASON="${norm_dest%%:*} 不支持多架构，已自动切换为单架构"
        ;;
    esac
  fi

  resolve_skopeo_policy ${EXTRA[@]+"${EXTRA[@]}"}
  local -a CMD=("$SKOPEO_BIN")
  ((${#SKOPEO_POLICY_ARGS[@]} > 0)) && CMD+=("${SKOPEO_POLICY_ARGS[@]}")
  if [[ -n "$ARCH" ]]; then
    CMD+=(--override-os "$OS" --override-arch "$ARCH")
  fi
  CMD+=(copy)
  $ALL_ARCH && CMD+=(--all)
  if $INSECURE; then
    [[ "$norm_src" == docker://* ]]  && CMD+=(--src-tls-verify=false)
    [[ "$norm_dest" == docker://* ]] && CMD+=(--dest-tls-verify=false)
  fi
  [[ -n "$SRC_CREDS" ]]  && CMD+=(--src-creds "$SRC_CREDS")
  [[ -n "$DEST_CREDS" ]] && CMD+=(--dest-creds "$DEST_CREDS")
  ((${#EXTRA[@]} > 0))   && CMD+=("${EXTRA[@]}")
  CMD+=("$norm_src" "$norm_dest")

  prepare_dirs
  local LOG_FILE="${KT_ROOT}/logs/images-copy-${KT_RUN_ID}.log"
  step "images copy"
  dim "  源  ：${norm_src}"
  dim "  目标：${norm_dest}"
  if $ALL_ARCH; then
    dim "  架构：全部架构 (--all)"
  elif [[ -n "$ARCH" ]]; then
    dim "  架构：${OS}/${ARCH}"
  elif [[ -n "$AUTO_SINGLE_REASON" ]]; then
    dim "  架构：当前主机单架构（${AUTO_SINGLE_REASON}）"
  elif $NO_ALL; then
    dim "  架构：当前主机单架构 (--no-all)"
  fi

  if $DRY_RUN; then
    warn "演练模式，未实际执行："
    printf '  %q' "${CMD[@]}"; printf '\n'
    exit 0
  fi

  set +e
  "${CMD[@]}" 2>&1 | tee "$LOG_FILE"
  local RC=${PIPESTATUS[0]}
  set -e
  [[ $RC -eq 0 ]] || die "images copy 失败（rc=${RC}），日志：${LOG_FILE}"
  info "images copy 完成 ✓"
}

# ============================================================================
# 子命令：sync
# ============================================================================
cmd_sync() {
  require_skopeo
  local ARCH="" OS="linux" ALL_ARCH=false INSECURE=false USE_VAULT=false DRY_RUN=false
  local SRC_CREDS="" DEST_CREDS=""
  local -a PASS=()

  while [[ $# -gt 0 ]]; do
    case "$1" in
      --all)             ALL_ARCH=true; shift ;;
      --arch)            ARCH="$2"; shift 2 ;;
      --os)              OS="$2"; shift 2 ;;
      --insecure)        INSECURE=true; shift ;;
      --src-creds)       SRC_CREDS="$2"; shift 2 ;;
      --dest-creds)      DEST_CREDS="$2"; shift 2 ;;
      --use-vault-creds) USE_VAULT=true; shift ;;
      --dry-run)         DRY_RUN=true; shift ;;
      -h|--help)         usage; exit 0 ;;
      --)                shift; PASS+=("$@"); break ;;
      *)                 PASS+=("$1"); shift ;;
    esac
  done

  if $USE_VAULT && [[ -z "$DEST_CREDS" ]]; then
    DEST_CREDS="$(read_vault_registry_creds "$DEST")"
  fi

  resolve_skopeo_policy ${PASS[@]+"${PASS[@]}"}
  local -a CMD=("$SKOPEO_BIN")
  ((${#SKOPEO_POLICY_ARGS[@]} > 0)) && CMD+=("${SKOPEO_POLICY_ARGS[@]}")
  [[ -n "$ARCH" ]] && CMD+=(--override-os "$OS" --override-arch "$ARCH")
  CMD+=(sync)
  $ALL_ARCH && CMD+=(--all)
  $INSECURE && CMD+=(--src-tls-verify=false --dest-tls-verify=false)
  [[ -n "$SRC_CREDS" ]]  && CMD+=(--src-creds "$SRC_CREDS")
  [[ -n "$DEST_CREDS" ]] && CMD+=(--dest-creds "$DEST_CREDS")
  CMD+=("${PASS[@]}")

  if $DRY_RUN; then
    warn "演练模式，未实际执行："
    printf '  %q' "${CMD[@]}"; printf '\n'
    exit 0
  fi

  prepare_dirs
  local LOG_FILE="${KT_ROOT}/logs/images-sync-${KT_RUN_ID}.log"
  step "images sync"
  set +e
  "${CMD[@]}" 2>&1 | tee "$LOG_FILE"
  local RC=${PIPESTATUS[0]}
  set -e
  [[ $RC -eq 0 ]] || die "images sync 失败（rc=${RC}），日志：${LOG_FILE}"
  info "images sync 完成 ✓"
}

# ============================================================================
# 子命令：load（支持本机导入 & 批量分发至指定远程主机导入）
# ============================================================================
cmd_load() {
  local SRC="" ARCH="" OS="linux" RUNTIME="auto" NAMESPACE="k8s.io"
  local REMOTE_DIR="/tmp/kt-images" FORKS=""
  local TARGET_SET=false ALL_ARCH=false INSECURE=false KEEP_REMOTE=false
  local NO_EXTRACT_ARCH=false LIST_ONLY=false DRY_RUN=false
  local SRC_CREDS="" VERBOSE=""

  while [[ $# -gt 0 ]]; do
    case "$1" in
      -g|--group)         k8s_target "$1" "${2:-}"; TARGET_SET=true; shift 2 ;;
      -f|--forks)         FORKS="$2"; shift 2 ;;
      --all)              ALL_ARCH=true; shift ;;
      --arch)             ARCH="$2"; shift 2 ;;
      --os)               OS="$2"; shift 2 ;;
      --runtime)          RUNTIME="$2"; shift 2 ;;
      --namespace)        NAMESPACE="$2"; shift 2 ;;
      --remote-dir)       REMOTE_DIR="$2"; shift 2 ;;
      --keep-remote)      KEEP_REMOTE=true; shift ;;
      --no-extract-arch)  NO_EXTRACT_ARCH=true; shift ;;
      --insecure)         INSECURE=true; shift ;;
      --src-creds)        SRC_CREDS="$2"; shift 2 ;;
      --list-hosts)       LIST_ONLY=true; shift ;;
      --dry-run)          DRY_RUN=true; shift ;;
      -v|-vv|-vvv|-vvvv)  VERBOSE="$1"; shift ;;
      -h|--help)          usage; exit 0 ;;
      -*)                 die "未知选项：$1（./kt images -h 查看帮助）" ;;
      *)
        [[ -z "$SRC" ]] && { SRC="$1"; shift; } || die "多余参数：$1" ;;
    esac
  done

  [[ -n "$SRC" ]] || die "用法：./kt images load <镜像tar或docker://源> [-g 目标主机] [--all | --arch <架构>]"
  if $ALL_ARCH && [[ -n "$ARCH" ]]; then
    die "--all 与 --arch 不能同时指定"
  fi
  case "$RUNTIME" in
    auto|containerd|docker) ;;
    *) die "--runtime 仅支持 auto / containerd / docker（当前：${RUNTIME}）" ;;
  esac

  prepare_dirs

  # ---- 准备待导入的本地 tar 文件 ----
  local TAR_PATH="" CLEANUP_TMP=""
  trap '[[ -n "${CLEANUP_TMP:-}" && -f "${CLEANUP_TMP:-}" ]] && rm -f "${CLEANUP_TMP}"' EXIT

  if [[ "$SRC" == docker://* || "$SRC" == oci:* || "$SRC" == dir:* ]]; then
    require_skopeo
    local safe_name
    safe_name="$(printf '%s' "$SRC" | sed 's#[^A-Za-z0-9._-]#_#g' | cut -c1-80)"
    TAR_PATH="/tmp/kt-images-${KT_RUN_ID}-${safe_name}.tar"
    CLEANUP_TMP="$TAR_PATH"

    resolve_skopeo_policy
    local -a PULL_CMD=("$SKOPEO_BIN")
    ((${#SKOPEO_POLICY_ARGS[@]} > 0)) && PULL_CMD+=("${SKOPEO_POLICY_ARGS[@]}")
    [[ -n "$ARCH" ]] && PULL_CMD+=(--override-os "$OS" --override-arch "$ARCH")
    PULL_CMD+=(copy)
    $ALL_ARCH && PULL_CMD+=(--all)
    $INSECURE && PULL_CMD+=(--src-tls-verify=false)
    [[ -n "$SRC_CREDS" ]] && PULL_CMD+=(--src-creds "$SRC_CREDS")

    local dest_transport="docker-archive:${TAR_PATH}"
    if $ALL_ARCH; then
      dest_transport="oci-archive:${TAR_PATH}"
    fi
    PULL_CMD+=("$SRC" "$dest_transport")

    step "从源拉取镜像归档"
    dim "  源：${SRC} -> ${dest_transport}"
    if ! $DRY_RUN; then
      "${PULL_CMD[@]}" || die "拉取镜像失败"
    fi
  else
    local raw_file="${SRC#docker-archive:}"
    raw_file="${raw_file#oci-archive:}"
    [[ -f "$raw_file" ]] || die "镜像 tar 文件不存在：${raw_file}"
    TAR_PATH="$(realpath "$raw_file")"

    # 若指定了 --arch 且未禁用预裁剪，且控制机可用 skopeo，则先按架构提取为单架构 docker-archive
    resolve_skopeo
    if [[ -n "$ARCH" ]] && ! $NO_EXTRACT_ARCH && [[ -n "${SKOPEO_BIN}" ]]; then
      local norm_src extracted
      norm_src="$(normalize_ref "$TAR_PATH" src)"
      extracted="/tmp/kt-images-${KT_RUN_ID}-${ARCH}-$(basename "$TAR_PATH")"
      CLEANUP_TMP="$extracted"
      step "按架构 ${OS}/${ARCH} 预提取镜像包"
      dim "  ${norm_src} -> docker-archive:${extracted}"
      if ! $DRY_RUN; then
        resolve_skopeo_policy
        "${SKOPEO_BIN}" ${SKOPEO_POLICY_ARGS[@]+"${SKOPEO_POLICY_ARGS[@]}"} --override-os "$OS" --override-arch "$ARCH" copy "$norm_src" "docker-archive:${extracted}" \
          || die "按架构 ${OS}/${ARCH} 提取失败（请确认 tar 中包含该架构，或追加 --no-extract-arch 直接分发原包）"
      fi
      TAR_PATH="$extracted"
    fi
  fi

  # ---- 构造目标节点上执行的导入脚本 ----
  local remote_file="${REMOTE_DIR%/}/$(basename "$TAR_PATH")"
  local load_script
  load_script=$(cat <<EOF
set -e
TAR="${remote_file}"
RT="${RUNTIME}"
NS="${NAMESPACE}"
ALL_ARCH="${ALL_ARCH}"
ARCH="${ARCH}"
OS="${OS}"

if [ "\$RT" = "auto" ]; then
  if command -v ctr >/dev/null 2>&1 && systemctl is-active --quiet containerd 2>/dev/null; then
    RT="containerd"
  elif command -v docker >/dev/null 2>&1 && systemctl is-active --quiet docker 2>/dev/null; then
    RT="docker"
  elif command -v ctr >/dev/null 2>&1; then
    RT="containerd"
  elif command -v docker >/dev/null 2>&1; then
    RT="docker"
  else
    echo "未找到可用的 containerd(ctr) 或 docker" >&2
    exit 1
  fi
fi

echo "runtime=\$RT tar=\$TAR"
if [ "\$RT" = "containerd" ]; then
  if [ "\$ALL_ARCH" = "true" ]; then
    ctr -n "\$NS" images import --all-platforms "\$TAR"
  elif [ -n "\$ARCH" ]; then
    ctr -n "\$NS" images import --platform "\${OS}/\${ARCH}" "\$TAR"
  else
    ctr -n "\$NS" images import "\$TAR"
  fi
else
  if [ "\$ALL_ARCH" = "true" ]; then
    echo "[WARN] docker load 不支持多架构 manifest list，将按宿主机架构尝试导入" >&2
  fi
  docker load -i "\$TAR"
fi
EOF
)

  # ---- 模式 A：本机导入（未指定 -g）----
  if ! $TARGET_SET; then
    step "本机导入镜像"
    dim "  文件：${TAR_PATH}    运行时：${RUNTIME}    namespace：${NAMESPACE}"
    $ALL_ARCH && dim "  架构：全部架构 (--all)"
    [[ -n "$ARCH" ]] && dim "  架构：${OS}/${ARCH}"

    if $DRY_RUN; then
      warn "演练模式，未实际导入"
      exit 0
    fi

    local local_script="${load_script//${remote_file}/${TAR_PATH}}"
    bash -c "$local_script" || die "本机导入镜像失败"
    info "本机镜像导入完成 ✓"
    return 0
  fi

  # ---- 模式 B：批量分发并导入到指定远程主机 ----
  require_ansible
  require_inventory
  require_vault
  ensure_vault_password
  mapfile -t VAULT_ARGS < <(vault_args)

  local -a ANS_BASE=(ansible -i "$KT_INVENTORY" "$KT_TARGET" "${VAULT_ARGS[@]}")
  [[ -n "$FORKS" ]]   && ANS_BASE+=(--forks "$FORKS")
  [[ -n "$VERBOSE" ]] && ANS_BASE+=("$VERBOSE")

  if $LIST_ONLY; then
    exec "${ANS_BASE[@]}" --list-hosts
  fi

  local LOG_FILE="${KT_ROOT}/logs/images-load-${KT_RUN_ID}.log"
  step "分发并导入镜像到远程主机"
  dim "  目标主机：${KT_TARGET}"
  dim "  本地镜像：${TAR_PATH}"
  dim "  远端路径：${remote_file}"
  dim "  运行时  ：${RUNTIME}（containerd namespace=${NAMESPACE}）"
  $ALL_ARCH && dim "  架构    ：全部架构 (--all)"
  [[ -n "$ARCH" ]] && dim "  架构    ：${OS}/${ARCH}"
  dim "  日志    ：${LOG_FILE}"

  if $DRY_RUN; then
    warn "演练模式：将按以下步骤在 ${KT_TARGET} 执行（未实际落盘）："
    echo "  1) 创建远端目录 ${REMOTE_DIR}"
    echo "  2) 分发 ${TAR_PATH} -> ${KT_TARGET}:${remote_file}"
    echo "  3) 在目标主机执行导入（runtime=${RUNTIME}）"
    $KEEP_REMOTE || echo "  4) 清理远端临时文件 ${remote_file}"
    exit 0
  fi

  step "[1/3] 准备远端临时目录 ${REMOTE_DIR}"
  "${ANS_BASE[@]}" --become -m file -a "path=$(kv_quote "$REMOTE_DIR") state=directory mode=0755" \
    2>&1 | tee "$LOG_FILE" || die "创建远端目录失败，日志：${LOG_FILE}"

  step "[2/3] 分发镜像 tar 到 ${KT_TARGET}"
  kv_reset
  kv_add src "$TAR_PATH"
  kv_add dest "$remote_file"
  kv_add mode "0644"
  set +e
  "${ANS_BASE[@]}" --become -m copy -a "$K8S_KV" 2>&1 | tee -a "$LOG_FILE"
  local RC=${PIPESTATUS[0]}
  set -e
  [[ $RC -eq 0 ]] || die "分发镜像 tar 失败（rc=${RC}），日志：${LOG_FILE}"

  step "[3/3] 在目标主机导入镜像"
  local cleanup_cmd=""
  if ! $KEEP_REMOTE; then
    cleanup_cmd="rm -f $(kv_quote "$remote_file")"
  fi
  local full_remote_cmd="${load_script}
${cleanup_cmd}"

  set +e
  "${ANS_BASE[@]}" --become -m shell -a "$full_remote_cmd" 2>&1 | tee -a "$LOG_FILE"
  RC=${PIPESTATUS[0]}
  set -e
  [[ $RC -eq 0 ]] || die "远端导入镜像失败（rc=${RC}），日志：${LOG_FILE}"

  info "远程镜像导入完成 ✓（日志：${LOG_FILE}）"
}

# ============================================================================
# 子命令分发
# ============================================================================
SUB="${1:-help}"
case "$SUB" in
  -h|--help|help)
    usage
    exit 0
    ;;
  copy)
    shift
    cmd_copy "$@"
    ;;
  sync)
    shift
    cmd_sync "$@"
    ;;
  load)
    shift
    cmd_load "$@"
    ;;
  raw)
    shift
    require_skopeo
    resolve_skopeo_policy "$@"
    exec "${SKOPEO_BIN}" ${SKOPEO_POLICY_ARGS[@]+"${SKOPEO_POLICY_ARGS[@]}"} "$@"
    ;;
  *)
    require_skopeo
    resolve_skopeo_policy "$@"
    exec "${SKOPEO_BIN}" ${SKOPEO_POLICY_ARGS[@]+"${SKOPEO_POLICY_ARGS[@]}"} "$@"
    ;;
esac
