#!/usr/bin/env bash
# ============================================================================
# 环境自检：把「这台控制机能不能跑 k8s-prep」一次性说清。
#
# 为什么需要：现场九成的卡点都不是 playbook 写错，而是环境不对——
# ansible-core / resolvelib 版本组合、collection 没装、清单或台账没生成、
# 密码登录被 sshd 关掉。这些用一条命令查完，比让人去读堆栈快得多。
#
# 只读：不解密台账、不改任何文件。
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source ./lib/common.sh

BAD=0
GOOD=0
MISS_COLL=""
ok()   { printf '  %s✓%s %s\n' "$C_GRN" "$C_OFF" "$*"; GOOD=$((GOOD + 1)); }
ng()   { printf '  %s✗%s %s\n' "$C_RED" "$C_OFF" "$*"; BAD=$((BAD + 1)); }
wt()   { printf '  %s!%s %s\n' "$C_YEL" "$C_OFF" "$*"; }
note() { printf '    %s%s%s\n' "$C_DIM" "$*" "$C_OFF"; }

step "k8s-prep 环境自检"
dim "工程目录：${K8SPREP_ROOT}"

# ---------------------------------------------------------------- 0. 跑的是哪份代码
# 现场最常见的误判：控制机工作区停在旧提交，报的是早已修掉的错误，两边对着不同代码讨论。
printf '\n%s版本与工作区%s\n' "$C_BLU" "$C_OFF"
_rev="$(k8s_prep_rev)"
ok "k8s-prep v${K8SPREP_VERSION} (rev ${_rev})"
_branch="$(git -C "${K8SPREP_ROOT}" rev-parse --abbrev-ref HEAD 2>/dev/null || echo '-')"
_origin="$(git -C "${K8SPREP_ROOT}" rev-parse --short origin/main 2>/dev/null || echo '-')"
note "分支 ${_branch}    origin/main ${_origin}"
if [[ "${_rev}" == *dirty ]]; then
  wt "工作区有未提交改动 —— 报错可能来自改了一半的代码"
  note "git -C ${K8SPREP_ROOT} status --porcelain"
fi
if [[ "${_origin}" != "-" && "${_rev%%+*}" != "${_origin}" ]]; then
  _behind="$(git -C "${K8SPREP_ROOT}" rev-list --count "HEAD..origin/main" 2>/dev/null || echo 0)"
  _ahead="$(git -C "${K8SPREP_ROOT}" rev-list --count "origin/main..HEAD" 2>/dev/null || echo 0)"
  if [[ "${_behind:-0}" != "0" ]]; then
    wt "落后 origin/main ${_behind} 个提交 —— 先更新再排查"
    note "git fetch origin && git reset --hard origin/main   （不要 git clean，会删掉未入库的台账和清单）"
  fi
  if [[ "${_ahead:-0}" != "0" ]]; then
    wt "本地比 origin/main 多 ${_ahead} 个提交（尚未推送，别人拉不到）"
  fi
fi
if [[ -f "${K8SPREP_ROOT}/group_vars/all.yml" ]]; then
  wt "存在旧布局 group_vars/all.yml —— 会被 group_vars/all/ 目录覆盖，不生效"
  note "新版首次执行会自动改名为 all.yml.bak，或手工 mv"
fi
if [[ -f "${K8SPREP_GROUPVARS}/vars.yml" ]]; then
  ok "参数文件：group_vars/all/vars.yml"
else
  ng "缺 group_vars/all/vars.yml —— 所有机器都会报 'vault_default_password' is undefined"
  note "执行 ./k8s-prep init，或从旧布局升级（git fetch && git reset --hard origin/main 会自动迁移）"
fi

# ---------------------------------------------------------------- 1. 基础工具
printf '\n%s[1/5] 基础工具%s\n' "$C_BLU" "$C_OFF"
if command -v python3 >/dev/null 2>&1; then
  ok "python3 $(python3 -V 2>&1 | awk '{print $2}')（模块注册表解析用）"
