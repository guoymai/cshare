# cshare — 局域网 CPU 算力共享（分布式编译 / 批量任务）

把同一局域网里的多台机器（Mac / Windows / Linux）组成一个算力池：
一条命令提交任务，调度器按 **节点内核数** 切成并发槽位分给每台机器执行，Web 看板实时看节点负载与任务进度。

- 单文件二进制、零依赖（不需要 Python/Docker/Go 运行时），交叉编译到 macOS(arm64/amd64)、Windows(amd64)、Linux(amd64)
- 任务可按编译单元 / 测试包 / 文件行 **切片并行**（`--items`），自动打包代码（`--sync`）、回收产物（`--artifact` + `--collect`）；多台空闲节点按槽位比例自动分摊任务
- 节点自动上报 CPU 利用率、内存、负载；任务超时杀进程树、节点失联自动重排
- **每台机器都运行 `cshare master`，局域网自动选举 leader**：所有 master 都能互发现，自动选出一个统一调度；其余自动作为 follower 把本机算力接入 leader，本机看板照常显示全局状态和本机算力勾选；leader 掉线自动重选

## 你的三台机器与「节点池」

调度按 **池（pool）** 匹配：节点默认属于 `<系统>-<架构>` 池（如 `darwin-arm64`）。

| 机器 | 系统 / 架构 | 池 | 能参与的任务 |
|---|---|---|---|
| 本机 | macOS amd64（Intel i5，4 核） | `darwin-amd64` | `--pool darwin-amd64` 或 `--pool any` |
| Mac mini | macOS arm64（M 系列） | `darwin-arm64` | `--pool darwin-arm64` 或 `--pool any` |
| Windows 台式机 | windows amd64 | `windows-amd64` | `--pool windows-amd64` 或 `--pool any` |

**硬约束（必读）**：编译出来的二进制只能在 **同一 `系统-架构`** 的机器之间通用。
所以「一个 C/C++ 项目用三台机器的 CPU 一起编译」在原生工具链下做不到——每一池当前只有一台机器；
但下面这些可以 **三台一起上（`--pool any`）**：Go 测试/构建、Java 多模块、Python/Node 脚本、数据处理、批量任务、CI 步骤；
而单机多核编译（如 Mac mini 的 8/10 核）用 `--pool darwin-arm64 -- make -jN` 或切片 `--items` 都能吃满。
进阶：如果两台 macOS 机器统一用 clang 交叉目标（`-target arm64-apple-macos` / `-target x86_64-apple-macos`）或 `zig cc`，可让不同架构机器编出同一目标产物，再共享同一池。

## 架构

```
        ┌────────────── cshare master（调度器 + Web 看板 + HTTP API）──────────────┐
        │  节点注册/心跳 · 池匹配调度 · 任务队列 · 代码包(bundle)/产物(zip) 存储      │
        └──────────────────────────────────────────────────────────────────────────┘
             ▲ 长轮询拉任务 / 上报结果 (HTTP)              ▲ CLI: cshare run / status / jobs
   ┌─────────┴──────────┐                      ┌──────────┴─────────┐
   │ agent  Mac mini     │   …                  │ agent  Windows 台机 │        ┌────────────┐
   │ slots = 核数-1(可调) │                      │ slots = 核数-1(可调)│        │ 本机 agent  │
   │ 每槽一条 pull 循环   │                      │                     │        │ (可选)      │
   └────────────────────┘                      └─────────────────────┘        └────────────┘
        任务在 agent 上：下载代码包 → 复制到独立工作目录 runs/<task> → sh -c / cmd /C 执行
        → 收集 --artifact 文件 → 上传 zip → 上报 stdout/stderr/退出码
```

- **master**：纯内存状态 + 磁盘缓存（`~/.cshare/master/bundles`、`artifacts`）；`--worker`（默认开）让 master 所在机器自己也当工作节点
- **agent**：启动即注册，每 3s 心跳（CPU%、内存、负载、运行数），按 `slots` 并发拉任务
- **任务调度**：FIFO；池匹配规则 `any` / `arm64`（该架构任意系统）/ `darwin-arm64`（精确）；**负载均衡**：多个匹配池的空闲节点同时在线时按 `运行数/槽位` 最少者优先，避免一台机器抢走整批排队任务（同一任务仍在单节点跑完，跨机器并行靠 `--items` 切片或同时提交多个任务；一次 `cshare run` 单任务是 1 个任务，只会落在一个节点上）
- **可靠性**：agent 超时未上报 → 杀进程树（进程组 / `taskkill /T`）；节点失联 60s → 运行中任务重排一次，再失联标 `lost`；任务结果幂等上报

## 获取（GitHub）

仓库：<https://github.com/guoymai/cshare>

```bash
git clone https://github.com/guoymai/cshare.git
cd cshare
```

其他机器直接 clone 即可用，**不需要装 Go**：交叉编译好的四平台二进制就在 `dist/`（`cshare-darwin-arm64` / `cshare-darwin-amd64` / `cshare-windows-amd64.exe` / `cshare-linux-amd64`）。改代码后重出 `dist/`：`./build.sh`（需要 Go 1.22+）。

## macOS 菜单栏应用（cshare-topbar.app / dmg）

`dist/cshare-macos.dmg` 是 macOS 菜单栏常驻 app 安装包（universal：Intel + Apple Silicon 都能跑），内置最新的 `cshare master`（无口令开放模式）。
把 app 拖进 Applications，双击打开后菜单栏出现图标，app 自动拉起内置 master 并参与局域网自动选举；不需要任何设置或填写 token：

