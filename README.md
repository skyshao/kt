# k8s-prep — K8s 安装前置检查与配置工具

面向交付工程师的**批量前置工具**：K8s 用 KubeKey 部署，这个工具负责把部署**之前**那堆"每台机器都得看一眼"的依赖与前置工作做扎实，并在交接前出一份能签字的检查报告。

## 它做什么 / 不做什么

| 做 | 不做 |
| --- | --- |
| 节点互通：加密登录台账 + 批量下发命令/文件 | **不打通节点间 SSH 互信**，不改任何节点的 sshd 配置 |
| 系统时区、时间同步的检查与配置 | 不安装 K8s、不装 containerd/kubelet、不 `kk create cluster` |
| 数据盘：查是否已格式化/已挂载/是否系统盘，可选初始化挂载 | 不碰 swap、内核模块、`ip_forward`、`bridge-nf-call-iptables`（KubeKey 自己会做） |
| 容器数据落位：/var/lib/{containerd,docker,kubelet} 方案评估与落地 | 不安装依赖包（按约定**只检查不安装**，输出缺失清单） |
| 依赖包检查、运行时检查、DNS 检查、端口检查 | 不改 SELinux / 防火墙策略（只提示，避免与客户安全基线冲突） |
| 改任何配置前自动备份到 `backup/<服务>/<主机>/<run_id>/` | 不迁移/删除业务数据 |

## 三个文件、五条命令

```bash
# 0) 首次：生成清单与加密台账、装 collections
./k8s-prep init
vim inventory/hosts.yml        # 填 IP、分组、数据盘设备
./k8s-prep vault edit          # 填账号口令（加密台账）
./k8s-prep doctor              # 环境不对时先看这个：版本 / collections / 清单 / 台账

# 1) 体检：只读，不动机器
./k8s-prep check
#    收尾会打一屏概览：哪台通过、哪台不通过、各自几条阻塞
#    主机            地址             通过  告警  阻塞  结论
#    bj-test-node01  192.168.136.131    58     2     0  通过
#    bj-test-node02  192.168.136.132    56     2     2  不通过
less reports/prep-report-*.md  # 明细：GO / NO-GO、逐条阻塞项与处置建议

# 2) 按需落地（每次改前自动备份）
./k8s-prep apply time
./k8s-prep apply datadisk --yes-wipe -g bj-test-cpu-master01   # 先灰度一台
./k8s-prep apply hosts,dns

# 3) 交接前复核：任何阻塞项直接失败
./k8s-prep check --strict

# 随手用：批量执行 / 分发 / 收集
#   选机器统一用 -g（只能用它：组名 / 主机名 / 通配 / all，也支持 :& 交集、:! 排除）
./k8s-prep exec -g all -a 'ss -lntp'
./k8s-prep exec -g k8s_master -b -a 'ss -lntp'                 # 只主节点，-b 提权
./k8s-prep exec -g 'all:!bj-test-ix-node01' -a 'uptime'         # 排除某台
./k8s-prep cp ./local.conf /etc/foo.conf -g k8s_master -b
./k8s-prep fetch /etc/containerd/config.toml -g all -b
```

## 命令

```
init        初始化工程（清单 + 加密台账 + collections）
doctor      环境自检：ansible 版本、collections、清单、台账，逐项给结论
list        列出模块（--long 带说明）
check       只读检查，默认跑全部模块并生成报告
apply       应用配置（落盘前先备份）
report      单独生成报告
exec        批量执行命令
cp / fetch  批量分发 / 收集文件
vault       台账：init / edit / view / names / check / rekey / encrypt / decrypt
backup      list / show / restore
ping        凭据连通性快速验证
syntax      仅校验 playbook 语法
help        帮助（等价于 ./k8s-prep -h）
```

常用选项：`-g` 指定主机、`-f` 并发、`--dry-run` 演练、`--list-hosts` 只看清单、
`--strict` 阻塞即失败、`--yes-wipe` 数据盘确认、`--yes` 通用高危确认。

