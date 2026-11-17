#!/usr/bin/env bash
# ============================================================================
# 帮助文本集中在这里，按「你问的是哪个命令」分别打印。
#
# 之前所有 -h 都落到同一个 usage()，于是 ./k8s-prep apply -h / fetch -h 打印的
# 是同一屏主帮助 —— 用户得自己在二十来个命令里找自己那条，等于没帮上忙。
# 现在的规则：
#   ./k8s-prep -h              主帮助（只有这一种情况出主帮助）
#   ./k8s-prep <命令> -h       只打印该命令的用法；help <命令> 等价
# exec / cp / fetch / vault / backup 的用法由各自的 cmd-*.sh 提供，
# 这里直接转交，保证只维护一份。
#
# 只被 source，不单独执行。
# ============================================================================

# ---------------------------------------------------------------- 小工具
# 模块表直接从 modules/registry.yml 现读，避免帮助里写死的清单跟注册表脱节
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
    printf '  （读不到模块注册表，需要 python3 与 modules/registry.yml；也可用 ./k8s-prep list 查看）\n'
  fi
}

_usage_apply_names() {
  local out
  if out="$(_usage_reg names --apply-only)"; then
    printf '%s' "$(printf '%s' "$out" | tr '\n' ' ' | sed 's/ *$//')"
  else
    printf '%s' '见下面模块表里「配置」列为 yes 的那些'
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

_usage_target_hint() {
  cat <<'EOF'
                             组名    k8s_master          主机名  bj-test-node01
                             通配    'bj-test-*'          全集    all
                             排除    'all:!bj-test-ix-node01'
                             交集    'k8s_master:&bj-test-cpu-*'
EOF
}

# ---------------------------------------------------------------- 主帮助
usage_main() {
  cat <<'EOF'
用法: ./k8s-prep <命令> [选项]
      ./k8s-prep <命令> -h        只看这个命令的用法（推荐）
      ./k8s-prep help <命令>      同上

命令:
  init                 首次初始化：生成 hosts.yml、加密登录台账、安装 collections
  list [--long]        列出所有模块及其检查/配置能力
  doctor               环境自检：ansible / resolvelib / collections / 清单 / 台账 / 版本
  check [模块...]      只读检查（默认跑全部 default 模块），结束后自动生成报告
  apply <模块>...      应用配置（落盘前自动备份到 backup/<服务>/<主机>/<run_id>/）
  report               重新生成汇总报告（配合 K8SPREP_RUN_ID 重跑某一次）
  exec                 批量执行命令（检查、改状态、跑脚本）
  cp                   批量分发文件到节点
  fetch                批量从节点收集文件
  vault <子命令>       登录台账：init / edit / view / status / names / check / rekey / ...
  backup <子命令>      备份管理：list / show / restore
  ping                 连通性与凭据快速验证
  syntax               仅做 playbook 语法校验
  help [命令]          帮助；不带参数等于 ./k8s-prep -h

通用选项:
  -i, --inventory FILE     主机清单（默认 inventory/hosts.yml）
  -g, --group TARGET       目标主机（默认全部主机）：
                             组名    k8s_master          主机名  bj-test-node01
                             通配    'bj-test-*'          全集    all
                             排除    'all:!bj-test-ix-node01'
                             交集    'k8s_master:&bj-test-cpu-*'
  -f, --forks N            并发数（默认 ansible.cfg 的 50）
  -e, --extra-vars K=V     追加变量（可重复）
  -t, --tags TAGS          追加 tag
      --no-report          check/apply 后不生成报告
      --dry-run            演练模式（ansible --check，不改动任何节点）
      --diff               显示文件差异
      --list-hosts         只列出将影响的主机
      --yes                通用高危确认（如数据落位切换）
      --yes-wipe           数据盘初始化确认（apply datadisk 必需）
      --force-reinit       允许 wipefs 清除已有签名（二次高危开关）
      --strict             检查结果为 NO-GO 时直接失败（交接前用）
  -v|-vv|-vvv              详细输出
  -h, --help               本帮助

各命令的选项不一样，别在这里猜：
  ./k8s-prep check -h    ./k8s-prep apply -h     ./k8s-prep init -h
  ./k8s-prep exec -h     ./k8s-prep cp -h        ./k8s-prep fetch -h
  ./k8s-prep vault -h    ./k8s-prep backup -h

Vault 口令（三选一，明文不落盘）:
  1) 不设置 -> 交互询问一次，只存进程内存
  2) export K8SPREP_VAULT_PASSWORD='xxx'
  3) export K8SPREP_VAULT_PASS_FILE=/path/to/file   或   ./.vault_pass (chmod 600)

Collections:
  check 只用 builtin 模块，不装 collection 也能跑；
  apply 的 time / datadisk / datalayout 需要 ansible.posix + community.general。
  init 会先探测 ansible-core / resolvelib 版本组合（已知有不兼容的搭配），再调 galaxy。
  内网或不让装包时，可先只建工程骨架：
      K8SPREP_SKIP_GALAXY=1 ./k8s-prep init
  环境状况一条命令看清：./k8s-prep doctor