- 菜单里直接看本机角色（**leader 统一调度** / **follower → leader 名称**）、在线节点数、运行 / 排队任务、节点列表（核数 / 槽位 / CPU / 内存）与最近任务
- 可一键 **打开控制台**（`http://127.0.0.1:7979/`，全局看板，可勾选本机参与调度的 CPU 槽位）、复制局域网看板地址、启动 / 停止 / 重启 master、打开日志（`~/.cshare/app.log`）
- 退出 app 会自动结束内置 master，不留孤儿进程；若本机已有外部 master 在跑，app 只连看板不再重复启动
- 节点名自动取可读的主机名：macOS 上若系统 `hostname` 是随机十六进制串（如 `087190f67d18`，由 `kern.hostname` 提供），会自动改用 `LocalHostName`（如 `guoymdeMacBook-Pro`）；也可在终端用 `cshare master --name 自定义名` 手动指定

本机已安装：`~/Applications/cshare-topbar.app`，并把 CLI 拷到 `~/.local/bin/cshare`（终端可直接 `cshare status` / `cshare run -- ...`）。
重新构建 app + dmg：`./macapp/build.sh`（需要 Xcode 命令行工具；源码在 `macapp/main.swift`、`macapp/Info.plist`、`macapp/cshare.icns`）。

## Windows 管理面板（cshare-panel.exe / 安装包）

`dist/cshare-windows-setup.exe` 是 Windows 安装包（x64，默认按当前用户安装、无需管理员），包含管理面板 `cshare-panel.exe` 与命令行 `cshare-cli.exe`。
安装完成后自动启动「cshare 管理面板」，并创建开始菜单和桌面快捷方式；也可以随时从开始菜单打开。

- **免密自动加入集群（默认，零配置）**：首次打开无需任何设置即自动启动内置 `cshare master`（监听 `:7979`，无口令开放模式），通过局域网 UDP 7978 与其他 master 自动发现并选举 leader：被选为 **Leader** 时统一调度，否则自动作为 **Follower** 接入 leader 并贡献本机算力，本机看板照常显示全局状态并可逐核勾选本机算力
- **角色**：默认「自动加入集群（Master）」；也可在「设置」切换为「纯工作节点（Agent）」——不参与选举、不提供看板，自动发现并加入 leader 并采用发现应答里的集群口令完成自动认证（免密）
- **概览**：集群角色（Leader / Follower → leader 名称与地址）、在线节点、总槽位、运行中 / 排队中 / 已完成 / 失败统计，本机服务与节点负载（含当前版本号），以及已发布升级包版本 / leader 已缓存平台 / 可升级在线节点数，每 2 秒自动刷新（选举期间 503 自动等待重试）
- **设置**（均为可选覆盖）：监听地址（默认 `:7979`）、口令 Token 留空 = 免密 / 自动认证、节点名称（默认主机名）、并发槽位（留空 = 调度中心全部核心、工作节点核数-1）、Master 模式下本机是否同时作为 worker（默认开启）；保存并应用后立即重启服务生效
- **节点 / 任务**：集群节点列表（含节点版本号、已发布升级包与升级进度：待升级 / 下载中 / 校验中 / 等待任务结束 / 重启中 / 已升级 / 失败；发布升级包后选中节点点「升级所选节点」调用 `POST /api/upgrade/start` 下发）与任务批次进度列表（含发起人 `submitted_by`）
- **环境**：查看各节点探测到的构建工具链（C/C++、Go、Node.js、Python、Rust、Git 的安装状态与版本，每 2 秒随 `/api/state` 刷新）与便携环境包缓存（`nodes[].envs`：已缓存版本、按需下载进度 %、失败原因）；选中缺少 C/C++ 编译器的节点（典型：未装 Visual Studio / MSVC / gcc / clang 的 Windows 机器）可一键下发 `POST /api/nodes/{id}/env/install`（`{"toolchain":"c"}`），节点在下一次心跳接收后在后台下载 zig（自带 clang 与标准库，约 75MB）并自动配置到任务 PATH（`cc` / `gcc` / `clang`），列表实时显示排队、下载进度（%）与失败原因；节点名称默认使用与 macOS / 看板一致的主机名
- **日志**：查看当前服务日志（`~/.cshare/logs/master.log` 或 `agent.log`），可用记事本打开
- **打开 Web 看板**：一键打开本机 `http://127.0.0.1:7979/` 全局看板（follower 自动代理到 leader；Agent 模式自动带上发现到的地址与口令）
- 关闭窗口时最小化到系统托盘，服务继续在后台运行；托盘菜单选择「退出」才会停止服务（退出或强杀面板时自动结束内置 `cshare-cli.exe`，不留孤儿进程）；再次启动会唤起已有窗口
- 配置存 `~/.cshare/app.json`（与 macOS 菜单栏应用共用格式）；支持 `CSHARE_HOME` 环境变量覆盖数据目录

重新构建：`.\winapp\build.ps1`（需要 Go 1.22+ 与 Inno Setup 6；只构建两个 exe 加 `-SkipInstaller`）。构建时自动从 `internal/proto/proto.go` 读取版本号，通过 `-ldflags` 注入 Version / Commit / BuildTime（与 `build.sh` 一致），并刷新 `dist/manifest.json` 的 windows/amd64 条目，便于 `cshare upgrade --from-dir dist` 发布升级包。源码在 `winapp/`，安装包脚本在 `winapp/installer/cshare.iss`。

## 快速开始（每台机器跑同样的程序）

不再需要预先指定哪台是 master：**每台机器都运行 `cshare master`**（或打开 `cshare-topbar.app`），局域网 UDP 自动发现后会选出一个 leader 统一调度，其余机器自动作为 follower 把本机算力接入。任意一台机器都能提交任务和查看看板。

