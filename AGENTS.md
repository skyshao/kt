# kt 协作与工程规范

适用于当前仓库（`kt`：面向交付工程师的轻量批量运维与 K8s 前置检查 Go 单二进制 CLI 工具）。本文件只定长期边界、工程原则与验证入口；具体防回退静态断言见 [cmd/kt/hygiene_test.go](cmd/kt/hygiene_test.go)。

## 1. 防跑偏硬边界（Non-Negotiables）

- **信任模型**：面向可信内网交付工程师的轻量 CLI 运维工具。只保留防误操作护栏（`vault` 口令仅存进程内存不落盘、高危命令正则拦截、破坏性写操作 `--yes` 二次确认、`--dry-run --diff` 预演、写前自动备份到 `backup/`），不引入重防御或 Web 鉴权层。
- **Git 与预编译二进制边界**：热代码与配置模板入库；为支持无 Go 环境的 Linux 控制机开箱即用，仅允许 `dist/kt-linux-amd64`、`dist/kt-linux-arm64` 与 `dist/SHA256SUMS.txt` 入库，且代码变更准备发版时必须同步重编刷新；严禁提交 `inventory/hosts.yml`、`group_vars/all/vault.yml`、`backup/`、`reports/`、`logs/` 或大体积镜像 tar 包。
- **核心架构主线**：保持 `CGO_ENABLED=0` 零依赖静态 Go 单二进制与目标机零 Agent / 零 Python 强依赖（仅 `sync` 的 `tree` 模式可选用目标机 `python3` 并自动降级 `stream`）；新增现场定制检查/任务优先走 `custom/checks/*.yml` 与 `custom/tasks/*.yml`，不随意耦合进内置核心模块。
- **运行态收口与隔离**：控制机产物统一写入 `reports/`、`backup/`、`logs/`；远端临时路径（如 `images_remote_tmp_dir`、原子写临时文件）按 `run_id` / 主机隔离并用完清理，不跨并发执行共享可删建目录。
- **客户单文档与安全门禁**：保持单 `README.md` 交付（不堆砌冗余文档目录）；不硬编码客户或测试机 IP；`disk init`、`lb uninstall`、`backup restore` 等不可逆/写操作必须保留确认门禁与改前备份。

## 2. 防屎山工程原则（Code & Architecture Discipline）

- **原生优先，拒绝重复造轮子**：优先复用 Go 标准库、原生 SSH/SFTP 与目标机原生工具（`systemctl`、`chronyc`、`ctr`/`docker`、`skopeo`、`ss`），不自造常驻远端 Agent 或平行封装脚本。
- **写操作生命周期闭环**：每个可落盘模块必须闭环 `check`（只读采集）→ `apply --dry-run --diff`（差异预演）→ `apply`（自动备份 + 原子下发 + 重载校验）→ `backup restore` / 专用卸载（如 `lb uninstall --purge`），确保不残留脏配置或孤立容器。
- **宿主机已有状态按「归属 + 终态是否满足」三态收敛**：受管配置（如带 `# 由 kt 生成` 标记或专属 `/etc/kt-lb`）可自动接管刷新；已满足目标终态的现场配置尽量保留且保证 `check` / `apply` 判定对称；冲突或不满足的配置按风险分层（数据盘/非受管端口硬阻塞，系统配置先备份再显式告警接管）。
- **受管资源单一真值源**：同一模块涉及的宿主机路径、systemd 单元、容器名必须收口到单一定义（如 `resolveLBManagedPaths`），由下发、探针、卸载与单测共同对齐，杜绝散落硬编码与漏删。
- **交付即防呆，坑点测试化**：跨平台拷贝失权（`./kt` 自动 `chmod +x`）、Windows CRLF（`.gitattributes` 锁定 LF）、内网代理干扰、多架构差异等现场高频问题在入口处幂等处理，并固化进 `cmd/kt/hygiene_test.go` 与各包单元测试。
- **先删后加，拒绝补丁叠补丁**：替换旧实现时直接删除死代码与旧体系文件，不保留两套并存实现，不做无依据的过度抽象。

## 3. 模块职责与搜索边界

- **搜索边界**：检索代码时排除 `dist/`、`backup/`、`reports/`、`logs/`，聚焦 `cmd/kt/`、`internal/`、`group_vars/all/`、`custom/`、`scripts/`、`kt`、`Makefile`、`README.md`。
- **职责分层**：
  - `kt`（启动器脚本）与 `cmd/kt/`：CLI 子命令路由、参数校验、安全门禁与帮助文档（含 `cmd/kt/hygiene_test.go` 静态卫生守卫）。
  - `internal/config/`：配置分层加载（`group_vars/all/*.yml`）、YAML Schema 校验与主机清单匹配。
  - `internal/modules/`（含内嵌 `scripts/*.sh`）：`time` / `runtime` / `ports` / `lb` / `disk` 采集、判定、模板渲染、原子落盘与报告生成。
  - `internal/plugin/`：`custom/checks/*.yml` 与 `custom/tasks/*.yml` 扩展引擎。
  - `internal/sshpool/`、`internal/transfer/`、`internal/tx/`、`internal/vault/`：并发 SSH/SFTP 连接池、`sync` / `images` 数据面与内置临时 OCI Registry、原子写与备份回滚事务、`$ANSIBLE_VAULT;1.1;AES256` 加密台账。
  - `scripts/build.sh` 与 `Makefile`：跨平台静态构建、SHA256 刷新与本地验证入口。

