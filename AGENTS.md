# AGENTS.md — cshare 协作与开发指南

面向在此仓库工作的 AI agent / 新协作者。**先读本文件**，再看 `README.md`（面向用户的完整使用手册）。
本文件回答三件事：这个项目要做什么（用户需求与意图）、代码在哪里、怎么改/测/发。

---

## 1. 用户需求与产品意图

### 1.1 一句话

**把同一局域网里的多台机器（macOS / Windows / Linux）组成一个 CPU 算力池**：任意一台机器一条命令提交任务，按编译单元 / 测试包 / 文件行切片并行，自动分发到各机器执行并回收产物；Web 看板实时看节点、任务与日志；同一份程序每台机器都跑，自动发现并选举 leader，零配置。

### 1.2 产品原则（用户反复强调 / 不可违背）

1. **单文件、零依赖**：一个 Go 二进制跑 master / agent / CLI，交叉编译到 macOS(arm64/amd64)、Windows(amd64)、Linux(amd64/arm64)，节点机器不需要预装 Go/Python/Docker；Go 工具链只在开发/构建机使用。除 `gopsutil`、`x/sys`、Windows 面板的 `lxn/walk` 外不轻易加依赖。
2. **零配置、每个节点都是入口**：每台机器都运行 `cshare master`（或菜单栏 App / Windows 面板），UDP 7978 自动发现、自动选举 leader；follower 反向代理集群 API 并贡献本机算力；默认无口令开放模式（信任局域网；可 `--token` 收紧）。任何机器的 `cshare run` / `cshare status` 都可用。
3. **任务切片并行**：`--sync DIR` 打包源码（内容 sha256 前 12 位作 bundle ID，节点缓存复用；gzip 后上限 512MB；默认排除 `.git`/`node_modules` 等，支持 `--exclude PAT` 与根目录 `.cshareignore`）、`--items FILE` 每行一个任务项（命令里 `{item}`/`{}` 自动 shell 转义替换）、`--artifact 'glob'` 回收产物、`--collect DIR` 合并回收、`--env node@22`/`node@26`/`python@3.12`/`zig` 便携环境包、`--dir` 子目录、`--timeout`、`--retry`、`--pool`（`any` / `arm64` / `darwin-arm64` 等）。**任务工作目录 `runs/<taskID>` 结束即删，构建产物必须用 `--artifact`（+ `--collect`）回收，事后不能从节点取**。
4. **跨平台硬约束**：原生二进制产物只在同 `系统-架构` 通用，所以有池（pool）概念；跨架构编译靠 `zig cc`（Windows 节点可 `zig cc -target aarch64-macos` 产出 Mach-O）。这是已知设计边界，不是 bug。
5. **一切可见**：看板与 CLI 必须能看清——节点名、当前版本、任务发起人（`user@host`）、耗时（运行中「已用」/结束「耗时」）、实时日志（带节点名、可清空）、批次/子任务状态、环境管理、升级进度。界面与日志文案一律**简体中文**。
6. **可靠性与性能**：超时杀整个进程树；节点失联任务重排；`--retry N` 失败/超时自动重新入队并**优先换节点**（`FailedNodes`），`cshare retry <job-id>` 只重跑失败子任务；**多节点负载均衡**：排队任务按 `运行数/槽位` 优先分给当前最空闲的匹配节点，不能让一台机器抢走整批任务；产物/代码包必须**流式**落盘（不整包进内存），回收**并发**且边跑边收。
7. **多平台自升级（含旧备份清理）**：`./build.sh` 注入版本号/commit/时间并生成 `dist/manifest.json`；`cshare upgrade --from-dir dist` 发布到 leader，经心跳下发（带 attempt/sha256/相对 URL），节点校验后等当前任务跑完原地替换重启；**升级成功后自动删除旧版本备份 `.bak` 与临时文件**；leader 自己最后升级（避免 leader 重启丢失内存中的升级状态与指令）。
8. **改动要落地生产**：功能不仅要单测通过，还要重建 `dist/`、用 `cshare upgrade` 把三台生产节点（当前均为 v0.8.3）升到新版本，并验证 `~/.cshare/agent/upgrade` 已清空。
9. **沟通与提交偏好**：用简体中文回复；提交信息用 `feat:` / `fix:` / `chore:` 前缀（中英混合即可）；源码与 `dist` 产物**分开提交**（先源码、后在干净树重建并提交 `chore: rebuild dist (vX, ...)`）；改功能时同步更新 `README.md`、CLI `--help`、看板文案；不主动开启新分支/不 force push。