**1. 分发二进制**（`cshare/dist/` 目录）

| 机器 | 文件 |
|---|---|
| macOS Apple Silicon | `dist/cshare-darwin-arm64` |
| macOS Intel | `dist/cshare-darwin-amd64` |
| Windows x64 | `dist/cshare-windows-amd64.exe` |
| Linux x64 | `dist/cshare-linux-amd64` |

拷贝方式随意：`scp`、AirDrop、U 盘。macOS 上第一次运行可能需要 `chmod +x cshare-*`（或右键打开放行 Gatekeeper），Windows 的 exe 可能需要在防火墙提示里点「允许」（首次监听 7979 时）。

**2. 每台机器运行同样的命令**

```bash
# Mac mini
./cshare-darwin-arm64 master --name mac-mini
# Windows 台式机
cshare-windows-amd64.exe master --name win-pc
# Intel Mac
./cshare-darwin-amd64 master --name my-mac
```

- 默认全部 CPU 核心参与（`--slots N` 可限制最大槽位，控制台还能逐核勾选）
- 想要口令校验：每台都加 `--token mysecret`（不加即无口令开放模式，见下文）
- 启动后 1~2 秒内自动完成选举：任意一台打印「已当选集群 leader」，其余打印「已加入集群：leader = http://…」并自动接入本机算力；leader 掉线后存活机器自动重选
- 首次监听 macOS 可能弹窗询问是否允许接受传入连接，选允许；只需 master 所在机器放行入站 TCP 7979（UDP 7978 用于互相发现）

**3. 提交任务 / 查看状态（任意一台机器都行，零配置）**

```bash
cshare status                 # 看到全部机器的节点（含 follower 接入的算力）
cshare run -- 'uname -a'      # 任意有空槽的节点执行，回显 stdout
```

- 每台机器的本机看板 `http://127.0.0.1:7979/`（局域网 `http://<IP>:7979/`）都显示**整个集群**的节点/任务，并保留本机的「本机算力」勾选面板
- 如果本机是 follower，`cshare run` / 看板请求会自动代理到 elected leader；也可以显式指定 `--master http://<IP>:7979`
- 纯工作节点也仍支持：不想跑 master 的机器可以直接 `cshare agent`（自动发现 leader 并加入）

> 旧用法（单 master + 各机器 agent）仍然兼容：只有一台机器跑 master、其他机器跑 `cshare agent --master ...` 也能工作；只是现在不再需要手工指定 master。
>
> 无口令开放模式：所有 master 都不带 `--token` 时（`cshare-topbar.app` / `cshare.app` 默认如此），局域网内任意机器运行 master 或 agent 都能自动发现并加入。

## 使用手册

### 0) 自动发现 / 自动选举 leader（零配置）

- **master 侧**：默认开启局域网 UDP 7978 自动发现（`--discover=false` 关闭，关闭后本机直接作为独立 leader、不做选举；`--discover-port N` 或环境变量 `CSHARE_DISCOVER_PORT` 改端口）。
- **自动选举**：每个 master 周期性互相探测（每轮 0.5s），已有 leader 时新加入的 master 直接跟随（不抢占）；leader 超过约 2.5s 没有应答则存活 master 中实例 ID 最小者自动成为新 leader，其余切换到新 leader；两个 leader 意外相遇时 ID 较大的自动降级。选举不依赖固定机器，谁先/谁常开都可以。
- **follower 行为**：follower 的 master 不单独调度，所有 `/api/state`、`/api/jobs`、`/api/bundles`、`/api/agent/*` 等请求反向代理给 leader；`/api/state` 返回 leader 的全局数据并把 `local` 换成 follower 本机的资源勾选，所以每台机器的看板都显示全局状态、本机算力面板仍可勾选（改动会同步到 leader 的调度槽位）。选举进行中的短暂 1~2 秒接口返回 503，客户端自动重试。
- **agent 侧**：其他机器直接 `cshare agent`（不传 `--master` / `--token`）→ 自动探测同网段 master（UDP 7978）→ 采用发现应答里的集群口令 → 自动注册加入；暂时没有 master 时每 2 秒重试，master 后启动也能自动加入。
- **故障与限制**：leader 挂掉后任务队列在内存中会丢失（当前任务/历史记录不跨节点复制），但各机器节点会自动重连到新 leader（节点 ID 不变，本机算力勾选保留）；跨网段 UDP 被隔离时可能各自选出 leader（多 leader 分区），请确保机器在同一广播域/VLAN。
- **CLI 侧**：`run` / `status` / `jobs` / `nodes` / `cancel` 未指定 `--master`（及 `$CSHARE_MASTER`）时同样自动发现 master 并取口令，`cshare run -- 'uname -a'` 即可在局域网任意机器零配置提交。
- 显式传了 `--master` 或 `$CSHARE_MASTER` 时行为不变（手动地址优先）；只缺 `--token` 时也会尝试用发现应答补上（地址匹配时）。
- 安全说明：发现应答默认携带集群口令（局域网 UDP 明文，与 HTTP 明文同级）；敏感网络可用 `--discover-token=false`（节点需显式 `--token`）或 `--discover=false` 完全关闭发现。
- 无口令开放模式：master 不带 `--token` 启动时即开放模式，局域网内任意机器直接 `cshare agent` / `cshare run` 即可发现并加入，无需口令（本机 `cshare.app` / `cshare-topbar.app` 默认就是无口令启动）；需要校验时给 master 加 `--token <口令>`。

### 0.5) 本机算力：在控制台勾选启用哪些资源

