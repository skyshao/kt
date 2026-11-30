#!/usr/bin/env bash
# ============================================================================
# 环境自检：把「这台控制机能不能跑 kt」一次性说清。
#
# 为什么需要：现场九成的卡点不是 playbook 写错，而是环境不对——
# ansible-core 没装或版本过低、清单或台账没生成、密码登录缺 sshpass。
# 一条命令查完，比让人去读堆栈快得多。
#
# 只读：不解密台账、不改任何文件。
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source ./lib/common.sh

BAD=0
GOOD=0
ok()   { printf '  %s✓%s %s\n' "$C_GRN" "$C_OFF" "$*"; GOOD=$((GOOD + 1)); }
ng()   { printf '  %s✗%s %s\n' "$C_RED" "$C_OFF" "$*"; BAD=$((BAD + 1)); }
wt()   { printf '  %s!%s %s\n' "$C_YEL" "$C_OFF" "$*"; }
note() { printf '    %s%s%s\n' "$C_DIM" "$*" "$C_OFF"; }

step "kt 环境自检"
dim "工程目录：${KT_ROOT}"

# ---------------------------------------------------------------- 0. 跑的是哪份代码
# 现场最常见的误判：控制机工作区停在旧提交，报的是早已修掉的错误，两边对着不同代码讨论。
printf '\n%s版本与工作区%s\n' "$C_BLU" "$C_OFF"
_rev="$(kt_rev)"
ok "kt v${KT_VERSION} (rev ${_rev})"
_branch="$(git -C "${KT_ROOT}" rev-parse --abbrev-ref HEAD 2>/dev/null || echo '-')"
_origin="$(git -C "${KT_ROOT}" rev-parse --short origin/main 2>/dev/null || echo '-')"
note "分支 ${_branch}    origin/main ${_origin}"
if [[ "${_rev}" == *dirty ]]; then
  wt "工作区有未提交改动 —— 报错可能来自改了一半的代码"
  note "git -C ${KT_ROOT} status --porcelain"
fi
if [[ "${_origin}" != "-" && "${_rev%%+*}" != "${_origin}" ]]; then
  _behind="$(git -C "${KT_ROOT}" rev-list --count "HEAD..origin/main" 2>/dev/null || echo 0)"
  _ahead="$(git -C "${KT_ROOT}" rev-list --count "origin/main..HEAD" 2>/dev/null || echo 0)"
  if [[ "${_behind:-0}" != "0" ]]; then
    wt "落后 origin/main ${_behind} 个提交 —— 先更新再排查"
    note "git fetch origin && git reset --hard origin/main   （不要 git clean，会删掉未入库的台账和清单）"
  fi
  if [[ "${_ahead:-0}" != "0" ]]; then
    wt "本地比 origin/main 多 ${_ahead} 个提交（尚未推送，别人拉不到）"
  fi
fi
if [[ -f "${KT_ROOT}/group_vars/all.yml" ]]; then
  wt "存在旧布局 group_vars/all.yml —— 会被 group_vars/all/ 目录覆盖，不生效"
  note "新版首次执行会自动改名为 all.yml.bak，或手工 mv"
fi
if [[ -f "${KT_GROUPVARS}/00-connection.yml" ]]; then
  ok "连接参数：group_vars/all/00-connection.yml"
else
  ng "缺 group_vars/all/00-connection.yml —— 所有机器都会报 'vault_default_password' is undefined"
  note "请检查 group_vars/all/ 目录完整性"
fi

# ---------------------------------------------------------------- 1. 基础工具
printf '\n%s[1/4] 基础工具%s\n' "$C_BLU" "$C_OFF"
if command -v python3 >/dev/null 2>&1; then
  ok "python3 $(python3 -V 2>&1 | awk '{print $2}')（模块注册表解析用）"
else
  ng "未找到 python3 —— 连 ./kt list 都跑不了"
fi

if command -v ssh >/dev/null 2>&1; then
  ok "ssh 客户端（$(ssh -V 2>&1 | cut -d, -f1)）"
else
  ng "未找到 ssh 客户端"
fi

# 用口令登录节点时，Ansible 靠 sshpass 代替人应答口令提示；
# 缺它时报的是 "you must install the sshpass program"，看着像登录失败，实际是缺工具。
if command -v sshpass >/dev/null 2>&1; then
  ok "sshpass $(sshpass -V 2>&1 | head -n 1 | awk '{print $2}')（口令登录用）"
else
  wt "未找到 sshpass —— 台账里配了口令登录时会直接失败（报 you must install the sshpass program）"
  note "sudo apt-get install -y sshpass   /   sudo dnf install -y sshpass"
  note "只配私钥且 vault_default_password 留空才不需要它（填了口令就会调 sshpass）"
fi

if [[ -x "${KT_ROOT}/bin/skopeo" ]]; then
  ok "skopeo $("${KT_ROOT}/bin/skopeo" --version 2>&1 | awk '{print $3}')（随包内置 bin/skopeo）"
elif command -v skopeo >/dev/null 2>&1; then
  ok "skopeo $(skopeo --version 2>&1 | awk '{print $3}')（系统 PATH，镜像拷贝与多架构处理用）"