### 1.3 已交付能力清单（截至 v0.8.3）

| 模块 | 说明 | 关键实现 |
|---|---|---|
| 自动发现/选举 | master 间 UDP 7978 互相探测；已有 leader 不抢占；leader 失联 ~2.5s 后实例 ID 最小者当选；双 leader 大 ID 降级；选举期间 503 让客户端重试 | `internal/discovery`, `internal/master/election.go`, `cluster.go` |
| 本机算力勾选 | 看板逐核开关本机槽位，`local_resources.json` 持久化，仅本机可改；follower 同步到 leader | `internal/master/local.go`, `POST /api/local/resources` |
| 环境管理 | 节点工具链探测（C/Go/Node/Python/Rust/Git）；一键安装 zig 当 C/C++ 编译器；`--env node@22` / `python@3.12` / `zig` 便携包按需下载缓存 | `internal/toolchain`, `internal/agent/toolchain.go`, `env.go` |
| 日志面板 | master 内存环形缓冲 2000 条，`GET /api/logs?after=<seq>` 增量、`DELETE /api/logs` 清空（不影响磁盘日志）；日志带节点名/发起人 | `internal/master/logbuf.go`, `web/dashboard.html` |
| 任务追踪 | 卡片显示发起人、耗时；任务固定高度滚动+吸顶表头；详情抽屉 stdout/stderr/产物 | `internal/master/web/dashboard.html` |
| 产物 P0 优化 | 打包流式写临时 zip（已压缩扩展名 Store，其余 BestSpeed）、上传/下载流式、master 临时文件+rename、CLI 并发回收+增量入队+按任务顺序合并 | `internal/agent/artifacts.go`, `internal/master/store*.go`, `internal/cli/run.go` |
| 同步排除与上限 | `--sync` 支持 `--exclude PAT` 与根目录 `.cshareignore`（默认仍排除 `.git`/`node_modules` 等）；上限按压缩后 512MB 判定（与 master 一致），超限报错列出占用最大的顶层目录；任务产物上限提升到 zip 512MB / 单文件 256MB / 合计 512MB；新增 `node@26`（26.15.1）便携环境 | `internal/cli/run.go` (`packDir`), `internal/agent/artifacts.go`, `internal/master/store.go`, `internal/toolchain/env.go` |
| 自动重试 | `--retry N`（上限 20），failed/timeout 重新入队，优先换节点；节点失联默认重排一次，`--retry` 放宽到 `1+N`；看板显示「重试中」 | `internal/master/store.go` (`CompleteTask`/`Pull`/`Reap`), `retry_test.go` |
| 失败批次重提 | `cshare retry <job-id> [--retry N] [--name] [--wait=false]` 复用原 TaskSpec 重提 failed/timeout/lost 子任务 | `internal/cli/retry.go` |
| 多平台自升级 | 见 1.2-7；Unix `syscall.Exec` 原地重启（.app 内自动重签），Windows 由面板（`CSHARE_PANEL=1`）检测 `<exe>.upgrade` 标记重启；成功后清理 `.bak` | `internal/master/store_upgrade.go`, `server_upgrade.go`, `internal/agent/upgrade*.go`, `internal/cli/upgrade.go`, `winapp/process.go` |
| 桌面端 | macOS 菜单栏 `cshare-topbar.app`（universal、内嵌 master、dmg）；Windows 管理面板 `cshare-panel.exe` + 安装包（JobObject 随面板退出清理 CLI） | `macapp/`, `winapp/` |

### 1.4 当前状态、未完成项与待办

- **生产集群**：三节点 `yms-Mac-mini`（darwin-arm64，8 槽，`~/Applications/cshare-topbar.app`）、`guoymdeMacBook-Pro`（darwin-amd64，4 槽，`/Applications/cshare-topbar.app`）、`DESKTOP-CEFTFI2`（windows-amd64，12 槽，`%LOCALAPPDATA%\Programs\cshare` + 面板），均为 **v0.8.5**。leader 不固定：节点自升级（exec 重启）或故障后会重新选举，当前 leader 可用 `cshare status` / `/api/state` 的 `cluster` 查看。
- **未做/可继续做的增强**（用户提过或已知缺口，动手前先和用户确认）：
  1. 运行中任务的远程取消/kill（`cshare cancel` 目前只取消排队中的任务，运行中的会跑完）。
  2. 看板失败批次/任务的「重试」按钮（现只有自动重试 + CLI `cshare retry`）。
  3. `dist/cshare-windows-setup.exe` 安装包仍停留在 v0.8.1 时代打包（新装机器装完是 0.8.1，可自升级；要同步需在 Windows 上重跑 `.\winapp\build.ps1`，本机无法生成安装包）。
  4. 外部技能仓库 `guoymai/my-skill` 的 `cshare-cluster/` 文档尚未同步最新 `--retry` / `cshare retry` / `cshare upgrade` 用法。
