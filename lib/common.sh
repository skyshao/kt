#!/usr/bin/env bash
# ============================================================================
# 公共函数库：被 k8s-prep 主入口 source。
# 设计要点：
#   1) Vault 口令一次输入、只存在进程内存，通过可执行 client 传给 ansible，不落盘；
#   2) 每次执行生成一个 run_id，贯穿日志 / 报告 / backup 目录，便于事后对账。
# ============================================================================

K8SPREP_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export K8SPREP_ROOT

K8SPREP_INVENTORY="${K8SPREP_INVENTORY:-${K8SPREP_ROOT}/inventory/hosts.yml}"
K8SPREP_VAULT_FILE="${K8SPREP_ROOT}/group_vars/all_vault.yml"
K8SPREP_VAULT_CLIENT="${K8SPREP_ROOT}/vault-pass-client.sh"
K8SPREP_REGISTRY="${K8SPREP_ROOT}/lib/registry.py"

# 每次执行一个 run_id：日志、报告、backup 目录共用，便于把「这次改了什么、备份在哪」对上
K8SPREP_RUN_ID="${K8SPREP_RUN_ID:-$(date +%Y%m%d-%H%M%S)}"
export K8SPREP_RUN_ID

if [[ -t 1 ]]; then
  C_RED=$'\033[31m'; C_YEL=$'\033[33m'; C_GRN=$'\033[32m'
  C_BLU=$'\033[36m'; C_DIM=$'\033[2m'; C_OFF=$'\033[0m'
else
  C_RED=""; C_YEL=""; C_GRN=""; C_BLU=""; C_DIM=""; C_OFF=""
fi

die()  { printf '%s[ERROR]%s %b\n' "$C_RED" "$C_OFF" "$*" >&2; exit 1; }
warn() { printf '%s[WARN ]%s %b\n' "$C_YEL" "$C_OFF" "$*" >&2; }
info() { printf '%s[INFO ]%s %b\n' "$C_GRN" "$C_OFF" "$*"; }
step() { printf '%s==>%s %b\n' "$C_BLU" "$C_OFF" "$*"; }
dim()  { printf '%s%b%s\n' "$C_DIM" "$*" "$C_OFF"; }

# ---------------------------------------------------------------- 依赖与目录
require_python() {
  command -v python3 >/dev/null 2>&1 || \
    die "未找到 python3，模块注册表解析需要它"
}

require_ansible() {
  command -v ansible-playbook >/dev/null 2>&1 || \
    die "未找到 ansible-playbook。请先安装 ansible-core，见 README「控制机准备」"
  require_python
}

prepare_dirs() {
  mkdir -p "${K8SPREP_ROOT}/logs" \
           "${K8SPREP_ROOT}/reports" \
           "${K8SPREP_ROOT}/backup" \
           "${K8SPREP_ROOT}/.facts"
}

# ---------------------------------------------------------------- 配置校验
require_inventory() {
  [[ -f "${K8SPREP_INVENTORY}" ]] || die \
    "缺少主机清单：${K8SPREP_INVENTORY}
  执行：cp inventory/hosts.yml.example inventory/hosts.yml 后按现场填写 IP / 分组 / 数据盘"
}

require_vault() {
  [[ -f "${K8SPREP_VAULT_FILE}" ]] || die \
    "缺少加密登录台账：${K8SPREP_VAULT_FILE}
  执行：./k8s-prep init   （或 ./k8s-prep vault init）"
  head -n 1 "${K8SPREP_VAULT_FILE}" | grep -q '^\$ANSIBLE_VAULT' || die \
    "登录台账 ${K8SPREP_VAULT_FILE} 是明文！先执行：./k8s-prep vault encrypt"
  chmod 700 "${K8SPREP_VAULT_CLIENT}" 2>/dev/null || true
}

# ---------------------------------------------------------------- Vault 口令
# 优先级：环境变量 > K8SPREP_VAULT_PASS_FILE > ./.vault_pass > 交互询问一次
ensure_vault_password() {
  [[ -n "${K8SPREP_VAULT_PASSWORD:-}" ]] && return 0
  if [[ -n "${K8SPREP_VAULT_PASS_FILE:-}" && -f "${K8SPREP_VAULT_PASS_FILE}" ]]; then
    K8SPREP_VAULT_PASSWORD="$(<"${K8SPREP_VAULT_PASS_FILE}")"
    export K8SPREP_VAULT_PASSWORD
    return 0
  fi
  if [[ -f "${K8SPREP_ROOT}/.vault_pass" ]]; then
    K8SPREP_VAULT_PASSWORD="$(<"${K8SPREP_ROOT}/.vault_pass")"
    export K8SPREP_VAULT_PASSWORD
    return 0
  fi
  local p
  read -r -s -p "Vault 口令（仅存本进程内存，不落盘）: " p
  printf '\n'
  [[ -n "$p" ]] || die "Vault 口令不能为空"
  K8SPREP_VAULT_PASSWORD="$p"
  export K8SPREP_VAULT_PASSWORD
}

# 输出 ansible 命令行参数，每行一个 token，供 mapfile 读取
vault_args() {
  if [[ -n "${K8SPREP_VAULT_PASSWORD:-}" ]]; then
    # 口令在内存里，用可执行 client 转发，不落盘
    printf '%s\n' '--vault-password-file' "${K8SPREP_VAULT_CLIENT}"
  elif [[ -n "${K8SPREP_VAULT_PASS_FILE:-}" && -f "${K8SPREP_VAULT_PASS_FILE}" ]]; then
    printf '%s\n' '--vault-password-file' "${K8SPREP_VAULT_PASS_FILE}"
  elif [[ -f "${K8SPREP_ROOT}/.vault_pass" ]]; then
    printf '%s\n' '--vault-password-file' "${K8SPREP_ROOT}/.vault_pass"
  fi
}

# ---------------------------------------------------------------- 模块注册表
reg() { python3 "${K8SPREP_REGISTRY}" "$@"; }

all_modules()      { reg names; }
default_modules()  { reg names --default-only; }
module_exists()    { reg has "$1"; }
module_can_apply() { reg supports-apply "$1"; }

# 把 "a,b,c" 或 "a b c" 规范成逗号串，并逐个校验存在性
normalize_modules() {
  local raw="$1" out=() m
  raw="${raw//,/ }"
  for m in $raw; do
    module_exists "$m" || die "未知模块：${m}（用 ./k8s-prep list 查看）"
    out+=("$m")
  done
  ( IFS=,; printf '%s' "${out[*]}" )
}

# ---------------------------------------------------------------- 备份
backup_root()      { printf '%s/backup' "${K8SPREP_ROOT}"; }
service_backup_dir() { printf '%s/%s' "$(backup_root)" "$1"; }
