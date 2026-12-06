# kt — K8s 安装前置检查与批量运维工具

面向交付工程师的**轻量批量运维与 K8s 前置检查工具**：基于加密登录台账（不打通节点间 SSH 互信），提供日常批量运维（`vault / exec / cp / fetch`）以及核心前置检查与配置（`time / runtime / ports`）。

## 核心能力

### 1. 日常批量运维（开箱即用）
- **`vault`**：加密登录台账管理（三层凭据优先级：主机 > 组 > 默认），口令仅存进程内存不落盘。
- **`exec`**：批量执行命令（内置高危命令护栏）。
- **`cp` / `fetch`**：批量分发 / 收集文件。
- **`sync`**：批量目录同步（支持从集群内主机、外部服务器或控制机本机同步目录到所有目标节点；默认自动提权、自动排除源主机，针对模型权重等大文件提供 `rsync` 断点续传、SSH 保活、磁盘空间预检、限速重试与 `--bg` 后台运行）。
- **`images`**：镜像管理（后台基于 `skopeo`）：仓库间拷贝（默认多架构）、tar 推仓库、多架构 `--all` / 指定架构 `--arch`、批量 `load` 镜像 tar 至指定主机，以及全部 `skopeo` 原生命令透传。
- **`disk`**：磁盘盘点与安全初始化（`ls` / `init`）：只读识别系统盘与可初始化裸盘；`init` 强制显式指定 `-g`，严格拒绝系统盘与已有文件系统/分区的非空盘，改前自动备份 `/etc/fstab` 并写入 UUID 持久化挂载（默认 `xfs`、`defaults,nofail`）。
- **`ping` / `doctor` / `backup`**：凭据快速验证、控制机环境自检、配置改前自动备份与一键回滚。

### 2. 核心前置模块（检查与落盘分离）

| 模块 | 检查 (`check`) | 落盘 (`apply`) | 配置文件 | 说明 |
| --- | :---: | :---: | --- | --- |
| `time` | ✓ | ✓ | `group_vars/all/10-time.yml` | 时区与时间同步，自动区分并独立配置 **chrony / ntpd / systemd-timesyncd** |
| `runtime` | ✓ | ✓ | `group_vars/all/20-runtime.yml` | 容器运行时：**containerd 按主版本映射模板**（`1.x -> containerd-v1.toml.j2`，`2.x -> containerd-v2.toml.j2` + `certs.d`）与 **docker**（`daemon.json` 安全合并） |
| `ports` | ✓ | — | `group_vars/all/30-ports.yml` | K8s TCP/UDP 端口占用（支持白名单与进程名）、NodePort 与本地端口范围冲突、防火墙状态 |

> 全部模块仅依赖 Ansible builtin 与 Shell 探针，**不需要安装任何 collection**。

---

## 快速开始

```bash
# 0) 首次初始化：生成主机清单与加密台账
./kt init
vim inventory/hosts.yml     # 填写主机名与 ansible_host
./kt vault edit             # 填写登录账号与口令
./kt doctor                 # 控制机环境自检
./kt ping                   # 验证连通性

# 1) 随手批量运维
./kt exec -g all -a 'uptime'
./kt exec -g 'all:!node2' -a 'ss -lntp'
./kt cp ./local.conf /etc/foo.conf -g k8s_master -b
./kt fetch /etc/containerd/config.toml -g all -b
./kt sync master1:/data/models/qwen-72b --temp-dir /data/kt-cache -f 3 --bwlimit 200M --bg

# 2) 只读检查（不改动节点，生成报告到 reports/）
./kt check
./kt check time,ports -g k8s_master
./kt check --strict         # 有阻塞项直接非 0 退出

# 3) 按需落盘配置（改前自动备份到 backup/<模块>/<主机>/<run_id>/）
./kt apply time --dry-run --diff
./kt apply time
./kt apply runtime                         # 自动下发已配置的 certs.d 仓库信任
./kt apply runtime -e runtime_apply_containerd_config=true
./kt apply runtime -e runtime_apply_docker_config=true

# 4) 镜像拷贝与批量 load（copy 默认多架构，也支持 --arch 指定单架构或 --no-all）
./kt images copy docker://src/app:v1 docker://harbor.local/proj/app:v1 --insecure --use-vault-creds
./kt images copy ./app.tar docker://harbor.local/proj/app:v1 --arch arm64 --insecure
./kt images load ./k8s-images.tar -g k8s_worker --all
./kt images load ./multi-arch.tar -g 'k8s_worker:&arm-*' --arch arm64
./kt images inspect docker://nginx:1.25 --override-arch arm64   # 原生透传

# 5) 磁盘盘点与初始化（默认 xfs + defaults,nofail，遇到非空盘严格拒绝）
./kt disk ls -g all
./kt disk init vdd /qingstor -g k8s_worker --dry-run
./kt disk init vdd -g k8s_worker

# 6) 查看与回滚备份
./kt backup list
./kt backup show time
./kt backup restore time <run_id> --yes
```