else
  wt "未找到 skopeo —— ./kt images copy/sync/原生命令需要它（纯本地 tar 远程 load 可不用）"
  note "可安装系统包：sudo apt-get install -y skopeo / sudo dnf install -y skopeo"
  note "或直接放入静态二进制到 ${KT_ROOT}/bin/skopeo（无需单独安装）"
fi

if command -v ansible-playbook >/dev/null 2>&1; then
  _core="$(ansible_core_version)"
  ok "ansible-playbook：$(command -v ansible-playbook)"
  note "ansible-core ${_core:-未知}"
  if _apy="$(ansible_python)"; then
    note "ansible 使用的解释器：${_apy}"
  else
    wt "找不到能 import ansible 的 python —— 常见于 pipx / pip --user 装到别的版本，不影响 ansible-playbook 运行"
  fi
  if [[ -n "${_core}" ]] && ! _ver_ge "${_core}" 2.15; then
    wt "ansible-core ${_core} 低于要求的 2.15（部分模块参数不兼容）"
  fi
else
  ng "未找到 ansible-playbook —— 先装 ansible-core"
  note "Debian/Ubuntu：python3 -m pip install 'ansible-core>=2.15'"
  note "RHEL/openEuler：python3 -m pip install 'ansible-core>=2.15'"
fi

# ---------------------------------------------------------------- 2. 清单
printf '\n%s[2/4] 主机清单%s\n' "$C_BLU" "$C_OFF"
if [[ -f "${KT_INVENTORY}" ]]; then
  _n="$(grep -cE '^\s+ansible_host:' "${KT_INVENTORY}" 2>/dev/null || true)"
  ok "清单存在：${KT_INVENTORY}"
  note "含 ansible_host 的条目：${_n:-0} 台"
  # 只写在 children 的组里、没写 ansible_host 的主机 —— 这些名字在 Ansible 眼里是真实主机，
  # hosts: all 的 play 会去连它们，netcheck 也会把它们当探测目标。现场踩过：换了机器名却
  # 没清空示例的 worker 名单，结果每条端口规则都挂着十来条「地址解析失败」，看着像全阻塞。
  # 清单可以把主机直接写在组下面（最小写法），所以要把各处的字段合并后再判。
  _ghost="$(python3 -c '
import sys, yaml
d = yaml.safe_load(open(sys.argv[1], encoding="utf-8")) or {}
vars_of = {}

def walk(node):
    if not isinstance(node, dict):
        return
    for h, v in (node.get("hosts") or {}).items():
        cur = vars_of.setdefault(h, {})
        if isinstance(v, dict):
            cur.update(v)
    for sub in (node.get("children") or {}).values():
        walk(sub)

for node in d.values():
    walk(node)

ghost = sorted(h for h, v in vars_of.items()
               if not (v.get("ansible_host") or v.get("netcheck_addr")))
print(" ".join(ghost))
' "${KT_INVENTORY}" 2>/dev/null || true)"
  if [[ -n "${_ghost}" ]]; then
    wt "有 $(wc -w <<<"${_ghost}") 台主机只出现在组里、没写 ansible_host："
    note "${_ghost}"
    note "这些名字会被 check 当成探测目标（报「清单主机无法解析」），hosts: all 的 play 也会去连 → 补 ansible_host，或从组里删掉"
  fi
  if [[ "${KT_INVENTORY}" == *'.example' ]]; then
    wt "当前用的是 .example 模板（示例地址），现场要改成实际地址"
    note "cp inventory/hosts.yml.example inventory/hosts.yml 然后编辑"
  fi
else
  ng "清单不存在：${KT_INVENTORY}"
  note "执行 ./kt init 生成，或按现场手工创建"
fi

