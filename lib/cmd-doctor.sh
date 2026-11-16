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
printf '\n%s[2/5] Ansible Collections（只有 apply 需要）%s\n' "$C_BLU" "$C_OFF"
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

# ---------------------------------------------------------------- 剧本引用方式
printf '\n%s[补充] 剧本引用方式%s\n' "$C_BLU" "$C_OFF"
_stale=""
for _f in "${K8SPREP_ROOT}"/roles/*/tasks/main.yml; do
  [[ -f "${_f}" ]] || continue
  if grep -qE '^- import_tasks: apply\.yml' "${_f}"; then
    _stale="${_stale} ${_f#${K8SPREP_ROOT}/}"
  fi
done
if [[ -n "${_stale}" ]]; then
  ng "仍是旧版静态引用（check 会连 apply.yml 一起解析）：${_stale}"
  note "修：git reset --hard origin/main  然后重跑 ./k8s-prep doctor"
else
  ok "role 用 include_tasks 动态引入 → check 不受 collection 影响"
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