每个命令的选项不一样，用 `./k8s-prep <命令> -h` 看它自己的说明（`./k8s-prep -h` 才是总览）：

```bash
./k8s-prep apply -h     # apply 能改哪些模块、--yes-wipe/--force-reinit 什么时候要
./k8s-prep check -h     # 当前模块清单、--strict 的语义、报告落在哪
./k8s-prep exec -h      # 批量执行 + cp/fetch 的用法与区别
```

## 模块

| 模块 | 检查 | 配置 | 说明 |
| --- | :---: | :---: | --- |
| `connectivity` | ✓ | — | 台账覆盖率、凭据可用性、OS/架构/Python、SSH 策略、节点间可达性 |
| `hosts` | ✓ | ✓ | 主机名规范、/etc/hosts 全节点解析（KubeKey 按 hostname 组集群） |
| `time` | ✓ | ✓ | 时区、NTP 服务、同步状态、时钟偏移；可下发 chrony |
| `datadisk` | ✓ | ✓ | 是否已格式化/已挂载/系统盘/容量；整盘 LVM 或直建文件系统 |
| `datalayout` | ✓ | ✓ | 容器数据落位：native / bind / symlink 三方案评估与落地 |
| `deps` | ✓ | — | K8s 依赖只检查不安装，输出缺失清单与安装建议 |
| `runtime` | ✓ | ✓ | containerd / docker 版本、cgroup driver、仓库信任、sandbox 镜像 |
| `dns` | ✓ | ✓ | resolv.conf 是否被 stub 接管、nameserver 可达性、仓库域名解析 |
| `ports` | ✓ | — | K8s 端口占用、防火墙放行、NodePort 与本地端口范围冲突 |
| `netcheck` | ✓ | — | 节点间端口连通性：按端口需求表逐条验路径，区分「端口没启动」与「被 DROP」 |

新增模块 = 加一个 `roles/<name>/`（`tasks/check.yml` + 可选 `tasks/apply.yml` + `files/*_probe.sh`）+ 在 `modules/registry.yml` 注册一行，主脚本自动识别。

## 登录台账（不打通互信）

`group_vars/all/vault.yml`（ansible-vault 加密）里按三层维护：

```yaml
vault_default_user: root            # 1) 默认账号
vault_default_password: "..."

vault_group_credentials:            # 2) 按组覆盖
  gpu_ascend: { user: admin, password: "...", become_password: "...", port: 2222 }

vault_credentials:                  # 3) 按主机覆盖（优先级最高）
  bj-test-npu-910c-node01: { user: root, password: "..." }
```

控制机用台账里的凭据直连每台节点，**目标机 sshd 配置一行不改**，节点之间的互信状态与交付前完全一致。KubeKey 自身也是靠 `config-sample.yaml` 里的账号信息登录节点，不需要节点互信。

三个字段各有各的用途，别混：`user` 是 ssh 登录账号，`password` 是 ssh 登录口令（需控制机装 `sshpass`），`become_password` 是 sudo 提权口令（Ansible 走非交互 sudo，喂不进去就报 `Missing sudo password`）。

Ubuntu 默认是「root 无口令、只有 `ubuntu` 账号 + `sudo -i`」，这种机器要写成：

```yaml
vault_default_user: ubuntu
vault_default_password: "Admin@120"          # 登录用
vault_default_become_password: "Admin@120"   # sudo 用（就是 sudo -i 时手输的口令）
```

不能写成 `user: root`：Ubuntu 的 sshd 默认 `PermitRootLogin prohibit-password`，root 既无口令也不许口令登录，报的是 `Permission denied`。`become` 开关不用配，`vars.yml` 会按登录账号是否 root 自动判定。详见 `docs/01` §3.6。

Vault 口令不落盘：交互输入只存进程内存，通过可执行 `vault-pass-client.sh` 传给 Ansible。也支持 `export K8SPREP_VAULT_PASSWORD=...`（流水线）或 `K8SPREP_VAULT_PASS_FILE=/path`。