- **已知设计限制（不要当作 bug 修）**：master 状态纯内存，重启/leader 重选后任务与历史清空（bundle/产物/升级清单在磁盘）；单任务 stdout/stderr 各截 1MB、产物 zip ≤512MB（单文件 ≤256MB、单任务合计 ≤512MB）、bundle ≤512MB（按压缩后 `.tgz` 计，另有 4GB 原始大小保护）；任务工作目录 `runs/<taskID>` 结束即删（产物只能经 `--artifact`/`--collect` 回收）；HTTP 明文无 TLS，仅可信局域网；任务以 agent 用户权限执行，无沙箱；Windows 任务经 `cmd /C`，命令内含嵌入双引号会被 cmd 解析打断。
- **`README.md` 是用户手册的唯一来源**，功能改动必须同步（参数、示例、限制、目录结构）。

---

## 2. 仓库结构与代码地图

```
cshare/
├── main.go                      CLI 入口：master / agent / run / status / nodes / jobs / cancel / retry / upgrade / version / help
├── internal/
│   ├── proto/proto.go           全部线上数据结构（Node/Task/TaskSpec/Job/State/Heartbeat/Upgrade*），Version/Commit/BuildTime 变量（ldflags 注入）
│   ├── master/
│   │   ├── store.go             核心状态机：节点注册/心跳、Job/Task 创建、Pull 调度（failedOnNode 避让）、CompleteTask 重试、Reap、State 组装
│   │   ├── server.go            HTTP 路由与处理（auth 头 X-CShare-Token）、心跳/注册/结果/任务/看板嵌入（//go:embed web/dashboard.html）
│   │   ├── store_upgrade.go     升级清单/二进制缓存、StartUpgrade、upgradeHeartbeatLocked、leader 自身最后升级门控 selfUpgradeReadyLocked
│   │   ├── server_upgrade.go    升级相关 HTTP handler
│   │   ├── election.go          自动选举状态机
│   │   ├── cluster.go           follower 反向代理、/api/state 注入本机 local、槽位同步
│   │   ├── local.go             本机算力槽位（local_resources.json）
│   │   ├── logbuf.go            看板日志环形缓冲
│   │   └── web/dashboard.html   单文件看板（原生 HTML/CSS/JS，无构建步骤，所有 UI/轮询/操作都在这里）
│   ├── agent/
│   │   ├── agent.go             注册、3s 心跳、worker 拉任务、升级时暂停拉取、上报结果
│   │   ├── artifacts.go         流式打包产物（zip 临时文件 + 上传）
│   │   ├── bundle.go            下载/解压代码包缓存
│   │   ├── env.go               便携环境包下载缓存与 PATH 前置
│   │   ├── toolchain.go         工具链探测与 zig 一键安装
│   │   ├── upgrade.go           下载/校验/等待空闲/清理 bak；upgrade_unix.go / upgrade_windows.go 平台应用差异
│   │   ├── proc_unix.go / proc_windows.go  杀进程树/进程组
│   ├── cli/
│   │   ├── client.go            HTTP 客户端、自动发现 master、putFile/postFile 流式上传
│   │   ├── run.go               任务提交参数解析、items 替换、等待、产物回收、失败输出
│   │   ├── status.go            status/nodes/jobs/cancel
│   │   ├── retry.go             cshare retry
│   │   └── upgrade.go           cshare upgrade（发布/下发/--check/等待）
│   ├── discovery/               UDP 7978 发现协议（Announce/DiscoverAll，带 token 可选）
│   ├── hostname/                可读主机名（规避 macOS 随机 hostname）
│   └── toolchain/               工具链目录与便携环境包解析/下载源
├── macapp/                      SwiftUI 菜单栏 app（main.swift），build.sh 生成 app + dist/cshare-macos.dmg
├── winapp/                      Go + walk 的 Windows 管理面板与 Inno Setup 安装包脚本
├── build.sh                     交叉编译 5 平台 + 生成 dist/manifest.json
├── dist/                        已构建产物（提交进仓库）
├── docs/dashboard.png           看板截图
└── README.md                    用户使用手册（中文）
```

