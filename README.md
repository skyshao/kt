# k8s-prep — K8s 安装前置检查与配置工具

面向交付工程师的**批量前置工具**：K8s 用 KubeKey 部署，这个工具负责把部署**之前**那堆"每台机器都得看一眼"的依赖与前置工作做扎实，并在交接前出一份能签字的检查报告。

## 它做什么 / 不做什么

| 做 | 不做 |
| --- | --- |
| 节点互通：加密登录台账 + 批量下发命令/文件 | **不打通节点间 SSH 互信**，不改任何节点的 sshd 配置 |
| 主机名与 `/etc/hosts`、时区与时间同步的检查与配置 | 不安装 K8s、不装 containerd/kubelet、不 `kk create cluster` |
| 容器运行时（cgroup 驱动、仓库信任、sandbox 镜像）检查与预置 | 不碰 swap、内核模块、`ip_forward`、`bridge-nf-call-iptables`（KubeKey 自己会做） |
| 端口占用与冲突、节点间端口连通性 | 不装任何依赖包（**只检查不安装**，输出缺失清单） |
| 改任何配置前自动备份到 `backup/<服务>/<主机>/<run_id>/` | 不改 SELinux / 防火墙策略（只提示，避免与客户安全基线冲突） |

## 快速开始

```bash
# 0) 首次：生成清单与加密台账
./k8s-prep init
vim inventory/hosts.yml        # 填主机名与 ansible_host，按组挂名字
./k8s-prep vault edit          # 填账号口令（加密台账）
./k8s-prep doctor              # 环境不对时先看这个

# 1) 体检：只读，不动机器
./k8s-prep check
#    收尾会打一屏概览：哪台通过、哪台不通过、各自几条阻塞
#    主机            地址             通过  告警  阻塞  结论
#    bj-test-node01  192.168.136.131    58     2     0  通过
#    bj-test-node02  192.168.136.132    56     2     2  不通过
less reports/prep-report-*.md  # 明细：GO / NO-GO、逐条阻塞项与处置建议

# 2) 按需落地（每次改前自动备份）
./k8s-prep apply time
./k8s-prep apply hosts,time -g k8s_master

# 3) 交接前复核：任何阻塞项直接失败
./k8s-prep check --strict

# 随手用：批量执行 / 分发 / 收集
./k8s-prep exec -g all -a 'ss -lntp'
./k8s-prep exec -g 'all:!bj-test-ix-node01' -a 'uptime'
./k8s-prep cp ./local.conf /etc/foo.conf -g k8s_master -b
./k8s-prep fetch /etc/containerd/config.toml -g all -b
```

## 命令

```
init        初始化工程（清单 + 加密台账）
doctor      环境自检：ansible、清单、台账、目录、版本
list        列出模块（--long 带说明）
check       只读检查，默认跑全部模块并生成报告
apply       落盘配置（改前先备份）
report      单独生成报告
exec        批量执行命令
cp / fetch  批量分发 / 收集文件
vault       台账：init / edit / view / status / check / rekey
backup      list / show / restore
ping        凭据连通性快速验证
syntax      仅校验 playbook 语法
help        帮助
```

参数：`-g` 指定主机、`-f` 并发、`-e` 追加变量、`--dry-run` 演练、
`--list-hosts` 只看清单、`--strict` 阻塞即失败。

每个命令的选项不同，用 `./k8s-prep <命令> -h` 看它自己的说明：

```bash
./k8s-prep -h           # 总览
./k8s-prep check -h     # 模块表、--strict、报告路径
./k8s-prep apply -h     # 能 apply 哪些模块、备份位置
./k8s-prep exec -h      # 批量执行，传文件用 cp / fetch
```

## 模块

