#!/usr/bin/env bash
# ============================================================================
# 公共函数库：被 k8s-prep 主入口 source。
# 设计要点：
#   1) Vault 口令一次输入、只存在进程内存，通过可执行 client 传给 ansible，不落盘；
#   2) 每次执行生成一个 run_id，贯穿日志 / 报告 / backup 目录，便于事后对账。
# ============================================================================

K8SPREP_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export K8SPREP_ROOT

# 版本与提交号：现场排查第一件事是确认「跑的是哪份代码」。
# 之前踩过：控制机上的工作区停在旧提交，报的是早已修掉的错误，双方对着不同代码讨论。
K8SPREP_VERSION="0.1.2"
K8SPREP_REV=""
k8s_prep_rev() {
  if [[ -z "${K8SPREP_REV}" ]]; then
    K8SPREP_REV="$(git -C "${K8SPREP_ROOT}" rev-parse --short HEAD 2>/dev/null || true)"
    [[ -n "${K8SPREP_REV}" ]] || K8SPREP_REV="no-git"
    if [[ -n "$(git -C "${K8SPREP_ROOT}" status --porcelain 2>/dev/null | head -n 1)" ]]; then
      K8SPREP_REV="${K8SPREP_REV}+dirty"
    fi
  fi
  printf '%s' "${K8SPREP_REV}"
}

k8s_prep_banner() {
  dim "k8s-prep v${K8SPREP_VERSION} (rev $(k8s_prep_rev))"
}

K8SPREP_INVENTORY="${K8SPREP_INVENTORY:-${K8SPREP_ROOT}/inventory/hosts.yml}"
# 加密台账放在 group_vars/all/ 目录里，与 all.yml 合并加载。
# 不能叫 group_vars/all_vault.yml：Ansible 只按「组名」匹配 group_vars/<组名>.yml，
# all_vault 不是组名，那个文件会被完全忽略（表现为 vault_default_password is undefined）。
K8SPREP_GROUPVARS="${K8SPREP_ROOT}/group_vars/all"
K8SPREP_VAULT_FILE="${K8SPREP_GROUPVARS}/vault.yml"
K8SPREP_VAULT_EXAMPLE="${K8SPREP_GROUPVARS}/vault.yml.example"
K8SPREP_VAULT_CLIENT="${K8SPREP_ROOT}/vault-pass-client.sh"
K8SPREP_REGISTRY="${K8SPREP_ROOT}/lib/registry.py"
K8SPREP_SUMMARY="${K8SPREP_ROOT}/lib/summary.py"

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

