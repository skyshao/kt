#!/usr/bin/env bash
# ============================================================================
# kt —— K8s 安装前置检查与配置工具
#
# 定位：K8s（KubeKey）安装**之前**的依赖与前置工作。不安装 K8s、不部署业务平台。
# 默认只做只读检查；需要改配置时必须显式用 apply，且改前一律备份到 backup/。
#
# 设计原则：
#   - 不打通节点间 SSH 互信；登录信息全部放在 ansible-vault 加密台账里，
#     从控制机直连每台节点，目标机的 sshd 配置不做任何改动。
#   - 检查与配置分离：check 只读，apply 才落盘。
#   - 模块化：新增能力 = 加一个 role + 在 modules/registry.yml 注册一行。
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

# ---------------------------------------------------------------- 原生单二进制优先调度
# 当存在编译好的 Go 原生二进制（且未显式指定 KT_BACKEND=ansible）时直接 exec 接管，
# 消除控制机 Python / ansible-core / sshpass 启动开销；不存在时无缝回退旧版 Bash+Ansible。
if [[ "${KT_BACKEND:-auto}" != "ansible" ]]; then
  _kt_go=""
  if [[ -n "${KT_GO_BIN:-}" && -x "${KT_GO_BIN}" ]]; then
    _kt_go="${KT_GO_BIN}"
  elif [[ -x "./bin/kt" ]]; then
    _kt_go="./bin/kt"
  else
    _os="$(uname -s 2>/dev/null | tr '[:upper:]' '[:lower:]')"
    _arch="$(uname -m 2>/dev/null)"
    case "${_arch}" in
      x86_64|amd64)   _arch="amd64" ;;
      aarch64|arm64)  _arch="arm64" ;;
    esac
    if [[ -n "${_os}" && -n "${_arch}" && -x "./dist/kt-${_os}-${_arch}" ]]; then
      _kt_go="./dist/kt-${_os}-${_arch}"
    fi
  fi
  if [[ -n "${_kt_go}" ]]; then
    export KT_ROOT="$PWD"
    exec "${_kt_go}" "$@"
  fi
fi

source ./lib/common.sh
source ./lib/usage.sh

RAW_ARGS=("$@")

# ---------------------------------------------------------------- 子命令前置分发
# exec / cp / fetch / vault / backup 各自有一套选项（-g / -a / -m / -b ...），
# 与主命令的通用选项（-g / -f / -e / -t / -v）同名不同义，必须原样转交给子脚本，
# 不能进主命令的通用解析。否则 `./kt exec -a 'ss -lntp'` 会在解析阶段
# 直接被判成「未知选项 -a」，用户只能看到一句与真实原因无关的报错。
# 这五条命令的 -h 也一并转交，各自打印自己的用法，不会出主帮助。
if [[ -n "${1:-}" ]]; then
  case "$1" in
    exec|cp|fetch|sync|vault|backup|images|disk)
      _sub="$1"
      shift
      exec bash "${KT_ROOT}/lib/cmd-${_sub}.sh" "$@"
      ;;
  esac
fi

