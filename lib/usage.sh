#!/usr/bin/env bash
# ============================================================================
# 帮助文本：./k8s-prep -h 出主帮助，./k8s-prep <命令> -h 只出该命令的用法。
# exec / cp / fetch / vault / backup 的用法由各自的 cmd-*.sh 提供，这里转交。
# 只保留三块：用法、参数、示例。
# 只被 source，不单独执行。
# ============================================================================

# 模块表从 modules/registry.yml 现读，避免帮助与注册表脱节
_usage_reg() {
  command -v python3 >/dev/null 2>&1 || return 1
  [[ -r "${K8SPREP_REGISTRY:-}" ]] || return 1
  python3 "$K8SPREP_REGISTRY" "$@" 2>/dev/null
}

_usage_modules_table() {
  local out
  if out="$(_usage_reg list)" && [[ -n "$out" ]]; then
    printf '%s\n' "$out" | sed 's/^/  /'
  else
    printf '  （读不到注册表，用 ./k8s-prep list 查看）\n'
  fi
}

_usage_apply_names() {
  local out
  if out="$(_usage_reg names --apply-only)"; then
    printf '%s' "$(printf '%s' "$out" | tr '\n' ',' | sed 's/,$//')"
  else
    printf '%s' '见模块表「配置」列为 yes 的'
  fi
}

_usage_default_names() {
  local out
  if out="$(_usage_reg names --default-only)"; then
    printf '%s' "$(printf '%s' "$out" | tr '\n' ' ' | sed 's/ *$//')"
  else
    printf '%s' '全部 default 模块'
  fi
}

# ---------------------------------------------------------------- 主帮助
usage_main() {
  cat <<'EOF'
用法: ./k8s-prep <命令> [参数]
      ./k8s-prep <命令> -h       只看该命令的参数

命令:
  init                 初始化：生成 hosts.yml 与加密台账
  list [--long]        列出模块及能力
  doctor               环境自检（ansible / 清单 / 台账 / 目录 / 版本）
  check [模块...]      只读检查，默认全部模块，结束生成报告
  apply <模块>...      落盘配置，改前自动备份到 backup/
  report               重新生成报告（K8SPREP_RUN_ID 指定某一次）
  exec                 批量执行命令
  cp                   批量分发文件
  fetch                批量收集文件
  vault <子命令>       登录台账：init / edit / view / status / check / rekey
  backup <子命令>      备份：list / show / restore
  ping                 登录凭据快速验证
  syntax               仅校验 playbook 语法
  help [命令]          帮助

参数:
  -i, --inventory FILE   主机清单（默认 inventory/hosts.yml）
  -g, --group TARGET     目标主机：组名 / 主机名 / 'bj-test-*' / all
                         排除 'all:!bj-test-ix-node01'，交集 'k8s_master:&bj-test-cpu-*'
  -f, --forks N          并发数
  -e, --extra-vars K=V   追加变量（可重复）
  -t, --tags TAGS        追加 tag
      --no-report        check/apply 后不生成报告
      --dry-run          演练，不改动节点
      --diff             显示文件差异
      --list-hosts       只列出将影响的主机
      --strict           出现阻塞项即非 0 退出
  -v|-vv|-vvv            详细输出
  -h, --help             帮助

示例:
  ./k8s-prep init
  ./k8s-prep check
  ./k8s-prep apply time
  ./k8s-prep exec -g all -a 'ss -lntp'
EOF
}

# ---------------------------------------------------------------- init
usage_init() {
  cat <<'EOF'
用法: ./k8s-prep init

首次初始化，可重复执行：已存在的文件一律不动。

参数: 无（读环境变量）
  K8SPREP_VAULT_PASSWORD / K8SPREP_VAULT_PASS_FILE   非交互提供 Vault 口令

产出:
  inventory/hosts.yml            由 hosts.yml.example 复制，需填主机名与 ansible_host
  group_vars/all/vault.yml       加密登录台账，需 vault edit 填凭据

示例:
  ./k8s-prep init
  ./k8s-prep vault edit
EOF
}

# ---------------------------------------------------------------- list
usage_list() {
  cat <<'EOF'
用法: ./k8s-prep list [--long]

参数:
  --long    每条模块下补一句说明

示例:
  ./k8s-prep list
  ./k8s-prep list --long
EOF
}

# ---------------------------------------------------------------- doctor
usage_doctor() {
  cat <<'EOF'
用法: ./k8s-prep doctor

只读自检，不连节点、不改文件。输出四段：
  1 基础工具（python3 / ssh / sshpass / ansible-core）
  2 主机清单（主机数、缺 ansible_host 的主机）
  3 加密登录台账（加密状态、生效字段、是否还是 CHANGE_ME）
  4 输出目录（logs / reports / backup 可写）

参数: 无

示例:
  ./k8s-prep doctor
EOF
}