- 打开本机看板（`http://127.0.0.1:7979/`），顶部「本机算力」面板把本机的 CPU 核心槽位逐个列成复选框，**默认全部勾选（全部参与）**。
- 取消勾选某些核心：立即生效，主控不再向本机派发超过已勾选数量的并发任务；已在运行的任务继续跑完，排队任务转给其他节点（没有其他节点时继续等待）。「全选」「全不选」可一键切换；全部取消时本机不领取新任务。
- 勾选结果持久保存在数据目录的 `local_resources.json`（默认 `~/.cshare/master/local_resources.json`），重启后保持；本机最大槽位数默认等于核数，可用 `master --slots N` 限制。
- 仅本机访问（回环或本机网卡地址）可修改，远程打开看板只读；接口：`POST /api/local/resources`，body `{"units":[true,false,...]}`，返回更新后的 `local` 视图。
- follower 上同样生效：修改后立即通过 `POST /api/nodes/{id}/slots` 把本机启用槽位数同步给 leader；leader 切换时后台每秒重试同步，重启/重选后勾选配置从本机 `local_resources.json` 恢复。

### 0.6) 环境管理：在控制台为节点探测 / 一键配置构建工具链

- 看板「环境管理」面板列出每个节点已探测到的工具链：C/C++ 编译器、Go、Node.js、Python、Rust、Git（名称、版本、路径，悬停查看）。
- 节点缺少 C 编译器（典型：Windows 机器没有装 Visual Studio / gcc / clang）时，面板上会显示「⬇ 安装 C/C++ 编译器」按钮。点击后 master 通过心跳把安装请求下发到该节点，节点在后台下载 **zig**（自带 clang 与 C 标准库，无需装 Visual Studio）到 `<workdir>/tools/zig`，并在 `<workdir>/tools/bin` 生成 `zig` / `cc` / `gcc` / `clang` 包装命令；**之后该节点上的所有任务自动把 `tools/bin` 加入 PATH**，`cc ...` 直接可用。
- 下载源默认走国内可访问的 npmmirror（`@ryoppippi/zig-*` npm 包，约 75 MB），失败时回退到 ziglang.org 官方包；安装进度（下载百分比）实时显示在看板上，失败会显示原因并可点「重试安装」。
- 仅当机器上没有系统 C 编译器时才生成 `cc`/`gcc`/`clang` 别名，不会覆盖已有的 MSVC / Xcode / gcc 工具链；`zig` 命令始终可用。
- 接口：`POST /api/nodes/{id}/env/install`，body `{"toolchain":"c"}`（仅支持可自动安装的工具链，当前为 `c`）。安装请求会一直排队直到该节点上线并接收；状态随 `GET /api/state` 的 `nodes[].toolchains` 与 `nodes[].env_pending` 返回。

### 0.7) 便携环境包：`--env node@22`（节点零依赖）

节点不需要预装 Node / Python / 编译器：任务用 `--env` 声明所需环境，**节点首次执行时自动下载对应平台的免安装包并缓存**（`<workdir>/envs/<id>-<version>/`），之后该任务及所有同环境任务直接复用，无需在每台机器上手工装环境。

```bash
cshare run --env node@22 -- "node -v && npm -v"
cshare run --env python@3.12 -- "python3 -V && python3 -m pip --version"
cshare run --env zig -- "zig version"
cshare run --env FOO=bar --env node@22 -- "echo $FOO && node -v"   # K=V 仍是环境变量
```

- 支持 `node`（`--env node`、`@20`/`@22`/`@24`/`@26`，默认 22.12.0，含 npm）、`python`（`@3.11`/`@3.12`/`@3.13`/`@3.14`，默认 3.12.16，python-build-standalone，含 pip/venv）、`zig`（自带 clang/libc，可当 `cc` 用）。
- 平台 `darwin-arm64` / `darwin-amd64` / `linux-amd64` / `linux-arm64` / `windows-amd64` 各自拉取本平台包（Windows 自动选 `node.exe` / `python.exe` 布局）。
- 下载源优先国内镜像（node：npmmirror 二进制镜像；python：npmmirror 的 `python-build-standalone`；zig：npmmirror npm 包），失败自动回退官方源（nodejs.org / GitHub / ziglang.org）。
- 执行时 PATH 前置所声明环境包的 bin 目录，再是 cshare 的 `tools/bin`，最后是系统 PATH；环境下载不计入任务超时。若某节点无法下载（例如离线/防火墙），任务在该节点失败并给出原因，其他节点不受影响。
- 看板「环境管理」面板每个节点新增「便携环境」一行，显示已缓存版本、按需下载进度（%）与失败原因；状态随 `GET /api/state` 的 `nodes[].envs` 返回（`key` / `id` / `version` / `installed` / `installing` / `progress` / `error`）。
- 依赖闭包提示：`node_modules` / Python 第三方包不随环境包分发——本地已有就随 `--sync .` 一起打包上传，或在任务里 `npm ci` / `pip install`（节点需能访问相应源）。

### 0.8) 多平台自升级：`cshare upgrade`（升级后自动清理旧备份）

新版本只需在一台机器上构建并发布一次，各平台节点（macOS arm64/amd64、Windows amd64、Linux amd64/arm64）会从 leader 拉取对应平台的二进制、校验 sha256、等当前任务跑完后原地替换并重启；升级成功重新接入集群后**自动删除旧版本备份（`.bak`）与临时文件**。

```bash
# 1) 构建（build.sh 会注入版本号/commit 到二进制，并生成 dist/manifest.json）
./build.sh
# 2) 发布 dist/ 到 leader 并升级全部在线节点（等节点完成后返回）
cshare upgrade --from-dir dist
# 只升级某台 / 某个池；只查看状态；只发布不下发
cshare upgrade --node yms-Mac-mini
cshare upgrade --pool windows-amd64 --from-dir dist
cshare upgrade --check
cshare upgrade --from-dir dist --publish-only
```