# ---------------------------------------------------------------- 参数解析
CMD_=""
MODULES_ARG=""
INVENTORY="${KT_INVENTORY}"
LIMIT=""
FORKS=""
TAGS_EXTRA=""
EXTRA_VARS=()
DRY_RUN=false
DIFF=false
LIST_HOSTS=false
NO_REPORT=false
STRICT=false
VERBOSE=""
HELP=false
POSARGS=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    -i|--inventory)  INVENTORY="$2"; shift 2 ;;
    -g|--group)
      # 选目标只有这一个参数：取值是 ansible 的主机模式
      [[ -n "${2:-}" ]] || die "$1 需要指定目标主机：组名 / 主机名 / 通配符 / all"
      if [[ -n "$LIMIT" && "$LIMIT" != "$2" ]]; then
        die "-g 给重复了，而且取值不同：
  -g ${LIMIT}
  -g $2
  想表达「某组里的一部分」，用 ansible 的主机模式一次写完：
  -g 'k8s_master:&bj-test-cpu-master01'    交集
  -g 'all:!bj-test-ix-node01'              排除"
      fi
      LIMIT="$2"; shift 2 ;;
    -l|--limit)
      # 老写法：-l 已并入 -g，给一句能直接照抄的迁移提示，而不是干巴巴的「未知选项」
      die "-l 已取消，选目标统一用 -g：
    你写的  -l ${2:-TARGET}
    改成    -g ${2:-TARGET}
  取值不变：组名 / 主机名 / 'bj-test-*' / all；交集写 'k8s_master:&bj-test-cpu-*'" ;;
    -f|--forks)      FORKS="$2"; shift 2 ;;
    -e|--extra-vars) EXTRA_VARS+=("$2"); shift 2 ;;
    -t|--tags)       TAGS_EXTRA="$2"; shift 2 ;;
    --no-report)     NO_REPORT=true; shift ;;
    --dry-run)       DRY_RUN=true; shift ;;
    --diff)          DIFF=true; shift ;;
    --list-hosts)    LIST_HOSTS=true; shift ;;
    --strict)        STRICT=true; shift ;;
    --long)
      # 只属于 list：./kt list --long
      [[ "$CMD_" == "list" ]] || die "--long 只能跟在 list 后面：./kt list --long"
      POSARGS+=("--long"); shift ;;
    -v|-vv|-vvv|-vvvv) VERBOSE="$1"; shift ;;
    # 帮助不当场打印：先记下来，等参数解析完再决定出哪一份。
    # ./kt apply -h 此时 CMD_=apply，应该出 apply 的用法，而不是主帮助。
    -h|--help)       HELP=true; shift ;;
    -*)              die "未知选项：$1（用 -h 查看帮助）
  若这是 exec / cp / fetch 的选项（-g 目标组、-a 命令、-m 模块），
  请把子命令写在最前面：./kt exec -a 'uptime' -g all
  子命令完整选项：./kt exec -h" ;;
    *)
      if [[ -z "$CMD_" ]]; then CMD_="$1"; else POSARGS+=("$1"); fi
      shift ;;
  esac
done

# ---------------------------------------------------------------- 帮助
# 规则：只有 ./kt -h（没给命令）出主帮助，其余一律出该命令自己的用法。
# help [命令] 与 <命令> -h 等价。
# 先打一行版本：现场排查第一件事是确认跑的是哪份代码。
if $HELP || [[ "${CMD_}" == "help" ]] || [[ -z "$CMD_" ]]; then
  kt_banner
fi
if $HELP || [[ "${CMD_}" == "help" ]]; then
  if [[ "$CMD_" == "help" ]]; then
    usage_cmd "${POSARGS[0]:-}"
  else
    usage_cmd "$CMD_"
  fi
  exit 0
fi

[[ -n "$CMD_" ]] || { usage_main; exit 1; }

# 命令名先校验：写错一个字母不该等到装好 ansible、连上节点才发现
case "$CMD_" in
  init|list|doctor|check|apply|report|exec|cp|fetch|sync|vault|backup|images|disk|ping|syntax) ;;
  *) die "没有这个命令：${CMD_}
  全部命令：./kt -h
  单个命令：./kt help <命令>" ;;
esac
KT_INVENTORY="$INVENTORY"
export KT_INVENTORY

# list 只用 python3，不要求装好 ansible（便于刚拿到工程时先看模块）
if [[ "$CMD_" == "list" ]]; then
  require_python
  reg list "${POSARGS[@]}"
  exit 0
fi

# ---------------------------------------------------------------- 布局自愈
# v1.0.x 把台账放在 group_vars/all_vault.yml，而 Ansible 只加载 group_vars/<组名>.yml，
# all_vault 不是组名 —— 那个文件从来没被读过。升级后统一搬到 group_vars/all/。
# doctor 自己会打印更详细的版本块，这里不重复
[[ "$CMD_" == "doctor" ]] || kt_banner
migrate_layout

# ---------------------------------------------------------------- doctor
# 环境自检刻意放在 require_ansible / require_vault 之前：ansible 没装、台账没生成
# 这些恰恰是最常见的卡点，doctor 要把它们报出来，而不是自己也跟着死掉。
if [[ "$CMD_" == "doctor" ]]; then
  exec bash "${KT_ROOT}/lib/cmd-doctor.sh"
fi

# ---------------------------------------------------------------- init
# 放在 require_ansible 之前：先建清单与加密台账（只依赖 python3 + ansible-vault），
# 即使 ansible 装得不对，工程骨架也已就位，修好环境直接 check。
if [[ "$CMD_" == "init" ]]; then
  require_python
  prepare_dirs
  step "初始化 kt 工程"
  if [[ ! -f inventory/hosts.yml ]]; then
    cp inventory/hosts.yml.example inventory/hosts.yml
    info "已生成 inventory/hosts.yml —— 请按现场填写主机名与 ansible_host"
  else
    info "inventory/hosts.yml 已存在，保持不动"
  fi
  if [[ ! -f "$KT_VAULT_FILE" ]]; then
    info "生成加密登录台账并设置 Vault 口令"
    bash lib/cmd-vault.sh init
  else
    info "登录台账已存在，保持不动"
  fi

  info "完成。下一步：./kt vault edit 填入现场凭据 → ./kt ping → ./kt check"
  exit 0
