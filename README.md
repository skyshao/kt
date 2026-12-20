# kt — K8s 安装前置检查与批量运维工具

面向交付工程师的**轻量批量运维与 K8s 前置检查工具**（v0.4.0 原生单二进制 Go 引擎）：基于 `$ANSIBLE_VAULT;1.1;AES256` 加密登录台账（不打通节点间 SSH 互信），提供日常批量运维（`vault / exec / cp / fetch / sync / images / disk / run`）以及核心前置检查与配置（`time / runtime / ports`）。

> 控制机**无需 Python、ansible-core 或 sshpass**，仅需放入对应架构的静态 Go 二进制即可运行。

## 核心能力

### 1. 日常批量运维（开箱即用）
- **`vault`**：加密登录台账管理（三层凭据优先级：主机 > 组 > 默认），口令仅存进程内存不落盘，双向兼容 `$ANSIBLE_VAULT;1.1;AES256`。
- **`exec`**：批量执行命令（内置 + `70-exec.yml` 高危命令护栏）。
- **`cp` / `fetch`**：基于原生 SSH/SFTP 批量分发 / 收集文件。
- **`sync`**：自适应批量目录同步（默认 `tree` 节点间树形扩散，零中转落盘、SHA-256 增量校验与断点续传；东西向不可达的节点自动按单机粒度降级为控制机 `stream` 流式中转或 `hub` 缓存）。
- **`images`**：镜像管理：仓库间拷贝（默认多架构 `--all`，支持 `--from-file` 清单并发）、`load` 批量导入（`--load-mode auto` 优先启动内置临时只读 OCI v2 Registry 按层直拉，不可达或 Docker 环境自动降级 tar 导入），以及全部 `skopeo` 原生命令透传。
- **`disk`**：磁盘盘点与安全初始化（`ls` / `init`）：只读识别系统盘与可初始化裸盘；`init` 强制显式指定 `-g`，严格拒绝系统盘与已有文件系统/分区的非空盘，改前自动备份 `/etc/fstab` 并写入 UUID 持久化挂载（默认 `xfs`、`defaults,nofail`）。
- **`run` / 自定义 YAML 扩展**：通过 `custom/checks/*.yml` 自定义检查项（自动并入 `./kt check` 单次采集）及 `custom/tasks/*.yml` 自定义批量任务（`./kt run` 执行，改前自动备份与高危护栏）。
- **`ping` / `doctor` / `backup`**：凭据快速验证、控制机配置与 YAML Schema 自检、配置改前自动备份与一键回滚。

### 2. 核心前置模块（检查与落盘分离）

| 模块 | 检查 (`check`) | 落盘 (`apply`) | 配置文件 | 说明 |
| --- | :---: | :---: | --- | --- |
| `time` | ✓ | ✓ | `group_vars/all/10-time.yml` | 时区与时间同步，自动区分并独立配置 **chrony / ntpd / systemd-timesyncd** |
| `runtime` | ✓ | ✓ | `group_vars/all/20-runtime.yml` | 容器运行时：**containerd 按主版本内置模板渲染**（`1.x -> v1`/`version=2`，`2.x -> v2`/`version=3` + `certs.d`）与 **docker**（`daemon.json` 安全合并） |
| `ports` | ✓ | — | `group_vars/all/30-ports.yml` | K8s TCP/UDP 端口占用（支持白名单与进程名）、NodePort 与本地端口范围冲突、防火墙状态 |
| `lb` | ✓ | ✓ | `group_vars/all/80-lb.yml` | 独立容器化 HAProxy + Keepalived 单播 VRRP 高可用 LB（默认 `16443`、支持 L4/L7 与多 VIP，`kt lb status/switch/uninstall`） |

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

# 6) 高可用负载均衡（脱离 K8s 容器化 HAProxy + Keepalived，默认复用 k8s_master、端口 16443）
./kt images load ./lb-images.tar -g k8s_master --namespace kt-lb
./kt check lb                                              # 前置检查（运行时/镜像/VIP 冲突/端口/网卡）
./kt apply lb --dry-run --diff                             # 预览 haproxy.cfg / keepalived.conf / systemd unit
./kt apply lb                                              # 预检后原子下发与热重载（KubeKey 填 VIP:16443）
./kt lb status                                             # 查看 VIP 归属与后端健康状态
./kt lb switch master1                                     # 维护前平滑切走 master1 上的 VIP
./kt lb switch master1 --restore                           # 维护完成后恢复选举（nopreempt 不抢占）
./kt lb uninstall --yes                                    # 卸载（加 --purge 连同 /etc/kt-lb 清理）