API 摘要：`GET /api/health`（免认证）、`GET /api/state`（含 `cluster`/`local`/`upgrade`/节点 `upgrade`/`toolchains`/`envs`）、`/api/logs`、`/api/local/resources`、`/api/nodes/{id}/slots|env/install`、`/api/upgrades/*` + `POST /api/upgrade/start`、`/api/agent/{register,heartbeat,pull}`、`/api/task/{id}/result|artifact`、`/api/jobs`、`/api/jobs/{id}/cancel`、`/api/bundles`。所有 `/api/*` 除 health 外走 `X-CShare-Token`（为空即开放）。follower 把集群 API 反向代理给 leader；`/api/state`、`/api/local/resources`、`/api/logs` 在 follower 本机由 master 本地处理或注入 `local`。

---

## 3. 构建、测试与发版

### 3.1 环境

- Go 工具链：按 `go.mod`（当前 `go 1.27.5`）。本机路径 `$HOME/.workbuddy/toolchains/go/bin`，建议加到 `PATH` 前面。
- 依赖代理：`export GOPROXY=https://goproxy.cn,direct`（默认 proxy 时常 502）。
- 构建统一 `CGO_ENABLED=0` + `-trimpath -ldflags "-s -w -X cshare/internal/proto.Version=... -X ...Commit=... -X ...BuildTime=..."`（`build.sh` 已封装）。

### 3.2 改代码时的标准流程

```bash
# 1) 格式化与测试（必须）
gofmt -l .                                   # 必须无输出
go test ./internal/...                       # 全部通过

# 2) 改版本号（发版时）：两处保持一致
#    internal/proto/proto.go  Version = "0.8.3"
#    build.sh                 VERSION=${CSHARE_VERSION:-0.8.3}
#    并同步 README.md 的版本/参数/功能说明

# 3) 构建（macOS 本机）
./build.sh                                   # → dist/ 5 平台二进制 + dist/manifest.json
cp dist/cshare-windows-amd64.exe dist/cshare-cli.exe   # Windows 面板用的 CLI 副本
./macapp/build.sh                            # → dist/cshare-macos.dmg（需 Xcode CLT）

# 4) 可选：只重建 Windows 面板（在 macOS 交叉编译）
GOOS=windows GOARCH=amd64 go build -trimpath -o dist/cshare-panel.exe ./winapp
# Windows 管理面板/安装包正式构建（只能在 Windows 上）：.\winapp\build.ps1 [-SkipInstaller]
```

> `go build ./...` 在 macOS 上会因 `winapp` 的 Windows 专属导入失败，属正常：用 `go build ./internal/... .` 或带 `GOOS=windows`。
> 看板是单文件 HTML：改完把 `<script>` 抽出来做 `node --check`（或人工核对），无前端构建链。

### 3.3 提交与发版约定

1. 源码改动一个提交（含测试、README、`--help`），消息带前缀。
2. **源码提交后**在干净树重建 `dist/`（`./build.sh`、`cp`、`./macapp/build.sh`），单独提交 `chore: rebuild dist (vX.Y.Z, 要点)`，保证 `manifest.json` 的 commit/sha256 与二进制一致。
3. `git push`（远程偶发 TLS 失败，重试即可；变基时若 `dist` 冲突，取对方基线后用 `build.sh` 重建再提交，**不要**手改二进制）。
4. 若另一会话/他人已推送（曾出现 winapp 适配、重建安装包等提交）：先 `git fetch` + `git rebase origin/main` 再重建，保留对方在 `dist/` 的独有产物（如 `cshare-windows-setup.exe`）。

### 3.4 测试约定

- 新功能/修复必须在相邻包补单测：
  - master 测试用 `httptest`：`doReq`（JSON） / `doRaw`（原始 body，测升级二进制上传用）；`New(Config{DataDir: t.TempDir(), Worker: false})`；`RegisterNode`/心跳直接打 HTTP。
  - 重试/升级/选举/集群逻辑都有对应 `*_test.go`（`retry_test.go`、`upgrade_test.go`、`upgrade_leader_test.go`、`election_test.go`、`cluster_test.go`、`envs_test.go` 等），改核心状态机先看这些断言。
  - agent 测试覆盖升级清理（`upgrade_test.go`）、便携环境（`env_test.go`）、产物打包（`artifacts_test.go`）。
  - CLI 测试覆盖 `retrySpecs`（`retry_test.go`）、并发回收（`collect_test.go`）。