# ---------------------------------------------------------------- 3. 登录台账
printf '\n%s[3/4] 加密登录台账%s\n' "$C_BLU" "$C_OFF"
if [[ -f "${KT_VAULT_FILE}" ]]; then
  if head -n 1 "${KT_VAULT_FILE}" | grep -q '^\$ANSIBLE_VAULT;'; then
    ok "台账已加密：${KT_VAULT_FILE}"
  else
    ng "台账不是加密文件（首行应为 \$ANSIBLE_VAULT;1.1;AES256）—— 里面可能有明文口令"
    note "修：./kt vault encrypt"
  fi
  if [[ -n "${KT_VAULT_PASSWORD:-}" ]]; then
    ok "口令来源：环境变量 KT_VAULT_PASSWORD"
  elif [[ -n "${KT_VAULT_PASS_FILE:-}" ]]; then
    ok "口令来源：文件 ${KT_VAULT_PASS_FILE}"
  elif [[ -f "${KT_ROOT}/.vault_pass" ]]; then
    ok "口令来源：./.vault_pass"
  else
    wt "未设置口令来源 —— 每次执行会交互询问一次（只存进程内存，可接受）"
    if [[ -t 0 ]]; then ensure_vault_password; fi
  fi

  # 台账加密了不代表填了东西：空台账会让所有节点在建连阶段一起失败
  _led_rc=0
  ledger_preflight || _led_rc=$?
  case "${_led_rc}" in
    0) ok "台账内容：${KT_LEDGER_MSG}" ;;
    3) wt "台账内容：${KT_LEDGER_MSG}"
       note "补一行 vault_default_become_password（通常与登录口令相同），否则 sudo 会卡住"
       note "Ubuntu 的 ubuntu 账号就是这样：root 无口令，只能登录后 sudo -i，必须给 sudo 口令"
       note "目标机已配 NOPASSWD 免密 sudo 的可以不填" ;;
    4) wt "台账内容：${KT_LEDGER_MSG}"
       note "逐台/按组覆盖过的主机不受影响；没覆盖到的会拿占位口令去登录，报 Permission denied"
       note "要么把 vault_default_* 也改成现场真实值，要么在 vault_credentials 里补全每台" ;;
    1) ng "台账内容是空的 —— 所有节点都会认证失败"
       note "./kt vault edit 填 vault_default_user / vault_default_password / vault_default_become_password"
       note "字段说明见 group_vars/all/vault.yml.example" ;;
    *) wt "台账内容无法判定：${KT_LEDGER_MSG}"
       note "口令对不对、ansible-vault 在不在：./kt vault check" ;;
  esac
  if ((_led_rc != 0)); then
    # 「我明明填了」这类困惑只能靠把解出来的实际内容摆出来解决
    if _led_c="$(ledger_view 2>/dev/null)"; then
      note "解出来的实际内容（口令只显示长度）："
      ledger_mask_dump "${_led_c}"
      note "填在别的文件、没保存、改的是 .example 模板，都能从上面看出来"
    fi
  fi
else
  ng "台账不存在：${KT_VAULT_FILE}"
  note "执行 ./kt vault init 生成，再 ./kt vault edit 填现场凭据"
fi

# ---------------------------------------------------------------- 4. 目录
printf '\n%s[4/4] 输出目录%s\n' "$C_BLU" "$C_OFF"
for _d in logs reports backup; do
  _p="${KT_ROOT}/${_d}"
  if mkdir -p "${_p}" 2>/dev/null && [[ -w "${_p}" ]]; then
    ok "${_d}/ 可写"
  else
    ng "${_d}/ 不可写 —— 报告、备份都会失败"
  fi
done

# ---------------------------------------------------------------- 剧本布局
printf '\n%s[补充] 剧本与配置布局%s\n' "$C_BLU" "$C_OFF"
_stale=""
for _f in "${KT_ROOT}"/roles/*/tasks/main.yml; do
  [[ -f "${_f}" ]] || continue
  # 新布局下 role 只引 check.yml；出现 apply 相关引用就是旧版
  # 只认非注释行：role 的注释里会提到 apply.yml（说明为什么拆开），别误判
  if grep -vE '^[[:space:]]*#' "${_f}" | grep -qE 'apply\.yml|tasks_from:[[:space:]]*apply'; then
    _stale="${_stale} ${_f#${KT_ROOT}/}"
  fi
done
if [[ -n "${_stale}" ]]; then
  ng "role 仍在引用 apply（旧版布局，check 会连 apply 一起解析）：${_stale}"
  note "修：git reset --hard origin/main  然后重跑 ./kt doctor"
else
  ok "role 只引 check.yml；落盘动作在 apply.yml（tags: apply-<模块>）"
fi
if [[ -f "${KT_ROOT}/apply.yml" ]]; then
  ok "apply.yml 存在（落地编排）"
else
  ng "缺少 apply.yml —— apply 分支无法执行"
  note "修：git reset --hard origin/main"
fi
if [[ -f "${KT_ROOT}/group_vars/all.yml" ]]; then
  wt "发现旧路径 group_vars/all.yml —— 同名目录存在时它不会被加载"
  note "下次执行任意命令会自动迁移到 group_vars/all/vars.yml"
fi
if [[ -f "${KT_ROOT}/group_vars/all_vault.yml" ]]; then
  wt "发现旧路径 group_vars/all_vault.yml —— all_vault 不是组名，Ansible 从不加载它"
  note "下次执行任意命令会自动迁移到 group_vars/all/vault.yml"
fi
for _cfg in 00-connection.yml 10-time.yml 20-runtime.yml 30-ports.yml 40-images.yml; do
  if [[ -f "${KT_GROUPVARS}/${_cfg}" ]]; then
    ok "配置文件：group_vars/all/${_cfg}"
  else
    ng "缺少 group_vars/all/${_cfg}"
  fi
done

# ---------------------------------------------------------------- 结论
printf '\n'
if ((BAD == 0)); then
  info "自检通过（${GOOD} 项正常）"
  note "下一步：./kt ping            # 先确认能连上所有节点"
  note "        ./kt check           # 全量体检并生成报告"
else
  warn "发现 ${BAD} 项阻塞，按上面的提示修完再继续"
  if [[ -n "${_stale}" ]]; then
    note "先更新剧本再跑 check：git reset --hard origin/main"
  fi
fi

exit $((BAD > 0 ? 1 : 0))