- 版本号来自 `build.sh` 的 `CSHARE_VERSION`（默认 `0.8.5`）与 git short commit / 构建时间；`cshare version` 可查看。`cshare upgrade` 会把 `dist/manifest.json`（版本 + 各平台 sha256）和二进制上传到 leader 的 `<data>/upgrades/<version>/` 缓存，节点只经 leader 在局域网内下载（`GET /api/upgrades/{version}/{os}/{arch}/bin`），无需各节点能访问外网。
- 下发通过心跳进行（`HeartbeatResp.upgrade`，带版本/尝试号/sha256/相对 URL）；节点状态（`pending` / `downloading` / `verifying` / `waiting` / `applying` / `failed` / `done`）随 `GET /api/state` 的 `nodes[].upgrade` 返回，看板节点卡片显示当前版本、可升级按钮与升级进度；顶部 `upgrade` 字段为已发布版本与已缓存平台。
- 节点收到升级指令后：下载到 `<workdir>/upgrade/cshare.new` → 校验 sha256 → 停止拉取新任务并等待运行中的任务结束 → 替换并重启。应用前写 `<workdir>/upgrade/pending.json` 升级标记，并在 `<workdir>/upgrade/cshare.bak` 保留旧版本（Windows 为 exe 旁的 `.bak`）。
- **平台差异**：macOS / Linux 用原子 rename 替换并 `syscall.Exec` 原地重启（PID 不变，菜单栏应用无感；若二进制在 `.app` 包内会自动 `codesign --force --deep --sign -` 重签）。Windows 把运行中的 exe 改名为 `.bak` 后换上新的：在管理面板（`CSHARE_PANEL=1`）下写入 `<exe>.upgrade` 标记由面板自动重启服务；独立运行则拉起新进程后退出旧进程。
- **失败处理**：sha256 不匹配、下载失败等会记为 `failed` 并显示原因，重新执行 `cshare upgrade`（或看板点「重试」）会以新的尝试号重发；已是最新版本的节点自动跳过，`--force` 可强制重装。
- **防误降级**：节点当前版本已高于 leader 上已发布的版本时（例如刚升级完、leader 切换到一台还保存着旧发布清单的机器），`cshare upgrade --check` 显示「已高于已发布包（无需升级）」，看板不再显示「可升级」按钮，`POST /api/upgrade/start` 也会跳过该节点；确需降级可在 CLI 加 `--force`。
- **旧备份清理**：新进程启动并成功注册到 leader 后，读取升级记录确认当前版本等于目标版本，即删除旧版本备份、下载临时文件与升级标记并记录日志；删除失败（如旧进程尚未完全退出）会重试，仍失败则留到下次启动再试。
- 注意：**首次**从还不认识升级协议的旧版本升级时，需要先手工替换一次（或走一次性任务），之后即可全自动升级；leader 重启（包括自升级）会丢失内存中的任务队列/批次历史（既有行为），升级完成后由所有节点重新注册恢复。
- 测试：`internal/master/upgrade_test.go`（发布/校验/下发/失败重试/完成）、`internal/agent/upgrade_test.go`（成功后清理 bak、版本不符保留、过期尝试号忽略）。

### 1) 通用任务：`cshare run`

```bash
cshare run -- 'uname -a'                             # 单任务，打印完整 stdout 与退出码
cshare run --pool any -- 'go version'                # 任意节点
cshare run --pool darwin-arm64 -- 'make -j8'         # 只发给 Mac mini
cshare run --timeout 30 -- 'sleep 100'               # 超时被杀，状态 timeout
cshare run --retry 2 -- 'flaky-test'                 # 失败/超时自动重试 2 次（每次重新排队，优先换个节点）
```

常用参数：`--master` `--token` `--pool` `--sync DIR`（可用 `--exclude PAT` 或 `DIR/.cshareignore` 额外排除）`--dir SUB` `--items FILE` `--artifact GLOB`（可重复）`--collect DIR` `--env K=V`（环境变量）或 `--env node@22`（便携环境包，可重复）`--timeout 秒` `--retry N` `--name 批次名` `--label 任务名` `--wait=false` `--quiet`。
环境变量 `CSHARE_MASTER` / `CSHARE_TOKEN` 可省掉每次都传 `--master/--token`。

### 2) 切片并行：`--items`

`--items FILE`：每行一个任务项（空行和 `#` 开头忽略），命令里的 `{item}` 或 `{}` 会被替换成该项（自动做 shell 转义，**不要再手动套引号**）。

```bash
# 22 个独立脚本单元，7 个槽位一起跑
seq 1 22 > units.txt
cshare run --items units.txt -- 'sleep 5; echo done {item}'
```

### 3) 分布式编译（核心用法）：`--sync` + `--items` + `--artifact` + `--collect`

先写一个真实 C 示例（本仓库联调用的就是它）：25 个 `.c`，每个文件一个编译单元。

```bash
cd myproj
ls src/*.c > c_files.txt                 # 每行 src/xxx.c

cshare run \
  --sync . \                             # 打包当前目录上传为代码包（排除 .git/node_modules 等）
  --pool darwin-arm64 \                  # 编译产物只在同系统同架构通用；这里只发给对应池
  --items c_files.txt \                  # 每个 .c 生成一个任务
  --artifact 'src/*.o' \                 # 任务结束后回收到这些文件
  --collect ./lib \                      # 把所有节点回收的 .o 解压合并到本地 ./lib
  --label compile \
  -- 'cc -O2 -c {item} -o {item}.o'
# → 渲染出的每条子任务命令形如：cc -O2 -c src/f00.c -o src/f00.c.o

# 链接在本机做（或再提交一个单任务）
cc lib/src/*.o -o app && ./app
```