- 本地联调建议起独立临时目录与非常用端口（如 `127.0.0.1:7985`，`--discover=false --worker=false`），避免碰生产 7979/7978；结束后清掉后台进程与 `/tmp` 目录。
- 生产验证：`~/.local/bin/cshare upgrade --check` 看三节点状态；`cshare upgrade --from-dir dist --wait --timeout 120s`；必要时 `--node <name> --force --wait` 重发。验证标准：三节点版本一致、`~/.cshare/agent/upgrade` 为空（无 `.bak`/`.new`/`pending.json`）、看板或 `curl http://127.0.0.1:7979/api/state` 正常、提交一个冒烟任务成功。
- 更新本机 CLI 用 `rm -f ~/.local/bin/cshare && cp dist/cshare-darwin-arm64 ~/.local/bin/cshare`（覆盖正在使用/带旧属性文件曾导致无法执行）。

---

## 4. 关键不变量与实现注意点

- **重试语义**：`TaskSpec.Retries`（`json:"retries"`，上限 20）；`Task.FailedNodes`（`json:"-"`，仅内存）；`Attempts` 每次 `Pull` 递增；failed/timeout 且 `Attempts <= Retries` 时重新入队并清空上次 node/时间/产物（保留最后一次 stdout/stderr/error/exitCode 供查看）；`Pull` 中若 `failedOnNode` 且存在其他在线空闲匹配节点则跳过本节点；没有其他节点时原节点可重试；节点失联重排上限 `max(2, 1+Retries)`。超过重试上限才落终态并打印 `任务结束`。
- **负载均衡调度**：`Pull` 是节点拉取模型，若不限制单台机器会抢走整批任务；`shouldDeferLocked` 在本节点被 Pool 匹配且有空闲槽位时，若有另一个「在线（心跳 ≤10s）、池匹配、有空槽、未在升级、本次任务未被 `failedOnNode` 跳过」的节点利用率（running/slots）更低（或相等且 `Name\x00ID` 更小，作为唯一确定性 tie-break 防止双方互相谦让死锁），本节点本次 `Pull` 跳过该任务返回 nil；成功分配后必须 `broadcastLocked()` 唤醒其他挂起的长轮询重新竞争下一任务。**一次 `cshare run` 单任务仍是单节点原子执行**，跨机并行只能靠 `--items` 切片 / 多任务并发；`--pool` 写死单一 `os-arch` 时其它池节点不会参与（排查"没用到其它算力"先看任务记录的 `pool`）。
- **同步包符号链接（Windows 兼容）**：`extractTarGz` 先解压常规条目，再统一创建符号链接（仅允许包内相对链接，越界丢弃）；`copyTree` 复制到任务工作区时优先保留 symlink，若系统拒绝（Windows 无 symlink 权限常见 `The handle is invalid`）则解引用源树里的真实文件/目录拷贝过去，避免 T4 这类含目录/文件软链的仓库在 Windows 节点 prepare workspace 失败。
- **升级调度**：`attempt` 是基于时间的单调值，agent 忽略陈旧/重复 attempt；master 在心跳响应中重发未完成指令，收到 active 状态后不重发；`failed`/`done` 后停止；节点重新注册且版本等于目标即标记完成。**不隐式降级**：`StartUpgrade` 跳过当前版本高于目标的节点（`--force` 才允许强制），看板/`--check` 也只在已发布版本更新时显示「可升级」——升级清单只存在当时接收发布的 leader 磁盘上，leader 故障切换后新 leader 可能还留着旧版本清单。**leader 自身节点必须等其他同轮目标 done/failed（或等待 60s）才下发升级**（`selfUpgradeReadyLocked`），否则 leader 先重启会丢内存升级表并触发重选。
- **升级文件**：下载到 `<workdir>/upgrade/cshare.new[.exe]`，sha256 校验；标记 `<workdir>/upgrade/pending.json`；备份 Unix `<workdir>/upgrade/cshare.bak[.ext]` / Windows `<exe>.bak`；Unix 写 `<exe>.upgrade.tmp` 后 rename 并 `syscall.Exec`（包在 `.app` 内会 `codesign --force --deep --sign -`）；Windows 若 `CSHARE_PANEL=1` 写 `<exe>.upgrade` 后返回由面板重启，否则拉起新进程退出旧进程。新进程注册成功后 `cleanupAfterUpgrade` 核对版本再删备份（失败 20×500ms 重试，仍失败留待下次启动）。
- **协议兼容**：`proto.go` 新字段一律 `omitempty`，不改已有 JSON 名称/语义；`StateView` 大结构同时服务看板/CLI/Windows 面板。
- **看板**：所有 DOM 用 `esc()` 防注入；轮询 `/api/state`（2s 级）与 `/api/logs?after=<seq>`（1.5s）需能容忍 503（选举中）；follower 代理透明。新增节点/任务字段时同步 `renderNodes`/`renderTasks`/抽屉与 `upgradeText`。
- **Windows**：任务命令由 `cmd /C` 执行，嵌入双引号不可靠（历史限制）；面板子进程用 JobObject，退出自动清理 CLI；面板与 CLI 文件放在 `%LOCALAPPDATA%\Programs\cshare`；`CSHARE_PANEL=1` 是升级重启链路的关键环境变量。