else
  ng "未找到 python3 —— 连 ./k8s-prep list 都跑不了"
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

if command -v ansible-playbook >/dev/null 2>&1; then
  _core="$(ansible_core_version)"
  _res="$(resolvelib_version)"
  ok "ansible-playbook：$(command -v ansible-playbook)"
  note "ansible-core ${_core:-未知}    resolvelib ${_res:-未安装}"
  if _apy="$(ansible_python)"; then
    note "ansible 使用的解释器：${_apy}"
  else
    wt "找不到能 import ansible 的 python —— 集合检查会退化成按 collection 名判断"
    note "常见于 pipx / pip --user 装到别的版本，不影响 ansible-playbook 运行"
  fi
  # 同名包被两处安装覆盖时，只看版本号会得出错误结论（现场真实踩过：
  # 探测说 resolvelib 0.8.1，报错却是 1.1 才有的 identifier），所以把文件路径也打出来。
  _gpy="$(galaxy_python 2>/dev/null || echo '未知')"
  note "ansible-galaxy 解释器：${_gpy}"
  _rprobe="$(resolvelib_probe)"
  if [[ -n "${_rprobe}" ]]; then
    note "resolvelib 实际加载：${_rprobe%%$'\t'*}  ${_rprobe#*$'\t'}"
  fi
  if [[ -n "${_core}" && -n "${_res}" ]] \
     && _ver_ge "${_res}" 1.1 && ! _ver_ge "${_core}" 2.18; then
    wt "ansible-core < 2.18 配 resolvelib >= 1.1：ansible-galaxy 会报 find_matches() 错误"
    note "修法：pip3 install 'resolvelib>=0.5.3,<1.1'  或  pip3 install -U 'ansible-core>=2.18'"
  fi
  _core_major="$(printf '%s' "${_core:-0}" | cut -d. -f1-2)"
  if [[ -n "${_core}" ]] && ! _ver_ge "${_core}" 2.15; then
    wt "ansible-core ${_core} 低于要求的 2.15（部分模块参数不兼容）"
  fi
else
  ng "未找到 ansible-playbook —— 先装 ansible-core"
  note "Debian/Ubuntu：python3 -m pip install 'ansible-core>=2.15'"
  note "RHEL/openEuler：python3 -m pip install 'ansible-core>=2.15'"
fi

# ---------------------------------------------------------------- 2. collections
printf '\n%s[2/5] Ansible Collections（只有 apply datadisk / datalayout 需要）%s\n' "$C_BLU" "$C_OFF"
_rc=0
_st="$(collection_modules_status ${K8SPREP_APPLY_MODULES})" || _rc=$?
if ((_rc == 2)); then
  wt "无法判定：python3 里 import ansible 失败（ansible 可能装在别的解释器或虚拟环境里）"
  note "手动确认：ansible-galaxy collection list | grep -E 'ansible\\.posix|community\\.general'"
  note "或直接用 ansible-playbook 所在解释器：head -1 \$(command -v ansible-playbook)"
else
  while IFS=$'\t' read -r _m _flag; do
    [[ -n "${_m}" ]] || continue
    if [[ "${_flag}" == "1" ]]; then
      ok "${_m}"
    else
      wt "缺 ${_m}"
      MISS_COLL="${MISS_COLL} ${_m}"
    fi
  done <<< "${_st}"
  MISS_COLL="${MISS_COLL# }"
  if [[ -z "${MISS_COLL}" ]]; then
    ok "apply 所需模块齐全"
  else
    collections_hint "${MISS_COLL}"
    note "注意：check 不依赖这些模块，现在就可以先跑 ./k8s-prep check"
  fi
fi

