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
K8SPREP_VERSION="1.3.6"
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
# 为什么要探测：ansible-galaxy 的依赖解析建立在 resolvelib 之上，而 resolvelib 1.1
# 改了 AbstractProvider.find_matches() 的签名（新增 identifier 参数）。ansible-core
# 2.18 之前仍按老签名实现 provider，两者撞上就会报：
#   CollectionDependencyProvider.find_matches() got an unexpected keyword argument 'identifier'
# 这个错看起来像 ansible 的 bug，实际是版本组合问题，得提前告诉人怎么修。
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

# 找「ansible-galaxy 自己用的解释器」。
# 为什么不能复用 ansible_python（它读的是 ansible-playbook 的 shebang）：
# 现场见过 ansible-playbook 与 ansible-galaxy 来自两套安装（apt + pip、
# /usr/local/bin 与 /usr/bin 各一份），版本探测读 A 的解释器、报错却来自 B，
# 于是出现「探测到 resolvelib 0.8.1，可报错偏偏说 identifier」这种自相矛盾的提示。
galaxy_python() {
  local exe shebang interp
  exe="$(command -v ansible-galaxy 2>/dev/null || true)"
  [[ -n "${exe}" ]] || return 1
  shebang="$(head -n 1 "${exe}" 2>/dev/null | tr -d '\r')"
  [[ "${shebang}" == '#!'* ]] || return 1
  interp="${shebang#\#!}"
  case "${interp}" in
    *"/env "*) interp="${interp##*/env }" ;;
  esac
  interp="${interp%% *}"
  [[ -n "${interp}" ]] || return 1
  command -v "${interp}" >/dev/null 2>&1 || return 1
  printf '%s' "${interp}"
}

resolvelib_version() {
  local py
  py="$(galaxy_python 2>/dev/null || ansible_python 2>/dev/null || echo python3)"
  "${py}" - <<'PY' 2>/dev/null
try:
    import importlib.metadata as md
    print(md.version("resolvelib"))
except Exception:
    pass
PY
}

# 供 doctor 用：把「哪个解释器、加载的是哪个 resolvelib 文件」一次说清，
# 同名包被两处安装覆盖时（pip --user / pipx / apt）光看版本号会得出错误结论。
resolvelib_probe() {
  local py
  py="$(galaxy_python 2>/dev/null || ansible_python 2>/dev/null || echo python3)"
  "${py}" - <<'PY' 2>/dev/null
import importlib.metadata as md
import resolvelib
try:
    ver = md.version("resolvelib")
except Exception:
    ver = "未知"
print("%s\t%s" % (ver, getattr(resolvelib, "__file__", "?")))
PY
}

K8SPREP_ANSIBLE_CORE=""
K8SPREP_RESOLVELIB=""

# 返回 1 表示「已知会炸」的组合（只在 init 调 galaxy 前用）
preflight_collections() {
  K8SPREP_ANSIBLE_CORE="$(ansible_core_version)"
  K8SPREP_RESOLVELIB="$(resolvelib_version)"
  [[ -n "${K8SPREP_ANSIBLE_CORE}" && -n "${K8SPREP_RESOLVELIB}" ]] || return 0
  if _ver_ge "${K8SPREP_RESOLVELIB}" 1.1 && ! _ver_ge "${K8SPREP_ANSIBLE_CORE}" 2.18; then
    return 1
  fi
  return 0
}