---

## 5. 运维与排障经验（踩过的坑）

- **`launchctl submit -l job -- /bin/sh script` 会被 launchd 反复重跑**（实测 runs=42，约每 10s）：一次性修复/升级脚本必须用 `RunAtLoad` 且**不设** `KeepAlive` 的临时 LaunchAgent plist，跑完 `launchctl bootout gui/$(id -u)/<label>` 并删除 plist。否则会不断用旧二进制覆盖新版本（表现为「升级成功又变回旧版 + 节点每 10s 重复注册」）。
- 同机启动多个 `cshare-topbar.app` 实例会各自拉起 master 互抢 7979 端口，必须保证只跑一个 topbar 进程。
- 升级卡住/失败重试：`cshare upgrade --node <name> --force --wait`（版本一致时不加 `--force` 会被跳过）。
- master 日志可看 `~/.cshare/logs/master.log` / `agent.log`，或看板日志面板 / `GET /api/logs`。
- 用任务在目标节点做诊断时，注意 Windows 上任务进程由面板 JobObject 管理，重启 `cshare-cli` 类操作要用分离进程（如 `Invoke-CimMethod Win32_Process Create`，或依赖正式升级链路），不要在任务里直接 `Stop-Process` 自己所在的 CLI。
- `cshare upgrade` 发布只需 leader 缓存二进制，节点经 leader 局域网拉取，无需节点访问外网。
- 新节点第一次接入还不认识升级协议的老版本时，需要先手工替换一次旧二进制，之后才可全自动自升级。
- **Windows 节点限制**：该环境 `CreateSymbolicLink` 会报 `The handle is invalid`（os error 6）——同步包解压/拷贝已用解引用兜底（v0.8.8+）；pnpm 12 在该节点装依赖必须 `nodeLinker: hoisted`（写进 `pnpm-workspace.yaml`，`.npmrc` 不生效），且链接 2200+ 包/4.7GB 很慢（常 20–40 分钟，受 Defender 影响），任务 `--timeout` 给足 5400s、`--wait=false`，中途 kill 重来会重新 link。npmmirror 缺个别包（`gt@12.0.0.tgz` CDN 404）时换 `registry.npmjs.org`（该节点实测 ~1MB/s vs npmmirror ~6MB/s，但 store 缓存后重跑 `downloaded 0`）。
- **大仓跨机构建（T4 经验）**：`runs/<taskID>` 结束即删，`node_modules` 又超 512MB 同步上限——把安装好的工作区放持久目录（如 `~/.cshare/agent/t4-ws`），由任务里的跨平台 Node runner `chdir` 过去 `pnpm --filter ./apps/x run build`，构建完只把 `dist` 拷回任务 cwd 供 `--artifact` 回收。T4 实际只有 `apps/web`（vp build）与 `apps/docs`（blume build）两个包有 `build` 脚本；`--items` 两项即可跨两台机器并行（web 约 25s，docs 约 115s，大部分时间在 fonts.google.com 超时等待）。

---

## 6. 相关文档与外部产物

- `README.md` — 用户使用手册（安装、自动发现/选举、算力勾选、环境管理、便携环境、自升级、任务/切片/产物、失败重试、看板、限制、排障、目录结构）。
- `docs/dashboard.png` — 看板截图（README 引用）。
- 外部技能仓库 `guoymai/my-skill` 的 `cshare-cluster/`（`SKILL.md`、`scripts/preflight.sh`、`references/cshare-usage.md` 等）— 给其他 agent 调用本集群的 skill，功能更新后记得同步。
- 项目记忆日志（仅本地，不在仓库）：本次会话沉淀的完整发版/排障记录在 `.workbuddy/memory/2026-12-26.md`。
