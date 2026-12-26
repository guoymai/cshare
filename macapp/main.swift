import AppKit
import Darwin
import Foundation

// MARK: - Wire models (subset of cshare /api/state)

struct NodeInfo: Decodable {
    let id: String
    let name: String
    let pool: String
    let cores: Int
    let slots: Int
    let running: Int
    let cpu_usage: Double
    let mem_total: UInt64
    let mem_used: UInt64
    let last_seen: Int64
}

struct JobInfo: Decodable {
    let id: String
    let name: String
    let status: String
    let total: Int
    let pending: Int
    let running: Int
    let done: Int
    let failed: Int
}

struct TaskInfo: Decodable {
    let id: String
    let job_name: String?
    let label: String?
    let cmd: String
    let status: String
    let node_name: String?
    let created_at: Int64
    let started_at: Int64?
    let finished_at: Int64?
    let duration_ms: Int64?
}

struct StatsInfo: Decodable {
    let nodes: Int
    let online_nodes: Int
    let total_cores: Int
    let total_slots: Int
    let running: Int
    let pending: Int
    let done: Int
    let failed: Int
    let active_jobs: Int
}

struct ClusterInfo: Decodable {
    let role: String
    let node_id: String
    let leader_id: String?
    let leader_url: String?
    let leader_name: String?
    let peers: Int
}

struct StateResponse: Decodable {
    let now: Int64
    let version: String
    let nodes: [NodeInfo]
    let jobs: [JobInfo]
    let tasks: [TaskInfo]
    let stats: StatsInfo
    let cluster: ClusterInfo?
}

// MARK: - AppDelegate

final class AppDelegate: NSObject, NSApplicationDelegate, NSMenuDelegate {
    let masterPort = 7979
    let stateDir = FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent(".cshare")
    let logPath: URL = FileManager.default.homeDirectoryForCurrentUser.appendingPathComponent(".cshare/app.log")

    var statusItem: NSStatusItem!
    var timer: Timer?
    var masterProc: Process?
    var state: StateResponse?
    var serverUp = false
    var refreshing = false
    var isMenuOpen = false
    var lanIP: String?
    var logFileHandle: FileHandle?