实测（本机 3 个模拟节点、7 槽）：25 个编译单元 → 墙钟 22.7s，累计耗时 142s，**平均并行度 6.3×**，25 个 `.o` 全部回收，链接运行通过。

要点：
- `--sync` 只在内容变化时产生新 bundle（内容 sha256 前 12 位做 ID），节点按 ID 缓存，不会重复下载；每个任务执行时把 bundle **复制到独立工作目录** `runs/<taskID>`，并发任务互不污染，结束即删
- 代码包上限 **压缩后 512MB**（按 gzip 后的 `.tgz` 大小判断，原始目录过大只做 4GB 保护性中止）；默认排除 `.git .hg .svn .idea .vscode .cshare node_modules .venv` `venv __pycache__ .DS_Store`；还可额外排除：`--exclude PAT`（可重复；不带 `/` 匹配任意层级名称如 `.repos`、`*.log`，带 `/` 匹配相对路径如 `apps/*/dist`，`**` 匹配任意层目录如 `docs/build/**`）或在同步根目录放 `.cshareignore`（每行一个模式，`#` 注释，如写 `.repos`）。超过上限时错误信息会列出占用最大的顶层目录，方便决定排除什么
- **任务工作目录 `runs/<taskID>` 在任务结束（成功、失败或重试）后立即删除**：构建产物必须在提交时用 `--artifact` 声明（支持 `* ? []`，匹配到目录会递归打包），需要落到本地再加 `--collect DIR`；否则节点上的输出会随工作目录一起清掉，事后无法从节点取回
- 无 `--sync` 时任务在节点空目录里执行（只适合 `uname`、`go version` 这类不依赖源码的命令）
- `--dir sub` 指定任务在代码包内的子目录执行
- `--collect` 解压合并所有命中产物到本地目录（保留相对路径）

### 4) 按语言/场景的组合

```bash
# Go：包级测试分片（三台机器 --pool any 一起跑，节点需各自装好 Go 与依赖缓存）
go list ./... > pkgs.txt
cshare run --sync . --pool any --items pkgs.txt --timeout 900 -- 'go test {item}'

# Rust：多 crate / 多个二进制，同样按成员切
cshare run --sync . --pool any --items crates.txt -- 'cargo build -p {item} --release'

# Java：多模块
cshare run --sync . --pool any --items modules.txt -- 'mvn -q -pl {item} -am package -DskipTests'

# 前端 / 任意脚本：按文件或用例切
cshare run --sync . --pool any --items cases.txt --artifact 'out/*.json' --collect ./out -- './run_case.sh {item}'

# C/C++ 多机同池（同系统同架构的多台机器时）：完全一样的 --items 用法，自动分散到各节点
```

> `make -j` 是单机内并行，不会跨机器；跨机器要按编译单元切（上面方式）。单机池时用 `--sync . -- make -jN` 也能直接吃满该节点。

### 5) 查看 / 管理

```bash
cshare status                 # 总览：节点表 + 最近批次
cshare status --watch         # 每 2 秒刷新
cshare status --json          # 原始 JSON（脚本用）
cshare nodes                  # 只看节点
cshare jobs -n 20             # 批次列表
cshare cancel <job-id>        # 取消该批次里还在排队的子任务（运行中的会跑完）
cshare retry <job-id>         # 只把该批次里失败/超时/失联的子任务按原样重新提交为一个新批次
cshare retry <job-id> --retry 2   # 重试时覆盖这些任务的自动重试次数
```

### 5.1) 失败处理与自动重试（重新分配）

- **自动重试 `--retry N`**：任务非 0 退出或超时（`failed` / `timeout`）时，如果还有重试次数，master 不把它记为终态，而是重新放回 `pending` 队列等待重新分配；每次重试优先交给**另一个在线且有空槽的匹配节点**（记录失败过的节点 `FailedNodes`，该节点在别的节点可用时不会再次抢到这个任务；如果当前没有其他可用节点，就由原节点重试，单节点集群同样可用）。总尝试次数 = `1 + N`（N 上限 20）。
- 日志会记录 `任务重试: t-xxx 第 1/3 次尝试在节点 node-a 失败（failed）→ 重新入队，优先分配给其他节点`，成功后不再输出重试提示；全部重试用尽后按最后一次结果记为 `failed` / `timeout`（保留最后一次的 exit code、stdout/stderr 尾巴与错误原因）。看板里处于重试排队的任务状态显示为「重试中」，详情里有「尝试 N 次」。
- 重试会清空上一次尝试的输出与产物（下次 `Pull` 时重置），避免混在一起；成功后的产物照常回收。
- **节点失联**：默认仍会重新入队一次（第二次失联标 `lost`）；设了 `--retry N` 时总尝试次数放宽到 `1 + N`。
- **leader 自己最后升级**：一轮升级里 leader 的本机节点会等其他目标节点都完成（或失败，或等待超过 60s）后才开始升级自身，避免 leader 先重启导致内存里的升级进度/指令丢失、其余节点收不到升级命令（leader 重启后 wheel 升级包清单从磁盘恢复）。
- **`cshare retry <job-id>`**：按原 TaskSpec（命令、池、代码包、环境、产物规则、超时、重试次数）把该批次中 `failed` / `timeout` / `lost` 的子任务重新提交为一个新批次（名称默认「重试 <原批次名>」，可用 `--name` 指定；`--retry N` 可覆盖重试次数；`--wait=false` 只提交不等待）。没有失败任务时会提示无需重试。已完成或已取消的子任务不会被重复提交。