# ---------------------------------------------------------------- 3. 清单
printf '\n%s[3/5] 主机清单%s\n' "$C_BLU" "$C_OFF"
if [[ -f "${K8SPREP_INVENTORY}" ]]; then
  _n="$(grep -cE '^\s+ansible_host:' "${K8SPREP_INVENTORY}" 2>/dev/null || true)"
  ok "清单存在：${K8SPREP_INVENTORY}"
  note "含 ansible_host 的条目：${_n:-0} 台"
  # 只写在 children 的组里、没写 ansible_host 的主机 —— 这些名字在 Ansible 眼里是真实主机，
  # hosts: all 的 play 会去连它们，netcheck 也会把它们当探测目标。现场踩过：换了机器名却
  # 没清空示例的 worker 名单，结果每条端口规则都挂着十来条「地址解析失败」，看着像全阻塞。
  _ghost="$(python3 -c '
import sys, yaml
d = yaml.safe_load(open(sys.argv[1], encoding="utf-8")) or {}
allv = d.get("all") or {}
decl = allv.get("hosts") or {}
names = set(decl)
for _g, _v in (allv.get("children") or {}).items():
    names |= set((_v or {}).get("hosts") or {})
ghost = [h for h in names
         if not ((decl.get(h) or {}).get("ansible_host")
                 or (decl.get(h) or {}).get("netcheck_addr"))]
print(" ".join(sorted(ghost)))
' "${K8SPREP_INVENTORY}" 2>/dev/null || true)"
  if [[ -n "${_ghost}" ]]; then
    wt "有 $(wc -w <<<"${_ghost}") 台主机只出现在组里、没写 ansible_host："
    note "${_ghost}"
    note "这些名字会被 check 当成探测目标（报「清单主机无法解析」），hosts: all 的 play 也会去连 → 补 ansible_host，或从组里删掉"
  fi
  if [[ "${K8SPREP_INVENTORY}" == *'.example' ]]; then
    wt "当前用的是 .example 模板（10.0.0.x 手册地址），现场要改成实际地址"
    note "cp inventory/hosts.yml.example inventory/hosts.yml 然后编辑"
  fi
else
  ng "清单不存在：${K8SPREP_INVENTORY}"
  note "执行 ./k8s-prep init 生成，或按现场手工创建"
fi

# ---------------------------------------------------------------- 4. 登录台账
printf '\n%s[4/5] 加密登录台账%s\n' "$C_BLU" "$C_OFF"
if [[ -f "${K8SPREP_VAULT_FILE}" ]]; then
  if head -n 1 "${K8SPREP_VAULT_FILE}" | grep -q '^\$ANSIBLE_VAULT;'; then
    ok "台账已加密：${K8SPREP_VAULT_FILE}"
  else
    ng "台账不是加密文件（首行应为 \$ANSIBLE_VAULT;1.1;AES256）—— 里面可能有明文口令"
    note "修：./k8s-prep vault encrypt"
  fi
  if [[ -n "${K8SPREP_VAULT_PASSWORD:-}" ]]; then
    ok "口令来源：环境变量 K8SPREP_VAULT_PASSWORD"
  elif [[ -n "${K8SPREP_VAULT_PASS_FILE:-}" ]]; then
    ok "口令来源：文件 ${K8SPREP_VAULT_PASS_FILE}"
  elif [[ -f "${K8SPREP_ROOT}/.vault_pass" ]]; then
    ok "口令来源：./.vault_pass"
  else
    wt "未设置口令来源 —— 每次执行会交互询问一次（只存进程内存，可接受）"
    if [[ -t 0 ]]; then ensure_vault_password; fi
  fi

  # 台账加密了不代表填了东西：空台账会让所有节点在建连阶段一起失败
  _led_rc=0
  ledger_preflight || _led_rc=$?
  case "${_led_rc}" in
    0) ok "台账内容：${K8SPREP_LEDGER_MSG}" ;;
    3) wt "台账内容：${K8SPREP_LEDGER_MSG}"
       note "补一行 vault_default_become_password（通常与登录口令相同），否则 sudo 会卡住"
       note "Ubuntu 的 ubuntu 账号就是这样：root 无口令，只能登录后 sudo -i，必须给 sudo 口令"
       note "目标机已配 NOPASSWD 免密 sudo 的可以不填" ;;
    1) ng "台账内容是空的 —— 所有节点都会认证失败"
       note "./k8s-prep vault edit 填 vault_default_user / vault_default_password / vault_default_become_password"
       note "字段说明见 group_vars/all/vault.yml.example" ;;
    *) wt "台账内容无法判定：${K8SPREP_LEDGER_MSG}"
       note "口令对不对、ansible-vault 在不在：./k8s-prep vault check" ;;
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
  ng "台账不存在：${K8SPREP_VAULT_FILE}"
  note "执行 ./k8s-prep vault init 生成，再 ./k8s-prep vault edit 填现场凭据"
