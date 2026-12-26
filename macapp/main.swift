// cshare 菜单栏应用（macOS）
//
// 常驻菜单栏，把本机作为工作节点接入局域网算力池：
//   - 菜单栏图标显示在线状态，菜单里看槽位/负载
//   - 启动/停止内置的 cshare agent 进程（本 bundle 的 Resources/cshare-cli）
//   - 设置 master 地址、口令、节点名、槽位数（存 ~/.cshare/app.json）
//   - 打开 master 的 Web 看板 / 查看节点日志
//
// 崩溃/退出不会留下孤儿进程：退出时终止 agent。

import AppKit
import Foundation

// MARK: - 配置

struct Config: Codable {
    var master: String = ""
    var token: String = ""
    var name: String = ""
    var slots: Int = 0
}

let cfgDir = (NSHomeDirectory() as NSString).appendingPathComponent(".cshare")
let cfgPath = (cfgDir as NSString).appendingPathComponent("app.json")
let logPath = (NSHomeDirectory() as NSString).appendingPathComponent("Library/Logs/cshare-agent.log")

func loadConfig() -> Config {
    guard let data = try? Data(contentsOf: URL(fileURLWithPath: cfgPath)),
          let c = try? JSONDecoder().decode(Config.self, from: data) else {
        return Config()
    }
    return c
}

func saveConfig(_ c: Config) {
    try? FileManager.default.createDirectory(atPath: cfgDir, withIntermediateDirectories: true)
    let enc = JSONEncoder()
    enc.outputFormatting = [.prettyPrinted, .sortedKeys]
    if let d = try? enc.encode(c) {
        try? d.write(to: URL(fileURLWithPath: cfgPath))
    }
}

private func defaultName() -> String {
    let h = ProcessInfo.processInfo.hostName
    return h.isEmpty ? "my-mac" : h
}

private func trimSlash(_ s: String) -> String {
    var out = s.trimmingCharacters(in: .whitespacesAndNewlines)
    while out.hasSuffix("/") { out.removeLast() }
    return out
}

// MARK: - AppDelegate

final class AppDelegate: NSObject, NSApplicationDelegate {
    var statusItem: NSStatusItem!
    var menu: NSMenu!
    var stateItem: NSMenuItem!
    var detailItem: NSMenuItem!
    var dashboardItem: NSMenuItem!
    var logItem: NSMenuItem!
    var toggleItem: NSMenuItem!
    var settingsItem: NSMenuItem!

    var config = Config()
    var agentProc: Process?
    var pollTimer: Timer?
    var signalSources: [DispatchSourceSignal] = []
    var lastOnline = false
    var lastErr: String?
    var snapshotDetail = ""