    // MARK: lifecycle

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.accessory)
        lanIP = Self.localIPv4("en0")
        setupStatusItem()
        setupSignalHandling()

        // First probe: if no master is listening, start our own.
        refresh {
            if !self.serverUp && self.masterProc == nil {
                self.startMaster()
            }
        }

        timer = Timer.scheduledTimer(withTimeInterval: 4.0, repeats: true) { [weak self] _ in
            self?.refresh()
        }
    }

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        stopMasterSync()
        return .terminateNow
    }

    func applicationWillTerminate(_ notification: Notification) {
        try? logFileHandle?.close()
    }

    // MARK: setup

    func setupStatusItem() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        if let button = statusItem.button {
            button.image = Self.makeStatusIcon()
            button.imagePosition = .imageOnly
            button.toolTip = "cshare"
            button.appearsDisabled = true
        }
        let menu = NSMenu()
        menu.autoenablesItems = false
        menu.delegate = self
        statusItem.menu = menu
        rebuildMenu()
    }

    func setupSignalHandling() {
        signal(SIGTERM, SIG_IGN)
        signal(SIGINT, SIG_IGN)
        for sig in [SIGTERM, SIGINT] {
            let source = DispatchSource.makeSignalSource(signal: sig, queue: .main)
            source.setEventHandler { NSApp.terminate(nil) }
            source.resume()
            signalSources.append(source)
        }
    }

    var signalSources: [DispatchSourceSignal] = []

    // MARK: networking

    func refresh(completion: (() -> Void)? = nil) {
        if refreshing { completion?(); return }
        refreshing = true
        let cfg = URLSessionConfiguration.ephemeral
        cfg.timeoutIntervalForRequest = 2.0
        cfg.timeoutIntervalForResource = 2.5
        let session = URLSession(configuration: cfg)

        guard let healthURL = URL(string: "http://127.0.0.1:\(masterPort)/api/health") else {
            refreshing = false; completion?(); return
        }
        session.dataTask(with: healthURL) { [weak self] data, resp, err in
            guard let self = self else { return }
            let ok = err == nil && (resp as? HTTPURLResponse)?.statusCode == 200
            if !ok {
                session.invalidateAndCancel()
                DispatchQueue.main.async {
                    self.serverUp = false
                    self.state = nil
                    self.finishRefresh()
                    completion?()
                }
                return
            }
            guard let stateURL = URL(string: "http://127.0.0.1:\(self.masterPort)/api/state") else {
                session.invalidateAndCancel()
                DispatchQueue.main.async { self.serverUp = true; self.state = nil; self.finishRefresh(); completion?() }
                return
            }
            let req = URLRequest(url: stateURL)
            session.dataTask(with: req) { data2, resp2, err2 in
                session.invalidateAndCancel()
                var parsed: StateResponse?
                if err2 == nil, let d = data2, (resp2 as? HTTPURLResponse)?.statusCode == 200 {
                    do {
                        parsed = try JSONDecoder().decode(StateResponse.self, from: d)
                    } catch {
                        NSLog("cshare topbar: state decode failed: %@", String(describing: error))
                    }
                }
                DispatchQueue.main.async {
                    self.serverUp = true
                    self.state = parsed
                    self.finishRefresh()
                    completion?()
                }
            }.resume()
        }.resume()
    }

    func finishRefresh() {
        refreshing = false
        updateStatusButton()
        if isMenuOpen {
            rebuildMenu()
        }
    }

    var roleText: String? {
        guard let c = state?.cluster, !c.role.isEmpty else { return nil }
        switch c.role {
        case "leader":
            return "本机 leader · 统一调度（对端 \(c.peers) 个）"
        case "follower":
            return "follower → " + (c.leader_name?.isEmpty == false ? c.leader_name! : (c.leader_url ?? "leader"))
        default:
            return "正在选举 leader…"
        }
    }

    func updateStatusButton() {
        guard let button = statusItem?.button else { return }
        button.appearsDisabled = !(serverUp || masterProc != nil)
        if let st = state {
            var tip = "cshare \(st.version) · master 运行中"
            if let role = roleText { tip += "\n" + role }
            tip += "\n在线节点 \(st.stats.online_nodes)/\(st.stats.nodes) · 运行 \(st.stats.running) · 排队 \(st.stats.pending)"
            if let ip = lanIP { tip += "\nhttp://\(ip):\(masterPort)" }
            button.toolTip = tip
            let busy = st.stats.running + st.stats.pending
            button.title = busy > 0 ? " \(busy)" : ""
            button.imagePosition = busy > 0 ? .imageLeading : .imageOnly
        } else if serverUp {
            button.toolTip = "cshare · master 运行中（无法读取状态）"
            button.title = ""
            button.imagePosition = .imageOnly
        } else if masterProc != nil {
            button.toolTip = "cshare · master 启动中…"
            button.title = ""
            button.imagePosition = .imageOnly
        } else {
            button.toolTip = "cshare · master 未运行"
            button.title = ""
            button.imagePosition = .imageOnly
        }
    }

    // MARK: master process control

    func startMaster() {
        guard masterProc == nil else { return }
        guard let res = Bundle.main.resourceURL else { return }
        let bin = res.appendingPathComponent("cshare")
        guard FileManager.default.isExecutableFile(atPath: bin.path) else {
            NSLog("cshare binary not found at %@", bin.path)
            return
        }
        let p = Process()
        p.executableURL = bin
        p.arguments = ["master", "--name", Self.friendlyNodeName()]
        if logFileHandle == nil {
            FileManager.default.createFile(atPath: logPath.path, contents: nil)
            logFileHandle = try? FileHandle(forWritingTo: logPath)
            _ = try? logFileHandle?.seekToEnd()
        }
        if let fh = logFileHandle {
            p.standardOutput = fh
            p.standardError = fh
        } else {
            p.standardOutput = FileHandle.nullDevice
            p.standardError = FileHandle.nullDevice
        }
        p.standardInput = FileHandle.nullDevice
        p.terminationHandler = { [weak self] proc in
            DispatchQueue.main.async {
                guard let self = self else { return }
                if self.masterProc === proc {
                    self.masterProc = nil
                    self.serverUp = false
                    self.state = nil
                    self.updateStatusButton()
                    self.refresh()
                }
            }
        }
        do {
            try p.run()
            masterProc = p
            updateStatusButton()
            if isMenuOpen { rebuildMenu() }
            // give the HTTP server a brief moment, then probe state
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.4) { [weak self] in
                self?.refresh()
            }
        } catch {
            NSLog("failed to start cshare master: %@", String(describing: error))
        }
    }

    func stopMaster() {
        guard let p = masterProc, p.isRunning else { return }
        p.terminate()
    }

    func stopMasterSync() {
        guard let p = masterProc, p.isRunning else { return }
        p.terminate()
        var waited = 0
        while p.isRunning && waited < 20 {
            usleep(50_000)
            waited += 1
        }
        if p.isRunning {
            kill(p.processIdentifier, SIGKILL)
        }
        masterProc = nil
    }

    // MARK: menu

    func menuWillOpen(_ menu: NSMenu) {
        isMenuOpen = true
        refresh()
        rebuildMenu()
    }

    func menuDidClose(_ menu: NSMenu) {
        isMenuOpen = false
    }

    @discardableResult
    func addItem(_ menu: NSMenu, _ title: String, symbol: String? = nil,
                 action: Selector? = nil, key: String = "", enabled: Bool = true,
                 modifiers: NSEvent.ModifierFlags = [.command]) -> NSMenuItem {
        let it = NSMenuItem(title: title, action: action, keyEquivalent: key)
        it.target = action == nil ? nil : self
        it.isEnabled = enabled
        if !key.isEmpty {
            it.keyEquivalentModifierMask = modifiers
        }
        if let sym = symbol, let img = NSImage(systemSymbolName: sym, accessibilityDescription: nil) {
            img.isTemplate = true
            it.image = img
        }
        menu.addItem(it)
        return it
    }

    func rebuildMenu() {
        guard let menu = statusItem?.menu else { return }
        menu.removeAllItems()

        // --- status header ---
        if let st = state {
            let running = serverUp
            let title = running ? "cshare master 运行中 · v\(st.version)" : "cshare master 启动中…"
            addItem(menu, title, symbol: running ? "play.circle.fill" : "ellipsis.circle", enabled: false)
            if let role = roleText {
                addItem(menu, role, symbol: state?.cluster?.role == "leader" ? "crown" : "arrow.triangle.branch", enabled: false)
            }
            let s = st.stats
            addItem(menu, "在线节点 \(s.online_nodes)/\(s.nodes) · 运行 \(s.running) · 排队 \(s.pending) · 完成 \(s.done)",
                    symbol: "chart.bar", enabled: false)
        } else if serverUp {
            addItem(menu, "cshare master 运行中（外部进程）", symbol: "play.circle.fill", enabled: false)
            addItem(menu, "无法读取状态", symbol: "exclamationmark.triangle", enabled: false)
        } else if masterProc != nil {
            addItem(menu, "cshare master 启动中…", symbol: "ellipsis.circle", enabled: false)
        } else {
            addItem(menu, "cshare master 未运行", symbol: "stop.circle", enabled: false)
        }
        menu.addItem(.separator())

        // --- dashboard ---
        addItem(menu, "打开控制台", symbol: "globe", action: #selector(openDashboardAction), key: "o", enabled: serverUp)
        addItem(menu, "复制控制台地址", symbol: "link", action: #selector(copyURL), enabled: serverUp)
        menu.addItem(.separator())

        // --- nodes submenu ---
        let nodes = state?.nodes ?? []
        let nodesItem = NSMenuItem(title: "节点（\(nodes.count)）", action: nil, keyEquivalent: "")
        if let img = NSImage(systemSymbolName: "desktopcomputer", accessibilityDescription: nil) {
            img.isTemplate = true
            nodesItem.image = img
        }
        let nodesMenu = NSMenu()
        nodesMenu.autoenablesItems = false
        if nodes.isEmpty {
            let empty = NSMenuItem(title: "暂无节点", action: nil, keyEquivalent: "")
            empty.isEnabled = false
            nodesMenu.addItem(empty)
        } else {
            let nowMS = state?.now ?? Int64(Date().timeIntervalSince1970 * 1000)
            for n in nodes.sorted(by: { $0.name < $1.name }) {
                let online = nowMS - n.last_seen < 15_000
                let memPct = n.mem_total > 0 ? Int(Double(n.mem_used) / Double(n.mem_total) * 100.0) : 0
                let title = "\(online ? "●" : "○") \(n.name)  \(n.cores)核/\(n.slots)槽  运行 \(n.running)  CPU \(Int(n.cpu_usage))%  内存 \(memPct)%"
                let it = NSMenuItem(title: title, action: nil, keyEquivalent: "")
                it.isEnabled = false
                it.toolTip = "pool: \(n.pool)"
                nodesMenu.addItem(it)
            }
        }
        nodesItem.submenu = nodesMenu
        nodesItem.isEnabled = true
        menu.addItem(nodesItem)

        // --- tasks submenu ---
        let tasks = (state?.tasks ?? []).sorted { $0.created_at > $1.created_at }
        let tasksItem = NSMenuItem(title: "最近任务（\(tasks.count)）", action: nil, keyEquivalent: "")
        if let img = NSImage(systemSymbolName: "list.bullet.rectangle", accessibilityDescription: nil) {
            img.isTemplate = true
            tasksItem.image = img
        }
        let tasksMenu = NSMenu()
        tasksMenu.autoenablesItems = false
        if tasks.isEmpty {
            let empty = NSMenuItem(title: "暂无任务", action: nil, keyEquivalent: "")
            empty.isEnabled = false
            tasksMenu.addItem(empty)
        } else {
            for t in tasks.prefix(15) {
                let it = NSMenuItem(title: Self.taskTitle(t, nowMS: state?.now ?? 0), action: nil, keyEquivalent: "")
                it.isEnabled = false
                it.toolTip = t.cmd
                tasksMenu.addItem(it)
            }
        }
        tasksItem.submenu = tasksMenu
        tasksItem.isEnabled = true
        menu.addItem(tasksItem)
        menu.addItem(.separator())

        // --- master control ---
        let canStart = !serverUp && masterProc == nil
        let canStop = masterProc != nil
        addItem(menu, masterProc != nil ? "停止 master" : "启动 master",
                symbol: masterProc != nil ? "stop.fill" : "play.fill",
                action: masterProc != nil ? #selector(stopMasterAction) : #selector(startMasterAction),
                enabled: masterProc != nil || canStart)
        addItem(menu, "重启 master", symbol: "arrow.clockwise", action: #selector(restartMasterAction), enabled: canStop)
        addItem(menu, "打开日志", symbol: "doc.text", action: #selector(openLogAction),
                enabled: FileManager.default.fileExists(atPath: logPath.path))
        menu.addItem(.separator())

        addItem(menu, "刷新", symbol: "arrow.triangle.2.circlepath", action: #selector(refreshAction), key: "r")
        menu.addItem(.separator())
        addItem(menu, "退出程序", symbol: "power", action: #selector(quitAction), key: "q")
    }

    static func taskTitle(_ t: TaskInfo, nowMS: Int64) -> String {
        let icon: String
        let statusZh: String
        switch t.status {
        case "running":
            icon = "▶"; statusZh = "运行中"
        case "pending":
            icon = "○"; statusZh = "排队中"
        case "done":
            icon = "✓"; statusZh = "完成"
        case "failed":
            icon = "✗"; statusZh = "失败"
        case "timeout":
            icon = "⏱"; statusZh = "超时"
        case "canceled":
            icon = "⊘"; statusZh = "已取消"
        case "lost":
            icon = "⚠"; statusZh = "节点失联"
        default:
            icon = "·"; statusZh = t.status
        }
        var name = (t.label?.isEmpty == false ? t.label! : (t.job_name?.isEmpty == false ? t.job_name! : t.cmd))
        if name.count > 28 {
            name = String(name.prefix(27)) + "…"
        }
        var ms: Int64 = t.duration_ms ?? 0
        if t.status == "running", let started = t.started_at, started > 0, nowMS > 0 {
            ms = nowMS - started
        }
        let dur = ms > 0 ? " · \(Self.formatDuration(ms))" : ""
        let showNode = t.status == "running" || t.status == "done" || t.status == "failed" || t.status == "timeout"
        let nn = t.node_name ?? ""
        let nodePart = (showNode && !nn.isEmpty) ? " · \(nn)" : ""
        return "\(icon) \(name) · \(statusZh)\(nodePart)\(dur)"
    }

    static func formatDuration(_ ms: Int64) -> String {
        let s = Double(ms) / 1000.0
        if s < 60 { return String(format: "%.1fs", s) }
        if s < 3600 { return String(format: "%dm%02ds", Int(s) / 60, Int(s) % 60) }
        return String(format: "%dh%02dm", Int(s) / 3600, (Int(s) % 3600) / 60)
    }

    // MARK: actions

    var dashboardURL: URL? {
        URL(string: "http://127.0.0.1:\(masterPort)/")
    }

    var lanDashboardURL: URL? {
        guard let ip = lanIP, !ip.isEmpty else { return dashboardURL }
        return URL(string: "http://\(ip):\(masterPort)/")
    }

    @objc func openDashboardAction() {
        guard serverUp, let u = dashboardURL else { return }
        NSWorkspace.shared.open(u)
    }

    @objc func copyURL() {
        guard serverUp, let u = lanDashboardURL ?? dashboardURL else { return }
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(u.absoluteString, forType: .string)
    }

    @objc func startMasterAction() {
        startMaster()
    }

    @objc func stopMasterAction() {
        stopMaster()
    }

    @objc func restartMasterAction() {
        guard masterProc != nil else { return }
        stopMaster()
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.8) { [weak self] in
            self?.startMaster()
        }
    }

    @objc func refreshAction() {
        refresh()
    }

    @objc func openLogAction() {
        if FileManager.default.fileExists(atPath: logPath.path) {
            NSWorkspace.shared.open(logPath)
        }
    }

    @objc func quitAction() {
        NSApp.terminate(nil)
    }

    // MARK: drawing helpers

    static func makeStatusIcon() -> NSImage {
        let img = NSImage(size: NSSize(width: 18, height: 18), flipped: false) { _ in
            NSColor.black.setStroke()
            let center = NSPoint(x: 9, y: 9)
            let outers = [NSPoint(x: 4.2, y: 13.6), NSPoint(x: 13.8, y: 13.6), NSPoint(x: 9, y: 4.0)]
            for p in outers {
                let line = NSBezierPath()
                line.move(to: center)
                line.line(to: p)
                line.lineWidth = 1.5
                line.stroke()
            }
            let hub = NSBezierPath(ovalIn: NSRect(x: center.x - 4.2, y: center.y - 4.2, width: 8.4, height: 8.4))
            hub.lineWidth = 1.7
            hub.stroke()
            for p in outers {
                let ring = NSBezierPath(ovalIn: NSRect(x: p.x - 2.1, y: p.y - 2.1, width: 4.2, height: 4.2))
                ring.lineWidth = 1.5
                ring.stroke()
            }
            return true
        }
        img.isTemplate = true
        return img
    }

    // MARK: utils

    /// Human-readable node name. macOS can report a generated hex string as the
    /// kernel hostname (e.g. "087190f67d18"); prefer LocalHostName /
    /// ComputerName from scutil in that case.
    static func friendlyNodeName() -> String {
        var candidates: [String] = []
        for key in ["LocalHostName", "ComputerName"] {
            if let v = scutilValue(key), !v.isEmpty { candidates.append(v) }
        }
        candidates.append(ProcessInfo.processInfo.hostName)
        for raw in candidates {
            var s = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            if s.lowercased().hasSuffix(".local") { s = String(s.dropLast(6)) }
            if !s.isEmpty && !looksRandomHostname(s) { return s }
        }
        return "mac"
    }

    static func looksRandomHostname(_ h: String) -> Bool {
        var s = h.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        if s.hasSuffix(".local") { s = String(s.dropLast(6)) }
        guard s.count >= 8 else { return false }
        let hex = Set("0123456789abcdef")
        return s.allSatisfy { hex.contains($0) }
    }

    static func scutilValue(_ key: String) -> String? {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/usr/sbin/scutil")
        p.arguments = ["--get", key]
        let pipe = Pipe()
        p.standardOutput = pipe
        p.standardError = FileHandle.nullDevice
        do { try p.run() } catch { return nil }
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        guard p.terminationStatus == 0 else { return nil }
        let s = String(data: data, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        if s.isEmpty || s.hasPrefix("not set") { return nil }
        return s
    }

    static func localIPv4(_ iface: String) -> String? {
        var addrList: UnsafeMutablePointer<ifaddrs>?
        guard getifaddrs(&addrList) == 0, let first = addrList else { return nil }
        defer { freeifaddrs(addrList) }
        var result: String?
        var ptr: UnsafeMutablePointer<ifaddrs>? = first
        while let p = ptr {
            let ifa = p.pointee
            if let sa = ifa.ifa_addr, sa.pointee.sa_family == UInt8(AF_INET),
               String(cString: ifa.ifa_name) == iface {
                var host = [CChar](repeating: 0, count: Int(NI_MAXHOST))
                if getnameinfo(sa, socklen_t(sa.pointee.sa_len), &host, socklen_t(host.count), nil, 0, NI_NUMERICHOST) == 0 {
                    let ip = String(cString: host)
                    if !ip.hasPrefix("169.254") {
                        result = ip
                        break
                    }
                }
            }
            ptr = ifa.ifa_next
        }
        return result
    }
}

// MARK: - Entry point

let app = NSApplication.shared
let delegate = AppDelegate()
app.delegate = delegate
app.setActivationPolicy(.accessory)
app.run()