### 6) Web 看板

![看板预览](docs/dashboard.png)

`http://<master-ip>:7979/` —— 概览卡（在线节点/核数槽位/运行/排队/完成/失败）、节点卡片（槽位方块、CPU%、内存、负载、心跳）、环境管理（各节点工具链探测与一键安装）、任务批次进度条、最近任务表、实时日志面板；点任意任务行右侧滑出详情：完整命令、状态、退出码、stdout/stderr、产物下载。
看板数据接口带 `?token=`（启动 master 时打印的地址已带）。若未带 token 会提示输入，浏览器会记住。

日志：看板「日志」面板实时显示 master 与任务日志（任务发出/结束与节点上的完成/失败行都带节点名，如 `任务发出: t-xxx → 节点 yms-Mac-mini`），保留最近 2000 条在内存环形缓冲中，每 1.5s 增量刷新（`GET /api/logs?after=<seq>`），右上角「清空」调用 `DELETE /api/logs` 清空记录（同时通知其他已打开的看板）；清空只针对看板记录，不截断磁盘上的 `app.log` / `master.log`。follower 的看板会代理到 leader 查看集群日志。

任务列表固定高度（约 10 行）内部滚动、表头吸顶；「发起」列与任务详情显示提交者。任务批次卡片右侧显示耗时（运行中为「已用 xx」，结束后为「耗时 xx · Ns 前」，悬停可看创建/结束时刻）。节点卡片显示版本号；有已发布升级包时，落后节点显示「可升级 → vX」与「升级」按钮，升级过程中显示下载/校验/等待空闲/重启进度与失败原因。`cshare run` 会自动带上 `user@host`（`POST /api/jobs` 的 `submitted_by`，如 `ymguo@yms-Mac-mini`），旧版客户端未带时回退为请求来源 IP；任务批次卡片、日志（`新任务 ... 发起=...`）同样记录。

### 7) 任务状态与退出码

状态：`pending` 排队 → `running` → `done` / `failed` / `timeout` / `canceled` / `lost`。带 `--retry` 时失败/超时的任务会先回到 `pending` 重新排队（优先换节点），尝试次数用尽后才进入 `failed` / `timeout`。
`cshare run` 等任务结束：全部成功退出码 0；有失败/超时退出码 1（并打印失败任务的 stderr 末尾 12 行）。
`--wait=false` 立即返回批次 ID，之后用 `cshare status` 或看板跟踪。

## 防火墙 / 网络

- 只需在 **master 所在机器** 放行入站 **TCP 7979**（`--listen` 可改端口：`--listen :8888`）
  - macOS：系统设置 → 网络 → 防火墙 → 允许 `cshare-*` 接受传入连接（或关闭防火墙）
  - Windows 台式机若作为 master（不推荐，作 agent 不需要入站）：
    `netsh advfirewall firewall add rule name="cshare" dir=in action=allow protocol=TCP localport=7979`
- agent 只发出站请求，无需入站规则
- 三台须在同一局域网/路由器下（公司网络若开了 AP 隔离/客户端隔离，机器间访问不到 → 换家用路由器或开热点）
- 验证连通性：在 Windows 上 `curl http://192.168.1.20:7979/api/health` 应返回 `{"ok":true,...}`
- 安全：无 TLS，仅适用于可信局域网；**务必设置 `--token`**（否则同网任何设备都能提交任务）；不要直接暴露公网；跨网用 Tailscale/ZeroTier 等虚拟组网（相当于同局域网，直接填虚拟 IP 即可）

## 常驻运行（可选）

**macOS（Mac mini）launchd** —— 保存为 `~/Library/LaunchAgents/com.cshare.master.plist`：

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>com.cshare.master</string>
  <key>ProgramArguments</key>
  <array>
    <string>/usr/local/bin/cshare-darwin-arm64</string>
    <string>master</string><string>--token</string><string>mysecret</string>
    <string>--name</string><string>mac-mini</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardOutPath</key><string>/tmp/cshare-master.log</string>
  <key>StandardErrorPath</key><string>/tmp/cshare-master.err</string>
</dict>
</plist>
```

```bash
mkdir -p /usr/local/bin && cp dist/cshare-darwin-arm64 /usr/local/bin/
launchctl load ~/Library/LaunchAgents/com.cshare.master.plist
# 停止：launchctl unload ...
```

> launchd 启动的进程没有终端的 PATH；任务命令若依赖 Homebrew 等路径，在命令里写 `export PATH=/opt/homebrew/bin:$PATH; ...` 或用绝对路径。

**Windows 台式机（agent 开机自启）** —— 管理员 cmd：

```bat
schtasks /Create /F /TN "cshare-agent" /SC ONSTART /RU SYSTEM ^
  /TR "\"C:\cshare\cshare-windows-amd64.exe\" agent --master http://192.168.1.20:7979 --token mysecret --name win-pc --quiet"