## 4. 协作节奏、环境提示与验证入口

- **改动节奏**：小范围明确改动直接落地；涉及架构取舍或破坏性变更先简明对齐再动手。
- **环境提示**：本仓库常在 Windows / Linux 跨机协作，`.gitattributes` 强制 `kt`、`*.sh`、`*.go`、`*.yml`、`Makefile` 使用 LF；目标运行环境为 Linux（amd64/arm64），交叉编译固定 `CGO_ENABLED=0 GOOS=linux`；Windows 本地无法直接验证 Linux `systemd` / `chronyc` / `ctr` 实机行为，相关回归需在 Linux 实机或测试机验收。
- **一键自检与发版**：
  - 代码改动后在具备 Go 工具链的环境运行 `make verify`（串联 `go vet -buildvcs=false ./...` 与 `go test -p 1 -count=1 -buildvcs=false ./...`，覆盖 `cmd/kt/hygiene_test.go`）；
  - 修改 shell 脚本后同步运行 `bash -n` 校验语法，并确认 LF 行尾；
  - 发版前运行 `./scripts/build.sh` 刷新 `dist/kt-linux-{amd64,arm64}` 与 `dist/SHA256SUMS.txt`。

## 5. 实机验收与防“修不完”铁律

- **QA 期间冻结范围**：实机验收阶段只修 P0/P1 阻断项，不夹带重构或新需求；未实机覆盖的 OS/架构组合如实标注边界。
- **同类问题全仓横扫**：实机每暴露一类运行时问题（代理劫持、路径写死、权限、国产化命令差异、多架构），必须全仓检索同类写法一次清零，并把防回退断言补进 `cmd/kt/hygiene_test.go`。
- **跨发行版与多架构底线**：
  - 内嵌脚本 `internal/modules/scripts/*.sh` 必须兼容主流与国产化 Linux（区分 `chronyd`/`chrony`、`ss`/`netstat`、`sha256sum`/`shasum`，避免非标准 GNU 专属参数，严禁 CRLF）。
  - 所有本机 HTTP 健康探测必须绕过代理（`curl` 强制 `--noproxy '*'`，`wget` 清空 `http_proxy/https_proxy/HTTP_PROXY/HTTPS_PROXY/all_proxy/ALL_PROXY`），并保留 `/dev/tcp` 兜底。
  - 离线内网 NTP 必须按内网参数收敛（`iburst minpoll 4 maxpoll 6` + `chronyc burst 4/4` + `chronyc makestep`），校验优先读取机读结果 `chronyc -n -c tracking`（参考源、偏移、Leap 状态）而非脆弱的人类文本符号。
- **第一性原理优于症状补丁**：遇到反复出现的时序、探测失败或残留问题时，禁止盲目叠加 `sleep` 与重试循环，先排查参数是否适配离线内网、受管路径是否单一真值源、校验是否直指业务终态。

### `kt` 典型根因与治理边界

| 根因类别 | 第一性原理约束 | 当前治理状态 |
| --- | --- | --- |
| 本机探测被代理劫持 | 本机 HTTP 探活强制绕过代理并保留 `/dev/tcp` 兜底 | 已治理：`apply_lb.go` / `lb_render.go` / `lb_probe.sh` + 卫生单测守卫 |
| 离线 NTP 收敛慢 / 文本解析脆弱 | 内网/IP 上游使用 `minpoll 4 maxpoll 6` + `chronyc burst 4/4`，探针优先 `chronyc -n -c tracking` | 已治理：`apply_time.go` / `time_probe.sh` / `check.go` + 卫生单测守卫 |
| LB 受管路径多处硬编码 | 路径、unit 名、容器名统一收口到 `resolveLBManagedPaths` | 已治理：`lb_render.go` + `apply_lb.go` + 卫生单测对齐 `lb_probe.sh` |
| 旧版 Ansible/Python 遗留双套并存 | 全面切换 Go 后直接删除旧实现，拒绝双份漂移 | 已治理：已清除 `lib/`、`roles/`、`modules/`、`play-*.yml` + 卫生单测守卫 |
| Windows 换行符破坏 Linux 脚本 | `.gitattributes` 锁定 LF，脚本与 Makefile 入库前校验 | 已治理：`.gitattributes` + `TestHygieneShellScriptsUseLF` 守卫 |

## 6. 收尾自检清单（Definition of Done）

- 优先复用既有 Go 链路与目标机原生工具，无平行造轮子、无遗留死代码或双套实现
- 涉及写操作或宿主机变更的模块已闭环 `check` / `apply --dry-run --diff` / 自动备份 / 回滚或卸载，受管路径收口且无残留
- 新增或修复的真实缺陷已固化进单元测试或 `cmd/kt/hygiene_test.go` 静态卫生断言，且同类写法已全仓清扫
- 具备 Go 环境时 `make verify` 全部通过；脚本变更通过 `bash -n` 且关键文本文件保持 LF 行尾
- 发版或更新核心功能后已执行 `./scripts/build.sh` 同步 `dist/kt-linux-{amd64,arm64}` 与 `dist/SHA256SUMS.txt`