# ---------------------------------------------------------------- check
usage_check() {
  cat <<EOF
用法: ./k8s-prep check [模块...] [参数]

只读检查，不写节点配置。

参数:
  模块                    不写=全部模块；可写多个，空格或逗号分隔
  -g, --group TARGET      目标主机
  -i, --inventory FILE    主机清单
  -f, --forks N           并发数
  -e, --extra-vars K=V    追加变量
  -t, --tags TAGS         追加 tag
      --strict            结果为 NO-GO 时非 0 退出
      --no-report         不生成报告
      --list-hosts        只列出将检查的主机
  -v|-vv|-vvv             详细输出

模块:
$(_usage_modules_table)

示例:
  ./k8s-prep check                        # 全部模块，报告在 reports/prep-report-<run_id>.md
  ./k8s-prep check ports,netcheck
  ./k8s-prep check -g bj-test-node01 --strict
EOF
}

# ---------------------------------------------------------------- apply
usage_apply() {
  cat <<EOF
用法: ./k8s-prep apply <模块>[,<模块>...] [参数]

落盘前把原文件备份到 backup/<服务>/<主机>/<run_id>/，还原用 backup restore。

参数:
  模块                    可 apply：$(_usage_apply_names)
  -g, --group TARGET      目标主机
  -i, --inventory FILE    主机清单
  -f, --forks N           并发数
  -e, --extra-vars K=V    追加变量
  -t, --tags TAGS         追加 tag
      --dry-run           演练，不改动节点（可配 --diff）
      --diff              显示文件差异
      --list-hosts        只列出将改动的主机
      --no-report         不生成报告
  -v|-vv|-vvv             详细输出

示例:
  ./k8s-prep apply time
  ./k8s-prep apply hosts,time -g k8s_master
  ./k8s-prep apply runtime --dry-run --diff
EOF
}

# ---------------------------------------------------------------- report
usage_report() {
  cat <<'EOF'
用法: ./k8s-prep report

按当前 run_id 重新汇总报告。check/apply 正常结束时已自动生成；
要重跑历史某一次，用环境变量指定 run_id，否则拿到的是空报告。

参数:
  -i, --inventory FILE    主机清单
  -g, --group TARGET      目标主机
  -v|-vv|-vvv             详细输出

示例:
  ls reports/
  K8SPREP_RUN_ID=20261117-093000 ./k8s-prep report
EOF
}

# ---------------------------------------------------------------- ping
usage_ping() {
  cat <<'EOF'
用法: ./k8s-prep ping [参数]

用 ansible -m ping 验证控制机到节点的登录凭据，比全量 check 快。

参数:
  -g, --group TARGET      目标主机
  -i, --inventory FILE    主机清单
  -v|-vv|-vvv             详细输出（-vvv 看 SSH 认证细节）

示例:
  ./k8s-prep ping
  ./k8s-prep ping -g bj-test-node01 -vvv
EOF
}

# ---------------------------------------------------------------- syntax
usage_syntax() {
  cat <<'EOF'
用法: ./k8s-prep syntax

只做语法校验，不连节点：site.yml 与 apply.yml 各跑一次 --syntax-check。

参数:
  -i, --inventory FILE    主机清单
  -v|-vv|-vvv             详细输出

示例:
  ./k8s-prep syntax
EOF
}

# ---------------------------------------------------------------- help
usage_help() {
  cat <<'EOF'
用法: ./k8s-prep help [命令]

不带参数：主帮助。带命令名：等价于 ./k8s-prep <命令> -h。

示例:
  ./k8s-prep help
  ./k8s-prep help apply
EOF
}

# ---------------------------------------------------------------- 分发
usage_cmd() {
  case "${1:-}" in
    ''|-h|--help|help) usage_main ;;
    init)    usage_init ;;
    list)    usage_list ;;
    doctor)  usage_doctor ;;
    check)   usage_check ;;
    apply)   usage_apply ;;
    report)  usage_report ;;
    ping)    usage_ping ;;
    syntax)  usage_syntax ;;
    exec|cp|fetch|vault|backup)
      # 由各子命令脚本自己维护，不在这里抄第二份
      exec bash "${K8SPREP_ROOT}/lib/cmd-${1}.sh" -h
      ;;
    *)
      printf '%s[ERROR]%s 没有这个命令：%s\n' "${C_RED:-}" "${C_OFF:-}" "$1" >&2
      printf '  全部命令：./k8s-prep -h\n' >&2
      exit 1
      ;;
  esac
}