## 备份

任何 `apply` 在改文件前，把原文件拉回控制机：

```
backup/<服务>/<主机名>/<run_id>/<文件的绝对路径>
backup/time/bj-test-cpu-master01/20261114-093000/etc/chrony.conf
backup/time/bj-test-cpu-master01/20261114-093000/MANIFEST.txt
```

```bash
./k8s-prep backup list
./k8s-prep backup show time
./k8s-prep backup restore time 20261114-093000          # 预览
./k8s-prep backup restore time 20261114-093000 --yes    # 回滚
```

## 目录

```
k8s-prep/            主入口
site.yml             体检编排：一个模块一个 play，tag 即模块名（全 builtin，不依赖 collection）
apply.yml            落地编排：tag 为 apply-<模块>，只在 apply 时用
play-report.yml      汇总报告 play（上面两个共用）
modules/registry.yml 模块注册表（新增能力只改这里 + 加 role）
lib/                 common.sh / registry.py / cmd-*.sh / tasks/*.yml（probe、备份、结论）
roles/<module>/      tasks/{check,apply}.yml、files/*_probe.sh、templates/
group_vars/all/      vars.yml（参数）、vault.yml（加密台账，不入库）
inventory/           hosts.yml（现场清单）
backup/ reports/ logs/  运行产物（按服务 / run_id 分目录）
```

> `group_vars/all/` 是**目录**不是 `all.yml` 文件：Ansible 只按组名加载 `group_vars/<组名>.yml`，
> 早先放在 `group_vars/all_vault.yml` 的台账从来没被读过（`all_vault` 不是组名），
> 表现就是 `vault_default_password is undefined`。升级后第一次执行任意命令会自动搬到新位置。

## 哪些动作需要 collection

| 动作 | 是否需要 `ansible.posix` / `community.general` |
| --- | --- |
| `check`（全部 9 个模块） | **不需要**，全走 builtin 模块 + shell 探针 |
| `apply hosts` / `time` / `runtime` / `dns` | **不需要** |
| `apply datadisk` / `datalayout` | 需要（`filesystem` / `lvg` / `lvol` / `mount`） |

`apply datadisk` / `datalayout` 之前会先按所选模块查一遍，缺了直接给装法，不会甩一句 Ansible 的 `ERROR!`。

## 控制机要求

- Linux，Python 3.8+，`ansible-core 2.15+`，`ssh` 客户端；
- collection：`check` 只用 builtin，**不装也能跑**；`apply` 里的 `time` / `datadisk` / `datalayout` 需要
  `ansible.posix` 与 `community.general`（`./k8s-prep init` 会装，纯内网见 `docs/04` §6）；
  缺了只会拦住这三个模块，`apply hosts/runtime/dns` 照常；
- `resolvelib` 必须与 `ansible-core` 配套：`resolvelib >= 1.1` 配 `ansible-core < 2.18` 会让 `ansible-galaxy` 直接报
  `find_matches() got an unexpected keyword argument 'identifier'`（`init` 会自动探测并给出修法，见 `docs/04` §6.4）；
- 工程目录不要放在 `/tmp` 这类全局可写目录下，否则 Ansible 会忽略 `ansible.cfg`；
- 脚本保持 LF 行尾。Windows 只用于编辑，不支持运行（`ansible-vault`/`ansible` 的 CLI 在 Windows 上会因阻塞 IO 相关调用报错）。

## 文档

| 文件 | 内容 |
| --- | --- |
| `docs/01-配置清单.md` | 所有参数、默认值、现场怎么改 |
| `docs/02-模块说明.md` | 9 个模块查什么、判定口径、常见处理动作 |
| `docs/03-数据盘与容器数据落位.md` | **软链接方案评估**、三种落位方式对比与选择 |
| `docs/04-备份恢复与交接.md` | 备份结构、回滚、离线装 collections、交接清单 |