fi

# ---------------------------------------------------------------- 5. 目录
printf '\n%s[5/5] 输出目录%s\n' "$C_BLU" "$C_OFF"
for _d in logs reports backup; do
  _p="${K8SPREP_ROOT}/${_d}"
  if mkdir -p "${_p}" 2>/dev/null && [[ -w "${_p}" ]]; then
    ok "${_d}/ 可写"
  else
    ng "${_d}/ 不可写 —— 报告、备份都会失败"
  fi
done

# ---------------------------------------------------------------- 剧本布局
printf '\n%s[补充] 剧本与配置布局%s\n' "$C_BLU" "$C_OFF"
_stale=""
for _f in "${K8SPREP_ROOT}"/roles/*/tasks/main.yml; do
  [[ -f "${_f}" ]] || continue
  # 新布局下 role 只引 check.yml；出现 apply 相关引用就是旧版
  # 只认非注释行：role 的注释里会提到 apply.yml（说明为什么拆开），别误判
  if grep -vE '^[[:space:]]*#' "${_f}" | grep -qE 'apply\.yml|tasks_from:[[:space:]]*apply'; then
    _stale="${_stale} ${_f#${K8SPREP_ROOT}/}"
  fi
done
if [[ -n "${_stale}" ]]; then
  ng "role 仍在引用 apply（旧版布局，check 会连 apply 一起解析）：${_stale}"
  note "修：git reset --hard origin/main  然后重跑 ./k8s-prep doctor"
else
  ok "role 只引 check.yml；落盘动作在 apply.yml（tags: apply-<模块>）"
fi
if [[ -f "${K8SPREP_ROOT}/apply.yml" ]]; then
  ok "apply.yml 存在（落地编排）"
else
  ng "缺少 apply.yml —— apply 分支无法执行"
  note "修：git reset --hard origin/main"
fi
if [[ -f "${K8SPREP_ROOT}/group_vars/all.yml" ]]; then
  wt "发现旧路径 group_vars/all.yml —— 同名目录存在时它不会被加载"
  note "下次执行任意命令会自动迁移到 group_vars/all/vars.yml"
fi
if [[ -f "${K8SPREP_ROOT}/group_vars/all_vault.yml" ]]; then
  wt "发现旧路径 group_vars/all_vault.yml —— all_vault 不是组名，Ansible 从不加载它"
  note "下次执行任意命令会自动迁移到 group_vars/all/vault.yml"
fi
if [[ -f "${K8SPREP_GROUPVARS}/vars.yml" ]]; then
  ok "参数文件：group_vars/all/vars.yml"
else
  ng "缺少 group_vars/all/vars.yml —— 全部策略参数都会缺失"
  note "修：git reset --hard origin/main"
fi

# ---------------------------------------------------------------- 结论
printf '\n'
if ((BAD == 0)); then
  info "自检通过（${GOOD} 项正常）"
  note "下一步：./k8s-prep ping            # 先确认能连上所有节点"
  note "        ./k8s-prep check           # 全量体检并生成报告"
else
  warn "发现 ${BAD} 项阻塞，按上面的提示修完再继续"
  if [[ -n "${_stale}" ]]; then
    note "先更新剧本再跑 check：git reset --hard origin/main"
  elif [[ -n "${MISS_COLL}" ]]; then
    note "只跑 check 的话可以先跳过 collection 问题：./k8s-prep check"
  fi
fi

exit $((BAD > 0 ? 1 : 0))