fi

require_ansible
prepare_dirs

# ---------------------------------------------------------------- 子命令转发
# 正常情况下子命令在文件开头就已经转交了；能走到这里，说明通用选项写在了子命令
# 前面（如 ./kt -v vault view）。此时只把非选项参数交过去，子命令自己的
# 选项本来就解析不了（-g/-a 会先被判成未知选项），不在这里假装支持。
case "$CMD_" in
  exec|cp|fetch|sync|vault|backup|images|disk)
    exec bash "${KT_ROOT}/lib/cmd-${CMD_}.sh" ${POSARGS[@]+"${POSARGS[@]}"}
    ;;
esac

# ---------------------------------------------------------------- Vault 参数
require_inventory
require_groupvars
require_vault
ensure_vault_password
mapfile -t VAULT_ARGS < <(vault_args)

# 台账里一个凭据都没填时，Ansible 的报错是「The field 'password' has an invalid value」，
# 只会说 vault_default_password 未定义，看不出该改哪个文件。这里先解密看一遍。
_led_rc=0
ledger_preflight || _led_rc=$?
if ((_led_rc == 1)); then
  printf '\n'
  if [[ "${KT_SKIP_LEDGER_CHECK:-0}" == "1" ]]; then
    warn "登录台账为空（KT_SKIP_LEDGER_CHECK=1，按 ssh-agent/免密登录继续）：${KT_LEDGER_MSG}"
  else
    die "登录台账里没有可用凭据，所有节点都会认证失败：
  ${KT_LEDGER_MSG}
  文件：${KT_VAULT_FILE}

  先看清楚解出来的到底是什么：./kt vault status
  （逐字段打印，口令只显示长度。填在别的文件、没保存、改的是 .example 模板，
    都能在这里一眼看出来）
  要改：./kt vault edit
  模板（含三档优先级示例）：group_vars/all/vault.yml.example

  至少要有一种：
    vault_default_user: ubuntu
    vault_default_password: \"现场口令\"        # 用密码登录
    vault_default_become_password: \"现场口令\"  # 非 root 账号必需，否则 sudo 会卡住
  或
    vault_default_key_file: ~/.ssh/id_rsa         # 用私钥登录

  确认走 ssh-agent 免密时，可跳过本检查：KT_SKIP_LEDGER_CHECK=1 ./kt ${CMD_}"
  fi
elif ((_led_rc == 3)); then
  warn "登录台账：${KT_LEDGER_MSG}"
  dim "  check 也要提权（探针读 /etc/ssh/sshd_config 等 root 文件）；目标机配了 NOPASSWD 免密 sudo 时可忽略"
elif ((_led_rc == 4)); then
  warn "登录台账：${KT_LEDGER_MSG}"
  dim "  逐台/按组覆盖过的主机不受影响；没覆盖到的会拿占位口令登录，报 Permission denied"
elif ((_led_rc == 0)); then
  dim "登录台账：${KT_LEDGER_MSG}"
else
  warn "登录台账内容无法判定：${KT_LEDGER_MSG}"
fi

# 口令登录依赖控制机上的 sshpass；缺它的报错与账号无关，容易被误判成密码错
if ! sshpass_preflight; then
  printf '\n'
  if [[ "${KT_SKIP_LEDGER_CHECK:-0}" == "1" ]]; then
    warn "控制机没有 sshpass，但已指定跳过台账检查（假定走 ssh-agent 免密）"
  else
    die "控制机缺少 sshpass，口令登录无法进行（与节点账号无关）：
$(sshpass_hint)"
  fi
fi

COMMON=(-i "$INVENTORY" "${VAULT_ARGS[@]}")
[[ -n "$LIMIT" ]]   && COMMON+=(--limit "$LIMIT")
[[ -n "$FORKS" ]]   && COMMON+=(--forks "$FORKS")
[[ -n "$VERBOSE" ]] && COMMON+=("$VERBOSE")

# ---------------------------------------------------------------- ping
if [[ "$CMD_" == "ping" ]]; then
  step "验证到所有节点的登录凭据"
  exec ansible "${COMMON[@]}" all -m ping
fi