典型流程:
  ./k8s-prep init
  ./k8s-prep check                                  # 全量体检，出报告
  ./k8s-prep apply time                             # 只下发时间同步
  ./k8s-prep check datadisk -g bj-test-cpu-master01 # 先看单台磁盘现状
  ./k8s-prep apply datadisk --yes-wipe              # 确认后初始化数据盘
  ./k8s-prep apply datalayout --yes                 # 容器数据落到数据盘
  ./k8s-prep exec -g all -a 'ss -lntp | head'       # 批量执行
  ./k8s-prep cp ./local.conf /etc/foo.conf -g k8s_master
EOF
}

# ---------------------------------------------------------------- init
usage_init() {
  cat <<'EOF'
用法: ./k8s-prep init [选项]

首次初始化。可重复执行：已经存在的文件一律不动，只补缺的那几样。

  1. inventory/hosts.yml         由 hosts.yml.example 生成 —— 填 IP / 分组 / 数据盘设备
  2. group_vars/all/vault.yml    由模板生成并用 Vault 口令加密 —— 填现场账号
  3. collections                 ansible-galaxy collection install -r requirements.yml

这一步只依赖 python3 和 ansible-vault，不连节点、不改任何机器。

选项:
  -i, --inventory FILE   清单路径（只用于提示，init 不会覆盖已存在的清单）

环境变量:
  K8SPREP_VAULT_PASSWORD / K8SPREP_VAULT_PASS_FILE
                         非交互提供 Vault 口令；不设则由 ansible-vault 询问
  K8SPREP_SKIP_GALAXY=1  只建工程骨架，不装 collections（内网 / 离线现场）
  K8SPREP_FORCE_GALAXY=1 跳过已知不兼容的版本组合预检，强行安装

执行完的下一步:
  ./k8s-prep vault edit      填现场凭据（账号 / 口令 / 提权口令或私钥）
  ./k8s-prep vault status    确认台账里到底有哪些字段生效
  ./k8s-prep ping            验证控制机到节点的登录
  ./k8s-prep check           全量体检

示例:
  ./k8s-prep init
  K8SPREP_SKIP_GALAXY=1 ./k8s-prep init
EOF
}

# ---------------------------------------------------------------- list
usage_list() {
  cat <<'EOF'
用法: ./k8s-prep list [--long]

列出 modules/registry.yml 里注册的模块，以及每个模块的能力：

  模块     名字      检查  配置  默认  风险
  time     时区...   yes   yes   yes   low

  --long   每行下面再补一句这个模块具体查什么、改什么

只看能落地配置的模块：看「配置」列为 yes 的那些。
不装 ansible 也能用（只依赖 python3）。

示例:
  ./k8s-prep list
  ./k8s-prep list --long
EOF
}

# ---------------------------------------------------------------- doctor
usage_doctor() {
  cat <<'EOF'
用法: ./k8s-prep doctor

环境自检，只读：不连节点、不改文件，也不要求台账已经配好 ——
最常见的卡点（没装 ansible、台账空、清单没填）恰恰要在这一步就看清。

输出分七段：
  1. ansible-core 版本、被调用的 python 解释器（识别 apt 与 pip 双份安装）
  2. resolvelib 与 ansible-galaxy 是否配套（find_matches() 那类报错的根因）
  3. collections：ansible.posix / community.general / sshpass
  4. inventory/hosts.yml：主机数、分组、ansible_host 是否齐全
  5. 登录台账：加密状态、实际生效的字段（口令只显示长度）、预检判定
  6. 输出目录：logs/ reports/ backup/ 是否可写
  7. 工作区版本：分支、origin/main、落后多少提交、本地改动、旧布局残留

不接受任何选项，输出可以直接整段贴出来排查。

示例:
  ./k8s-prep doctor
EOF
}

# ---------------------------------------------------------------- check
usage_check() {
  cat <<EOF
用法: ./k8s-prep check [模块...] [选项]

只读检查。全程不写任何节点的配置文件；探针读 root 文件时会提权，但只读。

不带模块：跑全部 default 模块（$( _usage_default_names )）。
写模块：只跑这些，空格或逗号分隔都行。

模块（./k8s-prep list --long 看详细说明）:
$(_usage_modules_table)

选项:
  -g, --group TARGET       目标主机（默认全部主机）：
$(_usage_target_hint)
  -i, --inventory FILE     主机清单（默认 inventory/hosts.yml）
  -f, --forks N            并发数
  -e, --extra-vars K=V     追加变量
  -t, --tags TAGS          追加 tag
      --strict             结果为 NO-GO 时以非 0 退出（交接 / 流水线用）
      --no-report          结束后不生成报告
      --list-hosts         只列出将检查的主机
  -v|-vv|-vvv              详细输出

产出:
  reports/prep-report-<run_id>.md   汇总报告（默认自动生成）
  logs/check-<run_id>.log           完整输出

示例:
  ./k8s-prep check
  ./k8s-prep check time,dns
  ./k8s-prep check datadisk -g bj-test-cpu-master01
  ./k8s-prep check -g 'all:!bj-test-ix-node01' --strict
EOF
}

