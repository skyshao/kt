# kt — K8s 安装前置检查与批量运维工具

面向交付工程师的**轻量批量运维与 K8s 前置检查工具**：基于加密登录台账（不打通节点间 SSH 互信），提供日常批量运维（`vault / exec / cp / fetch`）以及核心前置检查与配置（`time / runtime / ports`）。

## 核心能力

### 1. 日常批量运维（开箱即用）
- **`vault`**：加密登录台账管理（三层凭据优先级：主机 > 组 > 默认），口令仅存进程内存不落盘。
- **`exec`**：批量执行命令（内置高危命令护栏）。
- **`cp` / `fetch`**：批量分发 / 收集文件。
- **`sync`**：自适应批量目录同步（默认 `tree` 节点间树形扩散，零中转落盘、SHA-256 增量校验与断点续传；东西向不可达的节点自动按单机粒度降级为控制机 `stream` 流式中转或 `hub` 缓存）。
- **`images`**：镜像管理：仓库间拷贝（默认多架构 `--all`，支持 `--from-file` 清单并发）、`load` 批量导入（`--load-mode auto` 优先启动内置临时只读 OCI v2 Registry 按层直拉，不可达或 Docker 环境自动降级 tar 导入），以及全部 `skopeo` 原生命令透传。
- **`disk`**：磁盘盘点与安全初始化（`ls` / `init`）：只读识别系统盘与可初始化裸盘；`init` 强制显式指定 `-g`，严格拒绝系统盘与已有文件系统/分区的非空盘，改前自动备份 `/etc/fstab` 并写入 UUID 持久化挂载（默认 `xfs`、`defaults,nofail`）。
- **`run` / 自定义 YAML 扩展**：通过 `custom/checks/*.yml` 自定义检查项（自动并入 `./kt check` 单次采集）及 `custom/tasks/*.yml` 自定义批量任务（`./kt run` 执行，改前自动备份与高危护栏）。
- **`ping` / `doctor` / `backup`**：凭据快速验证、控制机环境与 YAML Schema 自检、配置改前自动备份与一键回滚。

> **v0.4.0 原生单二进制引擎**：当控制机存在 `bin/kt` 或 `dist/kt-linux-<arch>` 时，`./kt` 自动切换为静态 Go 引擎（**控制机无需 Python / ansible-core / sshpass**，100% 双向兼容 `$ANSIBLE_VAULT;1.1;AES256` 加密密码本）。如需临时切回旧版引擎，可设置 `KT_BACKEND=ansible`。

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
./kt sync master1:/data/models/qwen-72b -f 3                # 默认 tree 树形扩散（不通自动降级 stream）
./kt sync ./models /data/models --transport stream -f 5      # 显式指定控制机流式中转

# 2) 只读检查（不改动节点，生成报告到 reports/；自动加载 custom/checks/*.yml）
./kt list --long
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
./kt images copy --from-file images.txt --dest-prefix docker://harbor.local/proj -c 4 --use-vault-creds
./kt images copy ./app.tar docker://harbor.local/proj/app:v1 --arch arm64 --insecure
./kt images load ./k8s-images.tar -g k8s_worker --all      # 优先临时 OCI Registry 直拉，不通自动降级 tar
./kt images load ./multi-arch.tar -g 'k8s_worker:&arm-*' --arch arm64 --load-mode tar
./kt images inspect docker://nginx:1.25 --override-arch arm64   # 原生透传

# 5) 磁盘盘点与初始化（默认 xfs + defaults,nofail，遇到非空盘严格拒绝）
./kt disk ls -g all
./kt disk init vdd /qingstor -g k8s_worker --dry-run
./kt disk init vdd -g k8s_worker --yes

# 6) 自定义批量任务与备份回滚
./kt run --list
./kt run tune-sysctl -g k8s_worker --dry-run --diff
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
├── 40-images.yml               # ./kt images 默认配置（多架构、并发、临时 Registry、命名空间等）
├── 50-sync.yml                 # ./kt sync 默认配置（传输模式、并发、重试、限速、排除列表等）
├── 60-disk.yml                 # ./kt disk 默认配置（挂载点、文件系统、挂载选项、保护目录）
├── 70-exec.yml                 # ./kt exec/cp/fetch 默认配置（并发、超时、自定义高危命令正则）
└── vault.yml                   # 加密登录台账（./kt vault edit，不入库）

custom/
├── checks/*.yml                # 自定义只读检查项（自动并入 ./kt list 与 ./kt check）
└── tasks/*.yml                 # 自定义批量任务（通过 ./kt run <任务名> 执行）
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

## 构建与环境要求

### 构建静态二进制（开发机）
```bash
./scripts/build.sh --install-bin   # 生成 dist/kt-linux-{amd64,arm64} 并安装本机 bin/kt
# 或使用 Makefile：
make test && make build-all
```

### 控制机（Go 原生引擎，默认模式）
- **必需**：仅需将对应架构静态二进制放入 `bin/kt`（或直接单独运行 `kt-linux-amd64` / `kt-linux-arm64`），**无需 Python、ansible-core 或 sshpass**，开箱兼容麒麟 / 统信 / openEuler / Rocky / Ubuntu 等任意控制机。
- **按场景可选**：
  - `skopeo`：使用 `./kt images copy` / `sync` / 原生命令透传时必需；支持放入 `bin/skopeo`（或通过 `KT_SKOPEO_BIN` 指定）。
- **紧急回退旧版 Ansible 引擎**：设置 `KT_BACKEND=ansible ./kt ...`（此时控制机需按旧要求准备 `Python 3.9+`、`ansible-core >= 2.15` 及 `sshpass`）。

### 目标节点（被管主机）
- 控制面核心检查与配置落盘（`ping`/`exec`/`cp`/`fetch`/`check`/`apply`/`disk`/`backup`/`run`）均走原生 SSH/SFTP 与 POSIX Shell，**目标节点无需安装 `python3`、`ansible`、`sshpass` 或 `skopeo`**。
- 使用 `./kt sync` 的 `tree` 树形高速扩散时，源与目标节点需有 `python3`（缺失时自动降级为控制机 `stream` 流式传输）。
- 使用 `./kt images load` 导入镜像时，目标节点需要有 `containerd`（`ctr`）或 `docker`。