# 7) 自定义批量任务与备份回滚
./kt run --list
./kt run tune-sysctl -g k8s_worker --dry-run --diff
./kt backup list
./kt backup show time
./kt backup restore time <run_id> --yes
```

---

## 配置分层结构

`kt` 按文件名顺序自动加载 `group_vars/all/*.yml`，按职责拆分，便于维护：

```text
inventory/
└── hosts.yml                   # 现场主机清单（IP、分组）

group_vars/all/
├── 00-connection.yml           # 公共运行参数（prep_mode、prep_strict、report_title）
├── 10-time.yml                 # 时区、NTP 模式（external/local）、上游与网段
├── 20-runtime.yml              # containerd 版本策略、certs.d、docker daemon.json 参数
├── 30-ports.yml                # TCP/UDP 端口清单、白名单、NodePort 范围
├── 40-images.yml               # ./kt images 默认配置（多架构、并发、临时 Registry、命名空间等）
├── 50-sync.yml                 # ./kt sync 默认配置（传输模式、并发、重试、限速、排除列表等）
├── 60-disk.yml                 # ./kt disk 默认配置（挂载点、文件系统、挂载选项、保护目录）
├── 70-exec.yml                 # ./kt exec/cp/fetch 默认配置（并发、超时、自定义高危命令正则）
├── 80-lb.yml                   # 独立容器化高可用 LB（HAProxy + Keepalived、VIP/多 VIP、L4/L7）
└── vault.yml                   # 加密登录台账（./kt vault edit，不入库）

custom/
├── checks/*.yml                # 自定义只读检查项（自动并入 ./kt list 与 ./kt check）
└── tasks/*.yml                 # 自定义批量任务（通过 ./kt run <任务名> 执行）
```

### containerd 版本模板说明

- `check` 时会自动探测节点 `containerd` 主版本，检查配置结构是否与版本匹配。
- `apply runtime`（开启 `runtime_apply_containerd_config: true`）时自动按主版本调用内置渲染器：
  - `1.x`：生成 `version = 2`（`io.containerd.grpc.v1.cri`）配置
  - `2.x`：生成 `version = 3`（`io.containerd.cri.v1.*`）配置
- 写入前自动备份原配置文件到 `backup/`。

---

## 构建与部署

### 开发机编译静态二进制
```bash
./scripts/build.sh --install-bin   # 生成 dist/kt-linux-{amd64,arm64} 并安装本机 bin/kt
# 或使用 Makefile：
make test && make build-all
```

### 无 Go 环境的 Linux 控制机部署
仓库的 `dist/` 目录已直接附带预编译静态二进制（`dist/kt-linux-amd64`、`dist/kt-linux-arm64`），新环境克隆或打包下载后即可开箱运行：
```bash
# git clone 后直接初始化（若通过浏览器下载 ZIP 失权，先执行 chmod +x kt dist/kt-linux-*）
./kt version
./kt init
```
如需使用独立的 `./bin/kt` 覆盖仓库内置二进制，也可复制并赋权：
```bash
mkdir -p bin
cp dist/kt-linux-amd64 bin/kt
chmod +x bin/kt
```

### 控制机与目标节点要求
- **控制机**：仅需静态二进制 `bin/kt`（或 `dist/kt-linux-<arch>`），**无需 Python、ansible-core 或 sshpass**。使用 `./kt images copy` / 原生透传时需准备 `skopeo`（可放入 `bin/skopeo` 或通过 `KT_SKOPEO_BIN` 指定）。
- **目标节点**：核心检查与配置落盘（`ping`/`exec`/`cp`/`fetch`/`check`/`apply`/`disk`/`backup`/`run`）均走原生 SSH/SFTP 与 POSIX Shell，**无需安装 `python3`、`ansible`、`sshpass` 或 `skopeo`**。使用 `./kt sync` 的 `tree` 树形扩散时源与目标节点需有 `python3`（缺失时自动降级为控制机 `stream` 流式传输）；使用 `./kt images load` 时目标节点需有 `containerd`（`ctr`）或 `docker`。