# ---------------------------------------------------------------- 版本探测
_ver_ge() { [[ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | tail -n 1)" == "$1" ]]; }

K8SPREP_ANSIBLE_PY=""

# 找到「能 import ansible 的那个 python」。
# 为什么不能直接用 python3：现场常见 pipx 安装、pip --user 装到别的版本、
# /usr/local/bin/python3 抢在 /usr/bin/python3 前面——此时 python3 里 import ansible
# 会失败，但 ansible-playbook 本身跑得好好的（它有正确的 shebang）。
ansible_python() {
  if [[ -n "${K8SPREP_ANSIBLE_PY}" ]]; then
    printf '%s' "${K8SPREP_ANSIBLE_PY}"
    return 0
  fi
  local exe shebang interp c
  exe="$(command -v ansible-playbook 2>/dev/null || true)"
  if [[ -n "${exe}" ]]; then
    shebang="$(head -n 1 "${exe}" 2>/dev/null | tr -d '\r')"
    if [[ "${shebang}" == '#!'* ]]; then
      interp="${shebang#\#!}"
      case "${interp}" in
        *"/env "*) interp="${interp##*/env }" ;;
      esac
      interp="${interp%% *}"
      for c in "${interp}" python3 python; do
        [[ -n "${c}" ]] || continue
        command -v "${c}" >/dev/null 2>&1 || continue
        if "${c}" -c 'import ansible' >/dev/null 2>&1; then
          K8SPREP_ANSIBLE_PY="${c}"
          printf '%s' "${c}"
          return 0
        fi
      done
    fi
  fi
  return 1
}

ansible_core_version() {
  ansible-playbook --version 2>/dev/null \
    | sed -n 's/.*\[core \([0-9][0-9.]*\)\].*/\1/p' | head -n 1
}


prepare_dirs() {
  mkdir -p "${K8SPREP_ROOT}/logs" \
           "${K8SPREP_ROOT}/reports" \
           "${K8SPREP_ROOT}/backup" \
           "${K8SPREP_ROOT}/.facts"
}

# ---------------------------------------------------------------- 布局自愈
# v1.0.x 及更早把参数放在 group_vars/all.yml、台账放在 group_vars/all_vault.yml。
# 台账那个位置 Ansible 根本不加载（all_vault 不是组名），升级后必须挪到 group_vars/all/。
# 这里做一次性搬迁，避免「git pull 之后凭据全空」这种莫名其妙的现象。
migrate_layout() {
  local gv="${K8SPREP_ROOT}/group_vars"
  mkdir -p "${K8SPREP_GROUPVARS}"

  if [[ -f "${gv}/all.yml" ]]; then
    if [[ -f "${K8SPREP_GROUPVARS}/vars.yml" ]]; then
      warn "检测到旧的 ${gv}/all.yml，但它已被 ${K8SPREP_GROUPVARS}/vars.yml 取代（同名目录存在时旧文件不再加载）"
      info "已把旧文件改名为 ${gv}/all.yml.bak，确认无差异后可自行删除"
      mv -f "${gv}/all.yml" "${gv}/all.yml.bak"
    else
      mv -f "${gv}/all.yml" "${K8SPREP_GROUPVARS}/vars.yml"
      info "已迁移 ${gv}/all.yml -> group_vars/all/vars.yml"
    fi
  fi

  if [[ -f "${gv}/all_vault.yml" ]]; then
    if [[ -f "${K8SPREP_VAULT_FILE}" ]]; then
      warn "同时存在旧台账 group_vars/all_vault.yml 与新台账 group_vars/all/vault.yml"
      info "以新台账为准，旧文件已改名为 group_vars/all_vault.yml.bak"
      mv -f "${gv}/all_vault.yml" "${gv}/all_vault.yml.bak"
    else
      mv -f "${gv}/all_vault.yml" "${K8SPREP_VAULT_FILE}"
      chmod 600 "${K8SPREP_VAULT_FILE}" 2>/dev/null || true
      info "已迁移加密台账 group_vars/all_vault.yml -> group_vars/all/vault.yml"
    fi
  fi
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

# 参数文件不在，Ansible 会在每台机器上报 "The field 'password' has an invalid value ...
# 'vault_default_password' is undefined" —— 一句话十三遍，看不出根因。
# 这在「工作区还是旧布局 / 刚 clone 没 init」时必现，所以在跑 playbook 之前就拦下来。
require_groupvars() {
  [[ -f "${K8SPREP_GROUPVARS}/vars.yml" ]] || die \
    "缺少参数文件：${K8SPREP_GROUPVARS}/vars.yml
  这个文件定义 ansible_user / ansible_password 等全部连接参数，缺了它每台机器都会报
  \"'vault_default_password' is undefined\"。

  两种可能：
    1) 从未初始化：./k8s-prep init
    2) 工作区还是旧布局（group_vars/all.yml）：git fetch origin && git reset --hard origin/main
       本工具会自动把 group_vars/all.yml 迁移到 group_vars/all/vars.yml
  排查：./k8s-prep doctor"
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

# ---------------------------------------------------------------- 目标主机选择
# 选目标只有一个参数 -g（早年 exec 用 -g、主命令用 -l，现场看着像两个冲突的开关，
# 2026-11-16 起统一为 -g；-l 已删除，写 -l 会直接被判成未知选项并提示改用 -g）。
# 取值是 ansible 的主机模式：
#   -g k8s_master                    组
#   -g bj-test-node01                单机
#   -g 'bj-test-*'                   通配
#   -g all                           全集（默认）
#   -g 'all:!bj-test-ix-node01'      排除某台
#   -g 'k8s_master:&bj-test-cpu-*'   交集（组里的一部分）
K8SPREP_TARGET="all"
_K8SPREP_TARGET_SET=""

k8s_target() {
  local opt="$1" val="${2:-}"
  [[ -n "$val" ]] || die "${opt} 需要指定目标主机：组名 / 主机名 / 通配符 / all"
  if [[ -n "${_K8SPREP_TARGET_SET}" && "${_K8SPREP_TARGET_SET}" != "$val" ]]; then
    die "-g 给重复了，而且取值不同：
  -g ${_K8SPREP_TARGET_SET}
  -g ${val}
  想表达「某组里的一部分」，用 ansible 的主机模式一次写完：
  -g 'k8s_master:&bj-test-cpu-master01'      交集
  -g 'all:!bj-test-ix-node01'                排除"
  fi
  _K8SPREP_TARGET_SET="$val"
  K8SPREP_TARGET="$val"
}

# ---------------------------------------------------------------- ad-hoc 参数
# ansible 的 -a 只接受 k=v 自由格式。传 JSON（-a '{"src":"..."}'）会被当成
# 「任务级额外参数」，直接报：
#   this task 'copy' has extra params, which is only allowed in the following modules:
#   shell / command / raw / script / include_* ...
# 所以这里把值按 k=v 拼，值里有空格或引号时用单引号包起来（Ansible 侧按 shlex 解析）。
kv_quote() {
  local v="$1"
  if [[ "$v" =~ ^[A-Za-z0-9_./:@%+=,-]+$ ]]; then
    printf '%s' "$v"
  else
    printf "'%s'" "$(printf '%s' "$v" | sed "s/'/'\\\\''/g")"
  fi
}

# kv_add key value —— 往 K8S_KV 里追加一项（空值跳过）。
# 用全局累加器而不是 nameref：现场有些国产系统的 bash 还停在 4.2，local -n 用不了。
K8S_KV=""
kv_reset() { K8S_KV=""; }
kv_add() {
  local key="$1" val="${2:-}"
  [[ -n "$val" ]] || return 0
  K8S_KV="${K8S_KV:+${K8S_KV} }${key}=$(kv_quote "$val")"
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

# ---------------------------------------------------------------- 台账内容自检
# 为什么需要：Ansible 只有真正建连时才会取 ansible_password。台账里一个凭据都没填时，
# 报错是 "The field 'password' has an invalid value ... 'vault_default_password' is undefined"，
# 完全看不出该改哪个文件；更糟的是所有节点一起红，看不出是同一件事。
# 这里在跑 playbook 之前先解密看一遍，直接说清缺什么、怎么补。
K8SPREP_LEDGER_MSG=""
K8SPREP_LEDGER_HAS_PW=0
K8SPREP_LEDGER_HAS_KEY=0
K8SPREP_LEDGER_HAS_BECOME=0

# 解密输出台账内容（需要口令已在内存或已指定口令文件）
ledger_view() {
  local -a va=()
  mapfile -t va < <(vault_args)
  ((${#va[@]} > 0)) || return 2
  ansible-vault view "${va[@]}" "${K8SPREP_VAULT_FILE}" 2>/dev/null
}

# 只保留「生效行」：去掉整行注释，再去掉行尾注释（要求 # 前面有空白，
# 这样口令里的 # 不会被误当注释截断）。判断占位值、判断字段有没有值都用它。
ledger_active() {
  grep -vE '^[[:space:]]*#' <<<"$1" 2>/dev/null | sed -E 's/[[:space:]]+#.*$//' || true
}

# 把台账逐字段打印出来，口令类只显示长度。
# 用途：现场最常见的困惑是「我明明填了，为什么还说没填」——把解出来的实际内容摆出来，
# 是不是填在了另一个文件、是不是没保存、是不是改的是 .example 模板，一眼就能看出。
ledger_mask_dump() {
  local content="$1" line key val indent shown raw
  while IFS= read -r line; do
    [[ "${line}" =~ ^[[:space:]]*$ ]] && continue
    [[ "${line}" =~ ^[[:space:]]*# ]] && continue
    [[ "${line}" =~ ^---[[:space:]]*$ ]] && continue
    line="$(sed -E 's/[[:space:]]+#.*$//' <<<"${line}")"
    # 键名允许 - 和 . ：主机名（bj-test-node01）不能因为带连字符就被跳过，
    # 否则按主机覆盖的段落会只剩子项、丢掉主机名。
    [[ "${line}" =~ ^([[:space:]]*)([A-Za-z_][A-Za-z0-9_.-]*):[[:space:]]*(.*)$ ]] || continue
    indent="${BASH_REMATCH[1]}"
    key="${BASH_REMATCH[2]}"
    val="${BASH_REMATCH[3]}"
    val="${val%"${val##*[![:space:]]}"}"
    if [[ -z "${val}" ]]; then
      printf '    %s%s:\n' "${indent}" "${key}"
      continue
    fi
    case "${val}" in
      '""'|"''"|'{}'|'[]'|'~'|'null'|'Null'|'NULL') shown='（空）' ;;
      *)
        if [[ "${key}" =~ (password|passwd|secret|token) ]]; then
          raw="${val%\"}"; raw="${raw#\"}"; raw="${raw%\'}"; raw="${raw#\'}"
          if grep -q 'CHANGE_ME' <<<"${raw}"; then
            shown='（还是模板占位值 CHANGE_ME）'
          else
            shown="******（${#raw} 字符）"
          fi
        elif grep -q 'CHANGE_ME' <<<"${val}"; then
          shown='（还是模板占位值 CHANGE_ME）'
        else
          shown="${val}"
        fi
        ;;
    esac
    printf '    %s%s: %s\n' "${indent}" "${key}" "${shown}"
  done <<<"${content}"
}

# 0=有凭据  1=台账里没有任何可用凭据  2=无法判定（解密失败/工具缺失）  3=缺 become 口令
# 4=默认值仍是占位，但已有按主机/组的覆盖（能用，只是没覆盖到的机器会失败）
ledger_preflight() {
  K8SPREP_LEDGER_MSG=""
  K8SPREP_LEDGER_HAS_PW=0
  K8SPREP_LEDGER_HAS_KEY=0
  K8SPREP_LEDGER_HAS_BECOME=0
  local content has_pw=0 has_key=0 has_become=0
  if ! content="$(ledger_view)"; then
    K8SPREP_LEDGER_MSG="无法解密台账：Vault 口令不对，或 ansible-vault 不可用"
    return 2
  fi

  # 判断「填了没」之前先归一化：去掉空字符串字面量 "" / '' 和行尾注释。
  # 为什么：YAML 里"留空"有两种写法，整行删掉，或写成 ""。而引号本身也是字符，
  # 只按「冒号后面有东西」判断的话 `become_password: ""` 会被算成已填写，
  # 非 root 账号没给 sudo 口令时预检就会给出「become 口令 有」，把真问题盖住，
  # 一直要到 Ansible 建连才报 Missing sudo password。
  local norm norm_real
  norm="$(sed -E "s/\"\"//g; s/''//g; s/[[:space:]]+#.*\$//" <<<"${content}")"
  # 还要把「值仍是 CHANGE_ME」的行整行剔掉再统计：
  # 否则 `vault_default_password: "CHANGE_ME_SSH_PASSWORD"` 会被算成「有口令」，
  # 于是台账一个字没填也能通过 has_pw 检查（早期版本正好相反，把已经逐台
  # 填好的台账判成没填，见下面 CHANGE_ME 分支的注释）。
  norm_real="$(grep -v 'CHANGE_ME' <<<"${norm}" || true)"

  # 字段名必须落在「行首 / 空白 / 花括号 / 逗号」之后：
  #   `become_password:` 前面是字母 e，不会被当成 password；
  #   `vault_default_password:` 前面是下划线，用左侧分支显式覆盖。
  # 值必须是非空白、非注释、非 , } 的字符（flow 样式留空会剩下一个逗号）。
  local _v='[[:space:]]*[^[:space:]#,}]'
  if grep -qE "(^|[[:space:]{,])(vault_default_password|password):${_v}" <<<"${norm_real}"; then has_pw=1; fi
  if grep -qE "(^|[[:space:]{,])(vault_default_key_file|key_file):${_v}" <<<"${norm_real}"; then has_key=1; fi
  if grep -qE "(^|[[:space:]{,])(vault_default_become_password|become_password):${_v}" <<<"${norm_real}"; then has_become=1; fi

  # 还是模板占位值：登录必然失败，而且报错只会是 Permission denied，很难联想到台账没改。
  # 只看生效行 —— 模板头部的说明文字里本来就有「CHANGE_ME」这个词（"是不是还是 CHANGE_ME"），
  # 早期版本直接 grep 全文，导致「已经填好真实口令」的台账照样被判成没填，人只能反复重填。
  local active hits
  active="$(ledger_active "${content}")"
  if hits="$(grep -E 'CHANGE_ME' <<<"${active}")"; then
    hits="$(sed -E 's/CHANGE_ME[^"]*/<占位值>/g; s/^[[:space:]]*/  /' <<<"${hits}")"
    # 默认值没改，但已经按主机/组逐条填了真实凭据 —— 现场最常见就是这种：
    # 只在 vault_credentials 里写三台，default_* 懒得动。
    # 早期只看 CHANGE_ME 就 return 1，结果 exec 三台全通、ping 却直接 die。
    if ((has_pw || has_key)); then
      K8SPREP_LEDGER_HAS_PW=${has_pw}
      K8SPREP_LEDGER_HAS_KEY=${has_key}
      K8SPREP_LEDGER_HAS_BECOME=${has_become}
      K8SPREP_LEDGER_MSG="默认值仍是模板占位值（只对没被 vault_credentials / vault_group_credentials 覆盖的主机生效）：
${hits}"
      return 4
    fi
    K8SPREP_LEDGER_MSG="台账里这些字段还是模板占位值 CHANGE_ME：
${hits}"
    return 1
  fi

  if ((has_pw == 0 && has_key == 0)); then
    K8SPREP_LEDGER_MSG="台账里没有任何密码或私钥：
  vault_default_password / vault_default_key_file 为空
  vault_credentials / vault_group_credentials 里也没有 password / key_file"
    return 1
  fi

  K8SPREP_LEDGER_HAS_PW=${has_pw}
  K8SPREP_LEDGER_HAS_KEY=${has_key}
  K8SPREP_LEDGER_HAS_BECOME=${has_become}

  # 非 root 账号（Ubuntu 的 ubuntu 账号是典型）没填 sudo 口令时，所有需要提权的地方都会卡住。
  # 注意 check 也要提权：探针要读 /etc/ssh/sshd_config、/etc/sudoers.d 等 root 文件。
  # root 直连压根不走 sudo，缺 become 口令不算问题 —— 早期不分账号一律告警，
  # 现场在 root 上反复被告知「补 sudo 口令」，纯属噪音。
  # 这里只给 warn 不阻断：root 直连、或目标机配了 NOPASSWD 免密 sudo 的场景本来就不需要它。
  local default_user
  default_user="$(grep -m1 '^vault_default_user:' <<<"${content}" \
    | sed -E "s/^[^:]*:[[:space:]]*//; s/[[:space:]]*#.*\$//; s/[\"']//g")"
  if ((has_become == 0)) && [[ "${default_user}" != "root" ]]; then
    K8SPREP_LEDGER_MSG="密码/私钥已配置，但登录账号 ${default_user} 不是 root 且没填 become 口令 —— sudo 要口令时会卡在密码提示（配了 NOPASSWD 免密可忽略）"
    return 3
  fi

  local _pw="无" _key="无" _bec="无"
  if ((has_pw)); then _pw="有"; fi
  if ((has_key)); then _key="有"; fi
  if ((has_become)); then _bec="有"; fi
  K8SPREP_LEDGER_MSG="密码 ${_pw} / 私钥 ${_key} / become 口令 ${_bec}"
  return 0
}

# ---------------------------------------------------------------- sshpass 自检
# Ansible 的 ssh 连接插件在「用口令登录」时不会自己实现交互，它把密码交给 sshpass 喂给 ssh。
# 缺了 sshpass 报的是 "to use the 'ssh' connection type with passwords ... you must install
# the sshpass program"，和网络、账号都无关，但很容易被当成登录失败去反复核对台账。
# 只在「台账里有口令且没有指定私钥」时才需要它。
# 只在「台账里有口令」时才需要它：ssh 连接插件一见到 ansible_password 就无条件套 sshpass，
# 哪怕同时配了私钥、实际会用密钥认证也一样绕不过去。
sshpass_preflight() {
  ((K8SPREP_LEDGER_HAS_PW)) || return 0
  if command -v sshpass >/dev/null 2>&1; then
    return 0
  fi
  return 1
}

sshpass_hint() {
  cat <<'EOS'
  Ansible 用口令登录节点时必须借助 sshpass（它代替 ssh 应答口令提示）。
  装法（控制机执行，按发行版选一条）：
    Debian/Ubuntu : sudo apt-get install -y sshpass
    RHEL/CentOS   : sudo yum install -y sshpass        # 或 dnf install -y sshpass
    openEuler/麒麟 : sudo dnf install -y sshpass
  不想装也行，两条替代路径任选：
    1) 台账改成纯私钥登录：vault_default_key_file: ~/.ssh/id_rsa
       同时把 vault_default_password 留空（只要填了口令，Ansible 就会调 sshpass）
    2) 控制机已有 ssh-agent 免密：K8SPREP_SKIP_LEDGER_CHECK=1 ./k8s-prep check
EOS
}

# ---------------------------------------------------------------- 模块注册表
reg() { python3 "${K8SPREP_REGISTRY}" "$@"; }

# 一次执行的终端概览：哪台通过、哪台不通过、各自几条阻塞。
# 数据来自 roles/report/templates/summary.json.j2 落下的 prep-summary-<run_id>.json；
# 文件不存在（--no-report、或 playbook 中途崩掉）就静默跳过，不影响退出码。
# 判定和排版都在 lib/summary.py 里，脚本这边只负责找文件。
print_overview() {
  local f="${K8SPREP_ROOT}/reports/prep-summary-${1:-${K8SPREP_RUN_ID}}.json"
  [[ -f "$f" ]] || return 0
  step "结果概览"
  python3 "${K8SPREP_SUMMARY}" "$f" || true
}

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