# 把「为什么错 + 怎么修」一次说清，避免现场去搜英文报错。
# 参数（可选）：identifier = 实际报错里出现了 find_matches() ... identifier，是硬证据
galaxy_hint() {
  local mode="${1:-}" real_py
  real_py="$(galaxy_python 2>/dev/null || echo '未知')"
  printf '\n'
  warn "ansible-galaxy 依赖解析不可用：ansible-core ${K8SPREP_ANSIBLE_CORE:-未知} + resolvelib ${K8SPREP_RESOLVELIB:-未知}"
  dim "  ansible-galaxy 解释器：${real_py}"

  # 版本号看着没问题却仍然报 identifier，说明「探测的 python」不是「跑 galaxy 的 python」
  if [[ "${mode}" == "identifier" ]] && ! _ver_ge "${K8SPREP_RESOLVELIB:-0}" 1.1; then
    printf '\n'
    warn "版本号对不上：探测到 resolvelib ${K8SPREP_RESOLVELIB:-未知}，但报错证明实际加载的是 >= 1.1"
    printf '    同名包被两处安装覆盖了（apt 一套、pip/pipx 一套）。先看清楚是谁：
      head -1 "$(command -v ansible-galaxy)"
      %s -c "import resolvelib; print(resolvelib.__file__)"
      ansible-galaxy --version
' "${real_py}"
  fi

  cat <<'EOF'

  原因：resolvelib >= 1.1 改了 AbstractProvider.find_matches() 的签名（新增 identifier），
        ansible-core < 2.18 的 CollectionDependencyProvider 仍按老签名实现，两者不兼容。
        报错形如：find_matches() got an unexpected keyword argument 'identifier'

  这条错**不影响 check**：体检全部用 builtin 模块 + shell 探针，零 collection 依赖。
  只有 apply datadisk（ansible.posix）和 apply datalayout（community.general）需要它们。

  修法任选（第 1、2 条要能装包；第 3 条纯离线）：
    1) 降到已有版本：  pip3 install 'resolvelib<1.1'
    2) 升 ansible-core：pip3 install -U 'ansible-core>=2.15'
    3) 完全离线/不让装包：把 collection 的 tar 包直接铺开，绕过 galaxy
         mkdir -p ~/.ansible/collections/ansible_collections
         tar -xzf ansible-posix-*.tar.gz -C /tmp/gal
         tar -xzf community-general-*.tar.gz -C /tmp/gal
         cp -r /tmp/gal/ansible_collections/* ~/.ansible/collections/ansible_collections/

  验证：
    ansible-galaxy collection list | grep -E 'ansible.posix|community.general'
    ./k8s-prep syntax
EOF
}

# ---------------------------------------------------------------- 集合模块探测
# 只有 apply 阶段才用 collection 模块（check 全部用 builtin + shell 探针），
# 所以 check 不该被「没装 collection」挡住。这里把缺哪些模块提前算出来，
# 让报错从 couldn't resolve module/action 变成一句能照做的提示。
K8SPREP_APPLY_MODULES="community.general.filesystem \
community.general.lvg community.general.lvol ansible.posix.mount"

K8SPREP_MISSING_MODULES=""

# 用 ansible 自己的 PluginLoader 判定，跟 playbook 解析走同一套查找逻辑。
# 不用 ansible-doc 的退出码：它对「模块不存在」也返回 0，只会打一行 WARNING。
collection_modules_status() {
  local py
  py="$(ansible_python)" || return 2
  "${py}" - "$@" <<'PY' 2>/dev/null
import sys
try:
    # 必须显式初始化插件加载器，否则 collection 不会被挂到查找路径上
    from ansible.plugins.loader import init_plugin_loader, module_loader
    init_plugin_loader()
except Exception:
    sys.exit(2)
for name in sys.argv[1:]:
    try:
        ok = bool(module_loader.find_plugin_with_context(name).resolved)
    except Exception:
        ok = False
    print("%s\t%s" % (name, 1 if ok else 0))
PY
}

# 哪个模块在 apply 阶段需要哪些 collection 模块。
# 按需收窄的价值：apply hosts / time / runtime / dns 一个 collection 模块都不用，
# 不该被「没装 community.general」拦住。
# 时区改用 timedatectl 实现（见 roles/time/tasks/apply.yml），所以 time 也不在表里。
collection_modules_for() {
  local _m _out=""
  for _m in "$@"; do
    case "${_m}" in
      datadisk)   _out="${_out} community.general.filesystem community.general.lvg community.general.lvol ansible.posix.mount" ;;
      datalayout) _out="${_out} ansible.posix.mount" ;;
    esac
  done
  printf '%s' "${_out# }"
}

# 返回 0=齐全  1=有缺失（清单写入 K8SPREP_MISSING_MODULES）  2=无法判定
# 不带参数时检查全部；带参数时按这些模块（role 名）收窄。
check_collection_modules() {
  local want status rc=0 _m _ns installed
  if (($#)); then want="$(collection_modules_for "$@")"; else want="${K8SPREP_APPLY_MODULES}"; fi
  K8SPREP_MISSING_MODULES=""
  [[ -n "${want}" ]] || return 0

  status="$(collection_modules_status ${want})" || rc=$?
  if ((rc == 0)); then
    K8SPREP_MISSING_MODULES="$(printf '%s\n' "$status" | awk -F'\t' '$2 != "1"{print $1}' | paste -sd' ' -)"
    [[ -z "${K8SPREP_MISSING_MODULES}" ]]
    return
  fi

  # 拿不到 ansible 的 python（比如装成了包装脚本/虚拟环境）：退化成「collection 是否存在」，
  # 粒度粗一点但不会再静默跳过。
  installed="$(ansible-galaxy collection list 2>/dev/null | awk 'NF{print $1}')"
  [[ -n "${installed}" ]] || return 2
  for _m in ${want}; do
    _ns="${_m%.*}"
    grep -qxF "${_ns}" <<< "${installed}" || \
      K8SPREP_MISSING_MODULES="${K8SPREP_MISSING_MODULES}${K8SPREP_MISSING_MODULES:+ }${_m}"
  done
  [[ -z "${K8SPREP_MISSING_MODULES}" ]]
}

collections_hint() {
  printf '\n'
  warn "缺少 collection 模块：$1"
  cat <<'EOF'
  只有 apply datadisk / datalayout 需要这两个 collection；
  check、apply hosts/time/runtime/dns 只用 builtin，不受影响。

  任选一条装好：
    1) 能联网：  ansible-galaxy collection install -r requirements.yml
    2) 若第 1 条报 find_matches() got an unexpected keyword argument 'identifier'
       （resolvelib 版本坑，详见 ./k8s-prep doctor）：
         pip3 install 'resolvelib>=0.5.3,<1.1'
       或  pip3 install -U 'ansible-core>=2.18'
       然后重试第 1 条
    3) 完全离线：在能联网的机器上
         ansible-galaxy collection download -r requirements.yml -p ./collections
       把 collections/ 整个目录拷到控制机，再
         ansible-galaxy collection install ./collections/*.tar.gz
    4) 兜底：pip3 install ansible     # 社区大包，自带这两个 collection

  验证：
    ansible-galaxy collection list | grep -E 'ansible\.posix|community\.general'
    ./k8s-prep doctor
EOF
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
  local norm
  norm="$(sed -E "s/\"\"//g; s/''//g; s/[[:space:]]+#.*\$//" <<<"${content}")"

  # 字段名必须落在「行首 / 空白 / 花括号 / 逗号」之后：
  #   `become_password:` 前面是字母 e，不会被当成 password；
  #   `vault_default_password:` 前面是下划线，用左侧分支显式覆盖。
  # 值必须是非空白、非注释、非 , } 的字符（flow 样式留空会剩下一个逗号）。
  local _v='[[:space:]]*[^[:space:]#,}]'
  if grep -qE "(^|[[:space:]{,])(vault_default_password|password):${_v}" <<<"${norm}"; then has_pw=1; fi
  if grep -qE "(^|[[:space:]{,])(vault_default_key_file|key_file):${_v}" <<<"${norm}"; then has_key=1; fi
  if grep -qE "(^|[[:space:]{,])(vault_default_become_password|become_password):${_v}" <<<"${norm}"; then has_become=1; fi

  # 还是模板占位值：登录必然失败，而且报错只会是 Permission denied，很难联想到台账没改。
  # 只看生效行 —— 模板头部的说明文字里本来就有「CHANGE_ME」这个词（"是不是还是 CHANGE_ME"），
  # 早期版本直接 grep 全文，导致「已经填好真实口令」的台账照样被判成没填，人只能反复重填。
  local active hits
  active="$(ledger_active "${content}")"
  if hits="$(grep -E 'CHANGE_ME' <<<"${active}")"; then
    hits="$(sed -E 's/CHANGE_ME[^"]*/<占位值>/g; s/^[[:space:]]*/  /' <<<"${hits}")"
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
  # 这里只给 warn 不阻断：root 直连、或目标机配了 NOPASSWD 免密 sudo 的场景本来就不需要它。
  if ((has_become == 0)); then
    K8SPREP_LEDGER_MSG="密码/私钥已配置，但没有 vault_default_become_password —— 登录账号不是 root、且 sudo 要口令时会卡在 sudo 密码提示（root 直连或 NOPASSWD 免密可忽略）"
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