```

**本机**：直接 `nohup ./cshare-darwin-amd64 agent --master ... --token ... --name my-mac --quiet >/tmp/cshare-agent.log 2>&1 &`，或仿照上面的 launchd plist。

## 限制与注意事项

- 单任务 stdout / stderr 各截断 1MB（超出有提示）；单个任务产物 zip ≤ 512MB（单文件 ≤ 256MB，单任务产物合计 ≤ 512MB）；代码包压缩后 ≤ 512MB
- `--artifact` 只支持 `* ? []` 通配（不支持 `{a,b}`）；只能相对工作目录，不能写绝对路径
- Windows 上命令用 `cmd /C` 语法；`{item}` 占位符不要手动加引号（工具按当前提交机 OS 自动转义；从 mac 给 Windows 池提交含空格/特殊字符的 items 时，请改在 Windows 上用 exe 提交）
- 代码包（`--sync`）里的相对符号链接会被保留；Windows 节点无 symlink 权限时自动改为拷贝链接指向的真实文件/目录（越界/悬空链接丢弃），所以含 `.claude/skills -> ../.agents/skills` 这类软链的仓库也能在 Windows 跑。若 `pnpm install` 在该 Windows 节点报 `Failed to create symlink ... 句柄无效`，在安装目录的 `pnpm-workspace.yaml` 加 `nodeLinker: hoisted`（不用 symlink 的扁平布局）再装
- 取消（`cancel`）只取消排队中的子任务；已开始运行的任务没有强制 kill（会正常跑完，超时由 `--timeout` 兜底）
- 自动重试（`--retry`）要求任务可重复执行（重新排队会清空上次输出/产物并重跑整个命令；注意重试等待期间原任务已失败，前一次尝试可能已产生部分副作用）；节点失联判定 60s：默认运行中任务重排一次，第二次失联标 `lost`；带 `--retry N` 时总尝试次数为 `1 + N`
- master 状态全在内存，重启或 leader 故障重选后任务/节点历史清空（bundle 与产物缓存文件保留）；节点会每 3s 自动重连重新注册
- 未知 agent 依赖的隔离：任务以 agent 的 OS 用户权限运行，没有沙箱，只能把集群给可信的人/机器用
- 不做的：跨架构二进制兼容（见开头「节点池」）、对 `make/ninja/cargo` 的源码级分布式改造（按单元切分由 `--items` 完成）、任务间依赖 DAG

## 故障排查

| 现象 | 处理 |
|---|---|
| `连接 master 失败` / 节点一直不在线 | 同网段？master 机器防火墙放行 7979？`curl http://<master-ip>:7979/api/health` 有响应吗？`--master` 是否漏了 `http://` |
| `HTTP 401` | `--token` 与 master 不一致（或环境变量 `CSHARE_TOKEN`） |
| 任务一直排队 / 提示「没有在线节点匹配池」 | `cshare nodes` 看在线节点的池名；`--pool arm64` 只匹配 arm64 架构，`--pool darwin-arm64` 只匹配精确池 |
| 任务失败 `working directory not found` | `--dir` 写错，或忘了 `--sync`（没有代码包时只有空目录） |
| Windows 任务换行/中文乱码 | cmd 默认 GBK；需要 UTF-8 输出时命令里先 `chcp 65001>nul & ...` |
| Windows 任务报 `prepare workspace: symlink ... The handle is invalid` | v0.8.8+ 已自动解引用为副本（升级节点即可）；旧版本可先 `--exclude` 含软链的目录 |
| 任务失败要复现 | `cshare run` 失败时会打印 stderr 末尾；或看板点该任务看完整 stdout/stderr，或 `curl -H 'X-CShare-Token: ...' http://<master>:7979/api/task/<task-id>` |
| 磁盘占用变大 | `~/.cshare/master/bundles`（按内容缓存）可整体删除；`~/.cshare/agent/bundles` 每节点保留最近 8 个；`runs/` 任务结束即删 |

## 目录结构 / 开发

```
cshare/
├── main.go                     CLI 入口（master / agent / run / status / nodes / jobs / cancel / retry / upgrade）
├── internal/
│   ├── proto/proto.go          线上数据结构（Node/Task/Job/State…）
│   ├── master/                 调度器 + HTTP API + 看板（store.go / server.go / web/dashboard.html）
│   ├── discovery/              局域网 UDP 7978 自动发现（master 应答，agent/CLI 探测）
│   ├── agent/                  工作节点（注册/心跳/拉任务/执行/打包产物；bundle.go 解压缓存、proc_*.go 杀进程树）
│   └── cli/                    客户端命令实现（run.go / status.go / retry.go / upgrade.go / client.go）
├── macapp/                     macOS 菜单栏应用（SwiftUI，构建 cshare.app / dmg）
├── winapp/                     Windows 管理面板（Go + walk，原生 Win32 GUI）
│   ├── main.go / ui.go         入口与界面（概览 / 节点 / 任务 / 设置 / 日志 / 托盘）
│   ├── config.go               读写 ~/.cshare/app.json，生成 cshare 服务命令行
│   ├── process.go              启动/停止 cshare-cli.exe（Job Object 随面板退出自动结束）
│   ├── api.go                  局域网自动发现（复用 internal/discovery）+ 轮询 master /api/state
│   ├── app.manifest / app.ico  清单与图标（rsrc 生成的 rsrc_windows_amd64.syso）
│   ├── build.ps1               构建面板 + CLI + 安装包
│   └── installer/cshare.iss    Inno Setup 安装包脚本
├── build.sh                    交叉编译四个平台到 dist/
├── dist/                       已构建好的二进制
├── AGENTS.md                   面向 AI agent / 协作者的开发指南（产品意图、代码地图、构建发版约定、排障经验）
└── README.md                   用户使用手册
```

```bash
# 重新构建（需要 Go 1.22+；本机工具链在 ~/.workbuddy/toolchains/go/bin）
export PATH=$HOME/.workbuddy/toolchains/go/bin:$PATH
./build.sh
# 本地联调：起 master（自带 worker）+ 两个模拟节点，然后 run 任务、打开看板
./bin/cshare master --listen :7979 --token test123 &
./bin/cshare agent --master http://127.0.0.1:7979 --token test123 --name node-b --slots 2 &
./bin/cshare run --token test123 -- 'uname -a'
```