---

## 配置分层结构

Ansible 自动按字母序加载 `group_vars/all/*.yml`，按职责拆分，便于维护：

```text
inventory/
└── hosts.yml                   # 现场主机清单（IP、分组）

group_vars/all/
├── 00-connection.yml           # 底层 SSH 连接与台账映射（固定，平时无需修改）
├── 10-time.yml                 # 时区、NTP 模式（external/local）、上游与网段
├── 20-runtime.yml              # containerd 版本模板映射、certs.d、docker daemon.json 参数
├── 30-ports.yml                # TCP/UDP 端口清单、白名单、NodePort 范围
├── 40-images.yml               # ./kt images 默认配置（TLS 校验、默认 OS、containerd 命名空间等）
└── vault.yml                   # 加密登录台账（./kt vault edit，不入库）
```

### containerd 版本模板映射说明

在 `group_vars/all/20-runtime.yml` 中定义主版本与模板的映射：

```yaml
runtime_containerd_templates:
  "1": "containerd-v1.toml.j2"   # containerd 1.x（version = 2，io.containerd.grpc.v1.cri）
  "2": "containerd-v2.toml.j2"   # containerd 2.x（version = 3，io.containerd.cri.v1.*）
```

- `check` 时会自动探测节点 `containerd` 主版本，检查配置结构是否与版本匹配。
- `apply runtime`（开启 `runtime_apply_containerd_config: true`）时会自动按主版本选用对应模板渲染，并在写入前备份原文件。
- 后续支持新版本只需在 `roles/runtime/templates/` 新增模板并在映射中追加一行。

---

## 环境与依赖要求

### 控制机
- **必需**：Linux（Bash）、**Python 3.9+**（`ansible-core 2.15` 自身的硬要求，3.6/3.7/3.8 装不上；含 `PyYAML`，`python3 -c 'import yaml'` 可用）、`ansible-core >= 2.15`、OpenSSH 客户端（`ssh`）、基础归档工具（`tar` / `realpath`）；不需要额外安装 Ansible Collection。
- **装法**：`python3 -m pip install 'ansible-core>=2.15,<2.19'`。**`yum install ansible-core` 在国产化系统上通常报 `No match for argument`** —— 那是 RHEL 8+/EPEL 的拆分包名，麒麟 / 统信自建源里没有；源里的 `ansible` 若存在也是 2.9，不支持本工具全量使用的 `ansible.builtin.*` 写法，装了也跑不了。控制机 Python 只有 3.7 及以下时，换一台 Ubuntu 22.04 / openEuler 22.03 / Rocky 9 当控制机，比在国产化系统上凑 Python 省事。详见 `docs/04` §6.10。
- **按场景可选**：
  - `sshpass`：台账中配置了**口令登录**时必需；仅使用私钥登录且 `vault_default_password` 留空时可不装。
  - `rsync`：使用 `./kt sync` 时推荐在控制机与节点安装，以启用大文件断点续传与增量同步；缺失时 `--engine auto` 会自动降级为 `tar` 流式传输。
  - `skopeo`：使用 `./kt images` 的 `copy`、`sync`、原生命令透传、从仓库 `load` 或按 `--arch` 预裁剪时必需；仅执行纯本地 tar 包直传 `load` 时可不装。支持随包放到 `bin/skopeo`（或通过 `KT_SKOPEO_BIN` 指定）免安装使用，也可通过系统包管理器安装。
  - `git`：仅 `./kt doctor` 检查仓库版本与分支状态时使用，未安装不影响核心功能。
- 脚本保持 LF 行尾。Windows 仅用于编辑，不支持直接运行。

### 目标节点（被管主机）
- 需要 `python3`（默认 `/usr/bin/python3`），不需要安装 `ansible`、`sshpass` 或 `skopeo`。
- 仅使用 `./kt images load` 导入镜像时，目标节点需要有 `containerd`（`ctr`）或 `docker`。