# ---------------------------------------------------------------- apply
usage_apply() {
  cat <<EOF
用法: ./k8s-prep apply <模块>[,<模块>...] [选项]

只改必要的配置。每个文件落盘前，原样文件先进
  backup/<服务>/<主机>/<run_id>/
同目录写 MANIFEST.txt（来源主机 / 原路径 / 时间 / 模块）。
还原：./k8s-prep backup restore <服务> [run_id] --yes

可 apply 的模块: $(_usage_apply_names)
其余模块只做检查，用 check。

选项:
  -g, --group TARGET       目标主机（默认全部主机）：
$(_usage_target_hint)
  -i, --inventory FILE     主机清单
  -f, --forks N            并发数
  -e, --extra-vars K=V     追加变量
  -t, --tags TAGS          追加 tag
      --dry-run            演练：只报将要改什么，不落盘（可与 --diff 同用）
      --diff               显示文件差异
      --list-hosts         只列出将改动的主机
      --no-report          结束后不生成报告
      --yes                通用高危确认（apply datalayout 必需）
      --yes-wipe           数据盘整盘初始化确认（apply datadisk 必需）
      --force-reinit       允许 wipefs 清除已有分区签名（第二道确认）
  -v|-vv|-vvv              详细输出

依赖:
  apply datadisk / datalayout 需要 ansible.posix + community.general；
  apply hosts / time / runtime / dns 只用 builtin，没有 collection 也能跑。
  缺 collection 时先 ./k8s-prep init 或 ansible-galaxy collection install -r requirements.yml

示例:
  ./k8s-prep apply time
  ./k8s-prep apply time,dns -g k8s_worker
  ./k8s-prep apply datadisk --yes-wipe -g bj-test-node03    # 先灰度单台
  ./k8s-prep apply datalayout --yes --dry-run --diff
  ./k8s-prep apply runtime --no-report
EOF
}

# ---------------------------------------------------------------- report
usage_report() {
  cat <<'EOF'
用法: ./k8s-prep report

把一次执行的采集结果重新汇总成 reports/prep-report-<run_id>.md。

check / apply 正常结束时默认已经生成报告（--no-report 才会跳过），
所以单独跑 report 一般是为了补一份、或换了模板重排。

run_id 默认取当前时间，重跑历史某一次必须显式指定，否则拿到的是空报告：

  ls reports/                                  # 看有哪些 run
  K8SPREP_RUN_ID=20261117-093000 ./k8s-prep report

选项: -i 清单 / -g 目标主机 / -v 详细输出（其余通用选项对 report 无意义）

示例:
  K8SPREP_RUN_ID=20261117-093000 ./k8s-prep report
EOF
}

# ---------------------------------------------------------------- ping
usage_ping() {
  cat <<'EOF'
用法: ./k8s-prep ping [选项]

用 ansible -m ping 验证「控制机 -> 节点」的登录凭据，比全量 check 快得多，
账号 / 口令 / 提权口令不对时先用它定位。

执行前会先过一遍台账预检（缺字段、CHANGE_ME 占位值、缺 sshpass 都会直接说清楚，
不会甩一个 Missing sudo password）。

选项:
  -g, --group TARGET   目标主机（默认全部主机，写法同 check）
  -i, --inventory FILE 主机清单
  -v|-vv|-vvv          详细输出（-vvv 能看到 SSH 认证细节）

示例:
  ./k8s-prep ping
  ./k8s-prep ping -g bj-test-node01
  ./k8s-prep ping -g k8s_worker -vvv
EOF
}

# ---------------------------------------------------------------- syntax
usage_syntax() {
  cat <<'EOF'
用法: ./k8s-prep syntax

只做语法校验，不连任何节点：
  site.yml   检查侧（check）剧本
  apply.yml  落地侧（apply）剧本
各跑一次 ansible-playbook --syntax-check，并顺带检查 apply 需要的 collection 是否到位
（缺 collection 只会在真正执行 datadisk / datalayout 时才炸，这里提前拦）。

改完 role 或 YAML 先跑这个，比直接 check 快。

选项: -i 清单 / -v 详细输出

示例:
  ./k8s-prep syntax
EOF
}

# ---------------------------------------------------------------- help
usage_help() {
  cat <<'EOF'
用法: ./k8s-prep help [命令]

不带参数：打印主帮助。
带命令名：等价于 ./k8s-prep <命令> -h。

示例:
  ./k8s-prep help
  ./k8s-prep help apply
  ./k8s-prep help exec
EOF
}

# ---------------------------------------------------------------- 分发
# $1 = 命令名；空 = 主帮助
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
      # 用法由各子命令脚本自己维护，转交过去，别在这里抄第二份
      exec bash "${K8SPREP_ROOT}/lib/cmd-${1}.sh" -h
      ;;
    *)
      printf '%s[ERROR]%s 没有这个命令：%s\n' "${C_RED:-}" "${C_OFF:-}" "$1" >&2
      printf '  全部命令：./k8s-prep -h\n' >&2
      printf '  单个命令：./k8s-prep help <命令>\n' >&2
      exit 1
      ;;
  esac
}