    // 被 kill / Ctrl-C 时也优雅退出，避免留下孤儿 agent 进程
    func installSignalHandlers() {
        for sig in [SIGTERM, SIGINT, SIGHUP] {
            signal(sig, SIG_IGN)
            let src = DispatchSource.makeSignalSource(signal: sig, queue: .main)
            src.setEventHandler { [weak self] in
                self?.stopAgent()
                exit(0)
            }
            src.resume()
            signalSources.append(src)
        }
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        // 单实例：再次双击只把已有实例拉到前台
        if let bid = Bundle.main.bundleIdentifier {
            let me = ProcessInfo.processInfo.processIdentifier
            let others = NSRunningApplication.runningApplications(withBundleIdentifier: bid)
                .filter { $0.processIdentifier != me }
            if let other = others.first {
                other.activate(options: [])
                NSApp.terminate(nil)
                return
            }
        }

        installSignalHandlers()

        config = loadConfig()
        if config.name.isEmpty { config.name = defaultName() }

        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        statusItem.button?.image = NSImage(systemSymbolName: "cpu", accessibilityDescription: "cshare")
        statusItem.button?.image?.isTemplate = true
        statusItem.button?.toolTip = "cshare 算力共享"

        buildMenu()
        refreshUI()

        pollTimer = Timer.scheduledTimer(withTimeInterval: 3.0, repeats: true) { [weak self] _ in
            self?.fetchState()
        }
        if let t = pollTimer {
            RunLoop.main.add(t, forMode: .common)
        }

        if config.master.isEmpty {
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.6) { [weak self] in
                self?.showSettings(firstRun: true)
            }
        } else {
            startAgent()
        }
    }

    func applicationWillTerminate(_ notification: Notification) {
        stopAgent()
    }

    // MARK: 菜单

    func buildMenu() {
        menu = NSMenu()
        stateItem = NSMenuItem(title: "状态", action: nil, keyEquivalent: "")
        stateItem.isEnabled = false
        menu.addItem(stateItem)

        detailItem = NSMenuItem(title: "", action: nil, keyEquivalent: "")
        detailItem.isEnabled = false
        menu.addItem(detailItem)
        menu.addItem(.separator())

        dashboardItem = NSMenuItem(title: "打开看板", action: #selector(openDashboard), keyEquivalent: "d")
        dashboardItem.target = self
        menu.addItem(dashboardItem)

        logItem = NSMenuItem(title: "打开节点日志", action: #selector(openLog), keyEquivalent: "l")
        logItem.target = self
        menu.addItem(logItem)

        toggleItem = NSMenuItem(title: "启动节点", action: #selector(toggleAgent), keyEquivalent: "t")
        toggleItem.target = self
        menu.addItem(toggleItem)

        settingsItem = NSMenuItem(title: "设置…", action: #selector(showSettingsAction), keyEquivalent: ",")
        settingsItem.target = self
        menu.addItem(settingsItem)
        menu.addItem(.separator())

        let quitItem = NSMenuItem(title: "退出 cshare", action: #selector(quitApp), keyEquivalent: "q")
        quitItem.target = self
        menu.addItem(quitItem)

        statusItem.menu = menu
    }

    private func attr(_ s: String, bold: Bool) -> NSAttributedString {
        NSAttributedString(string: s, attributes: [
            .font: NSFont.systemFont(ofSize: 13, weight: bold ? .semibold : .regular),
            .foregroundColor: NSColor.labelColor,
        ])
    }

    func refreshUI() {
        let hasMaster = !config.master.isEmpty
        let running = agentProc != nil

        if !hasMaster {
            stateItem.attributedTitle = attr("● 未配置", bold: true)
            detailItem.attributedTitle = attr("点「设置…」填 master 地址（例 http://192.168.1.20:7979）", bold: false)
        } else if !running {
            stateItem.attributedTitle = attr("● 本机节点未启动", bold: true)
            detailItem.attributedTitle = attr("master: \(config.master)", bold: false)
        } else if let err = lastErr {
            stateItem.attributedTitle = attr("● 连不上 master，重试中…", bold: true)
            snapshotDetail = "\(err)"
            detailItem.attributedTitle = attr("master: \(config.master) · \(snapshotDetail)", bold: false)
        } else if lastOnline {
            stateItem.attributedTitle = attr("● 在线 · \(config.name)", bold: true)
            detailItem.attributedTitle = attr(snapshotDetail, bold: false)
        } else {
            stateItem.attributedTitle = attr("● 启动中，等待 master…", bold: true)
            detailItem.attributedTitle = attr("master: \(config.master)", bold: false)
            snapshotDetail = ""
        }

        toggleItem.title = running ? "停止节点" : "启动节点"
        toggleItem.isEnabled = hasMaster
        dashboardItem.isEnabled = hasMaster
        settingsItem.title = hasMaster ? "设置…" : "设置…（尚未配置 master）"

        let iconName = (running && lastOnline) ? "cpu.fill" : "cpu"
        statusItem.button?.image = NSImage(systemSymbolName: iconName, accessibilityDescription: "cshare")
        statusItem.button?.image?.isTemplate = true
    }

    // MARK: agent 进程

    func startAgent() {
        guard !config.master.isEmpty else { return }
        if agentProc != nil { return }
        guard let res = Bundle.main.resourcePath else { return }
        let cli = (res as NSString).appendingPathComponent("cshare-cli")
        guard FileManager.default.isExecutableFile(atPath: cli) else {
            lastErr = "缺少内置 cshare-cli"
            refreshUI()
            return
        }

        let fm = FileManager.default
        try? fm.createDirectory(atPath: (logPath as NSString).deletingLastPathComponent,
                                withIntermediateDirectories: true)
        if !fm.fileExists(atPath: logPath) {
            fm.createFile(atPath: logPath, contents: nil)
        }
        guard let fh = FileHandle(forWritingAtPath: logPath) else {
            lastErr = "无法写日志 \(logPath)"
            refreshUI()
            return
        }
        fh.seekToEndOfFile()
        let stamp = ISO8601DateFormatter().string(from: Date())
        if let banner = "\n===== \(stamp) 启动节点 \(config.name) → \(config.master) =====\n".data(using: .utf8) {
            fh.write(banner)
        }

        var args = ["agent", "--master", config.master, "--name", config.name]
        if !config.token.isEmpty { args += ["--token", config.token] }
        if config.slots > 0 { args += ["--slots", String(config.slots)] }

        let p = Process()
        p.executableURL = URL(fileURLWithPath: cli)
        p.arguments = args
        p.standardOutput = fh
        p.standardError = fh
        p.terminationHandler = { [weak self] proc in
            DispatchQueue.main.async {
                guard let self = self, self.agentProc === proc else { return }
                self.agentProc = nil
                self.lastOnline = false
                self.lastErr = "节点进程已退出（退出码 \(proc.terminationStatus)），详见日志"
                self.refreshUI()
            }
        }

        do {
            try p.run()
        } catch {
            lastErr = "启动节点失败: \(error.localizedDescription)"
            refreshUI()
            return
        }
        agentProc = p
        lastErr = nil
        lastOnline = false
        refreshUI()
        fetchState()
    }

    func stopAgent() {
        guard let p = agentProc else { return }
        agentProc = nil
        p.terminationHandler = nil
        p.terminate()
        lastOnline = false
        lastErr = nil
        snapshotDetail = ""
        refreshUI()
    }

    // MARK: 状态轮询

    func fetchState() {
        guard agentProc != nil, !config.master.isEmpty else { return }
        var comps = URLComponents(string: config.master + "/api/state")
        comps?.queryItems = nil
        guard let url = comps?.url else { return }

        var req = URLRequest(url: url)
        req.timeoutInterval = 2.5
        req.cachePolicy = .reloadIgnoringLocalAndRemoteCacheData
        if !config.token.isEmpty {
            req.setValue(config.token, forHTTPHeaderField: "X-CShare-Token")
        }

        URLSession.shared.dataTask(with: req) { [weak self] data, resp, err in
            guard let self = self else { return }
            var online = false
            var newErr: String? = nil
            var detail = ""

            if let e = err {
                newErr = e.localizedDescription
            } else if let http = resp as? HTTPURLResponse, http.statusCode == 401 {
                newErr = "口令错误（401）"
            } else if let http = resp as? HTTPURLResponse, http.statusCode >= 400 {
                newErr = "HTTP \(http.statusCode)"
            } else if let d = data,
                      let obj = try? JSONSerialization.jsonObject(with: d) as? [String: Any],
                      let nodes = obj["nodes"] as? [[String: Any]] {
                let now = (obj["now"] as? NSNumber)?.doubleValue ?? 0
                for n in nodes {
                    let nm = n["name"] as? String ?? ""
                    if nm != self.config.name { continue }
                    let lastSeen = (n["last_seen"] as? NSNumber)?.doubleValue ?? 0
                    if now - lastSeen <= 30_000 { online = true }
                    let running = n["running"] as? Int ?? 0
                    let slots = n["slots"] as? Int ?? 0
                    let pool = n["pool"] as? String ?? ""
                    let cpu = (n["cpu_usage"] as? NSNumber)?.doubleValue ?? 0
                    detail = "\(pool) · 槽位 \(running)/\(slots) · CPU \(Int(cpu))%"
                    break
                }
            } else {
                newErr = "响应格式不对"
            }

            DispatchQueue.main.async {
                self.lastErr = newErr
                self.lastOnline = online
                if !detail.isEmpty { self.snapshotDetail = detail }
                self.refreshUI()
            }
        }.resume()
    }

    // MARK: 动作

    @objc func toggleAgent() {
        if agentProc == nil {
            if config.master.isEmpty {
                showSettings(firstRun: true)
                return
            }
            startAgent()
        } else {
            stopAgent()
        }
    }

    @objc func openDashboard() {
        guard !config.master.isEmpty else { return }
        var s = config.master + "/"
        if !config.token.isEmpty {
            let enc = config.token.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed) ?? config.token
            s += "?token=" + enc
        }
        if let u = URL(string: s) {
            NSWorkspace.shared.open(u)
        }
    }

    @objc func openLog() {
        let fm = FileManager.default
        if !fm.fileExists(atPath: logPath) {
            try? fm.createDirectory(atPath: (logPath as NSString).deletingLastPathComponent,
                                    withIntermediateDirectories: true)
            fm.createFile(atPath: logPath, contents: nil)
        }
        NSWorkspace.shared.open(URL(fileURLWithPath: logPath))
    }

    @objc func showSettingsAction() {
        showSettings(firstRun: false)
    }

    @objc func quitApp() {
        stopAgent()
        NSApp.terminate(nil)
    }

    // MARK: 设置弹窗

    func showSettings(firstRun: Bool) {
        let alert = NSAlert()
        alert.messageText = "cshare 节点设置"
        alert.informativeText = "把本机作为工作节点接入局域网算力池（master 所在机器通常是常开的 Mac mini）。\n填好保存即自动启动节点；master 留空则只保存不启动。"
        alert.addButton(withTitle: "保存并应用")
        alert.addButton(withTitle: "取消")

        let w: CGFloat = 430
        let h: CGFloat = 152
        let view = NSView(frame: NSRect(x: 0, y: 0, width: w, height: h))

        func row(_ label: String, _ field: NSTextField, _ y: CGFloat) {
            let l = NSTextField(labelWithString: label)
            l.font = NSFont.systemFont(ofSize: 13)
            l.alignment = .right
            l.frame = NSRect(x: 0, y: y + 2, width: 96, height: 18)
            field.frame = NSRect(x: 104, y: y, width: w - 104, height: 24)
            view.addSubview(l)
            view.addSubview(field)
        }

        let masterField = NSTextField(string: config.master)
        masterField.placeholderString = "http://192.168.1.20:7979"
        let tokenField = NSTextField(string: config.token)
        tokenField.placeholderString = "集群口令（master 启动时的 --token）"
        let nameField = NSTextField(string: config.name)
        nameField.placeholderString = "节点名，如 my-mac"
        let slotsField = NSTextField(string: config.slots > 0 ? String(config.slots) : "")
        slotsField.placeholderString = "0 或留空 = 自动（核数-1）；填 4 = 全核"

        row("Master 地址", masterField, 118)
        row("口令 Token", tokenField, 85)
        row("节点名称", nameField, 52)
        row("并发槽位", slotsField, 19)
        alert.accessoryView = view

        NSApp.activate(ignoringOtherApps: true)
        let resp = alert.runModal()
        guard resp == .alertFirstButtonReturn else { return }

        var c = config
        c.master = trimSlash(masterField.stringValue)
        c.token = tokenField.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
        let nm = nameField.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
        c.name = nm.isEmpty ? defaultName() : nm
        c.slots = Int(slotsField.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)) ?? 0
        if c.slots < 0 { c.slots = 0 }
        config = c
        saveConfig(c)
        stopAgent()
        if !config.master.isEmpty { startAgent() }
        refreshUI()
    }
}

// MARK: - 启动

let app = NSApplication.shared
app.setActivationPolicy(.accessory)
let delegate = AppDelegate()
app.delegate = delegate
app.run()