# ---------------------------------------------------------------- syntax
if [[ "$CMD_" == "syntax" ]]; then
  step "校验检查侧剧本语法（site.yml）"
  ansible-playbook "${COMMON[@]}" site.yml --syntax-check -e "prep_run_id=${KT_RUN_ID}"
  step "校验落地侧剧本语法（apply.yml）"
  ansible-playbook "${COMMON[@]}" apply.yml --syntax-check \
    -e "prep_run_id=${KT_RUN_ID}" -e "prep_mode=apply"
  step "校验磁盘编排剧本语法（play-disk.yml）"
  ansible-playbook "${COMMON[@]}" play-disk.yml --syntax-check \
    -e "prep_run_id=${KT_RUN_ID}"
  info "语法校验完成 ✓"
  exit 0
fi

# ---------------------------------------------------------------- report 单跑
if [[ "$CMD_" == "report" ]]; then
  step "生成汇总报告"
  # 不用 exec：exec 会直接顶掉当前进程，下面就没有机会打概览了
  set +e
  ansible-playbook "${COMMON[@]}" site.yml --tags report -e "prep_run_id=${KT_RUN_ID}"
  _rp_rc=$?
  set -e
  print_overview
  exit $_rp_rc
fi

# ---------------------------------------------------------------- check / apply
PLAYBOOK=site.yml
case "$CMD_" in
  check)
    if ((${#POSARGS[@]} > 0)); then
      TAGS="$(normalize_modules "${POSARGS[*]}")"
    else
      TAGS="$(default_modules | paste -sd, -)"
    fi
    PREP_MODE=check
    ;;
  apply)
    ((${#POSARGS[@]} > 0)) || die "apply 需要指定模块，例如：./kt apply time 或 apply hosts,time"
    REQ="$(normalize_modules "${POSARGS[*]}")"
    IFS=',' read -r -a _mods <<< "$REQ"
    TAGS=""
    for m in "${_mods[@]}"; do
      module_can_apply "$m" || die "模块 ${m} 不支持 apply（只做检查），请用 ./kt check ${m}"
      TAGS="${TAGS:+$TAGS,}apply-${m}"
    done
    PREP_MODE=apply
    PLAYBOOK=apply.yml
    ;;
  *)
    die "未知命令：$CMD_（用 -h 查看帮助）"
    ;;
esac

[[ -n "$TAGS_EXTRA" ]] && TAGS="${TAGS},${TAGS_EXTRA}"
$NO_REPORT || TAGS="${TAGS},report"

EXTRA_VARS+=("prep_mode=${PREP_MODE}")
EXTRA_VARS+=("prep_run_id=${KT_RUN_ID}")
$STRICT       && EXTRA_VARS+=("prep_strict=true")

LOG_FILE="${KT_ROOT}/logs/${PREP_MODE}-${KT_RUN_ID}.log"

if $LIST_HOSTS; then
  exec ansible-playbook "${COMMON[@]}" "${PLAYBOOK}" --list-hosts --tags "$TAGS" \
       $(for ev in "${EXTRA_VARS[@]}"; do printf -- '-e %q ' "$ev"; done)
fi

step "模式：${PREP_MODE}    模块：${TAGS}"
$DRY_RUN && warn "演练模式：只报告将要做的改动，不落盘"
dim "run_id: ${KT_RUN_ID}    日志: ${LOG_FILE}"
[[ -n "$LIMIT" ]] && dim "限定主机: ${LIMIT}"

CMD=(ansible-playbook "${COMMON[@]}" "${PLAYBOOK}" --tags "$TAGS")
for ev in "${EXTRA_VARS[@]}"; do CMD+=(-e "$ev"); done
$DRY_RUN && CMD+=(--check)
$DIFF    && CMD+=(--diff)

set +e
"${CMD[@]}" 2>&1 | tee "${LOG_FILE}"
RC=${PIPESTATUS[0]}
set -e

# 概览先打：ansible 失败（非 strict）时结论仍然有用，别让 die 把它吞掉
if $NO_REPORT; then
  dim "  --no-report：本次不生成报告，概览跳过"
else
  print_overview
fi

if [[ $RC -ne 0 ]]; then
  die "${PREP_MODE} 失败（rc=${RC}）
  日志：${LOG_FILE}
  报告：reports/prep-report-${KT_RUN_ID}.md"
fi

info "${PREP_MODE} 完成 ✓"
dim "日志：${LOG_FILE}"
dim "报告：reports/prep-report-${KT_RUN_ID}.md"
if [[ "$PREP_MODE" == "apply" ]]; then
  dim "备份：backup/<服务>/<主机>/${KT_RUN_ID}/（含 MANIFEST.txt，还原用 ./kt backup restore）"
fi