| 模块 | 检查 | 配置 | 说明 |
| --- | :---: | :---: | --- |
| `connectivity` | ✓ | — | 台账覆盖率、凭据可用性、OS/架构/Python、SSH 策略、节点间可达性 |
| `hosts` | ✓ | ✓ | 主机名规范、/etc/hosts 全节点解析（KubeKey 按 hostname 组集群） |
| `time` | ✓ | ✓ | 时区、NTP 服务、同步状态、时钟偏移；可下发 chrony |
| `runtime` | ✓ | ✓ | containerd / docker 版本、cgroup driver、仓库信任、sandbox 镜像 |
| `ports` | ✓ | — | K8s 端口占用、防火墙放行、NodePort 与本地端口范围冲突 |
| `netcheck` | ✓ | — | 节点间端口连通性：按端口需求表逐条验路径，区分「端口没启动」与「被 DROP」 |

全部模块只用 Ansible builtin 加 shell 探针，**不需要装任何 collection**。

新增模块 = 加一个 `roles/<name>/`（`tasks/check.yml` + 可选 `tasks/apply.yml`）+ 在 `modules/registry.yml` 注册一行，主脚本自动识别。

## 节点清单

最小写法（`inventory/hosts.yml.example` 就是这个）：

```yaml
all:
  vars:      # 全局配置
    ansible_python_interpreter: /usr/bin/python3
  children:  # 定义分组
    k8s_master:
      hosts:
        master1:
          ansible_host: 10.50.1.170
    k8s_worker:
      hosts:
        node2:
          ansible_host: 10.50.1.140
        node3:
          ansible_host: 10.50.1.141
```

全参数写法（`netcheck_addr` / `node_arch` / `ansible_python_interpreter`）见 `docs/01` §1.1。

## 登录台账（不打通互信）

`group_vars/all/vault.yml`（ansible-vault 加密）三层：

```yaml
vault_default_user: root            # 1) 默认账号
vault_default_password: "..."

vault_group_credentials:            # 2) 按组覆盖
  k8s_master: { user: ops, password: "..." }

vault_credentials:                  # 3) 按主机覆盖（优先级最高）
  bj-test-cpu-worker01: { user: admin, password: "..." }
```

控制机用台账里的凭据直连每台节点，**目标机 sshd 配置一行不改**。KubeKey 自身也是靠 `config-sample.yaml` 里的账号登录节点，不需要节点互信。

三个字段各管一件事：`user` 是 ssh 登录账号，`password` 是 ssh 登录口令（需控制机装 `sshpass`），`become_password` 是 sudo 提权口令。Ubuntu 默认 root 无口令，要写成 `ubuntu` 账号 + 两个口令（见 `docs/01` §3.6）。

Vault 口令不落盘：交互输入只存进程内存，通过可执行 `vault-pass-client.sh` 传给 Ansible。也支持 `K8SPREP_VAULT_PASSWORD` / `K8SPREP_VAULT_PASS_FILE`。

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
site.yml             体检编排：一个模块一个 play，tag 即模块名
apply.yml            落地编排：tag 为 apply-<模块>，只在 apply 时用
play-report.yml      汇总报告 play（上面两个共用）
modules/registry.yml 模块注册表
lib/                 common.sh / usage.sh / registry.py / summary.py / cmd-*.sh / tasks/*.yml
roles/<module>/      tasks/{check,apply}.yml、files/*_probe.sh、templates/
group_vars/all/      vars.yml（参数）、vault.yml（加密台账，不入库）
inventory/           hosts.yml（现场清单）
backup/ reports/ logs/  运行产物（按服务 / run_id 分目录）
```

## 控制机要求

- Linux，Python 3.8+，`ansible-core 2.15+`，`ssh` 客户端；口令登录另需 `sshpass`；
- 不装 collection 也能完整跑完 `check` 与 `apply`；
- 工程目录不要放在 `/tmp` 这类全局可写目录下，否则 Ansible 会忽略 `ansible.cfg`；
- 脚本保持 LF 行尾。Windows 只用于编辑，不支持运行。

## 文档

| 文件 | 内容 |
| --- | --- |
| `docs/01-配置清单.md` | 清单全参数实例、vars.yml 参数、台账、命令行选项 |
| `docs/02-模块说明.md` | 6 个模块查什么、判定口径、常见处理动作 |
| `docs/04-备份恢复与交接.md` | 备份结构、回滚、常见报错、交接清单 |
