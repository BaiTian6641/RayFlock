// SPDX-License-Identifier: Apache-2.0
import Cocoa
import WebKit

/// Native macOS pairing window with Bonjour (_rayflock._tcp.) LAN controller discovery.
final class PairingWindowController: NSWindowController, NetServiceBrowserDelegate, NetServiceDelegate {
    private let managerField = NSTextField(string: "https://192.168.8.240:8443")
    private let pinField = NSTextField(string: "")
    private let fpField = NSTextField(string: "")
    private let workerIDField = NSTextField(string: "")
    private let discoveredPopup = NSPopUpButton(frame: .zero, pullsDown: false)
    private let statusLabel = NSTextField(labelWithString: "Searching LAN for RayFlock Controllers...")
    private let pairButton = NSButton(title: "Pair & Start Worker", target: nil, action: nil)

    private let browser = NetServiceBrowser()
    private var resolvingServices: [NetService] = []
    private var discoveredEndpoints: [(label: String, url: String, fp: String)] = []
    private let onPaired: (String, String) -> Void

    init(onPaired: @escaping (String, String) -> Void) {
        self.onPaired = onPaired
        let win = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 520, height: 340),
            styleMask: [.titled, .closable],
            backing: .buffered,
            defer: false
        )
        win.title = "Pair RayFlock Worker"
        win.center()
        win.isReleasedWhenClosed = false
        super.init(window: win)
        buildUI()
        startDiscovery()
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) not supported") }

    private func buildUI() {
        guard let content = window?.contentView else { return }
        let hostSlug = (Host.current().localizedName ?? "mac-worker")
            .lowercased()
            .replacingOccurrences(of: " ", with: "-")
        workerIDField.stringValue = "wrk-\(hostSlug)"
        pinField.placeholderString = "6-digit PIN from RayFlock Controller"
        fpField.placeholderString = "Optional SHA-256 TLS TOFU Fingerprint"

        discoveredPopup.addItem(withTitle: "LAN Controllers (mDNS)...")
        discoveredPopup.target = self
        discoveredPopup.action = #selector(selectDiscovered)

        pairButton.bezelStyle = .rounded
        pairButton.keyEquivalent = "\r"
        pairButton.target = self
        pairButton.action = #selector(submitPair)

        let grid = NSGridView(views: [
            [NSTextField(labelWithString: "Discovered:"), discoveredPopup],
            [NSTextField(labelWithString: "Manager URL:"), managerField],
            [NSTextField(labelWithString: "6-Digit PIN:"), pinField],
            [NSTextField(labelWithString: "TLS TOFU FP:"), fpField],
            [NSTextField(labelWithString: "Worker ID:"), workerIDField],
        ])
        grid.rowSpacing = 12
        grid.columnSpacing = 12
        grid.column(at: 0).xPlacement = .trailing
        grid.translatesAutoresizingMaskIntoConstraints = false

        statusLabel.textColor = .secondaryLabelColor
        statusLabel.lineBreakMode = .byWordWrapping
        statusLabel.translatesAutoresizingMaskIntoConstraints = false
        pairButton.translatesAutoresizingMaskIntoConstraints = false

        content.addSubview(grid)
        content.addSubview(statusLabel)
        content.addSubview(pairButton)

        NSLayoutConstraint.activate([
            grid.topAnchor.constraint(equalTo: content.topAnchor, constant: 24),
            grid.leadingAnchor.constraint(equalTo: content.leadingAnchor, constant: 24),
            grid.trailingAnchor.constraint(equalTo: content.trailingAnchor, constant: -24),
            managerField.widthAnchor.constraint(greaterThanOrEqualToConstant: 330),

            statusLabel.topAnchor.constraint(equalTo: grid.bottomAnchor, constant: 18),
            statusLabel.leadingAnchor.constraint(equalTo: content.leadingAnchor, constant: 24),
            statusLabel.trailingAnchor.constraint(equalTo: content.trailingAnchor, constant: -24),

            pairButton.bottomAnchor.constraint(equalTo: content.bottomAnchor, constant: -20),
            pairButton.trailingAnchor.constraint(equalTo: content.trailingAnchor, constant: -24),
        ])
    }

    private func startDiscovery() {
        browser.delegate = self
        browser.searchForServices(ofType: "_rayflock._tcp.", inDomain: "local.")
    }

    func netServiceBrowser(_ browser: NetServiceBrowser, didFind service: NetService, moreComing: Bool) {
        resolvingServices.append(service)
        service.delegate = self
        service.resolve(withTimeout: 5.0)
    }

    func netServiceDidResolveAddress(_ sender: NetService) {
        let host = (sender.hostName ?? "").trimmingCharacters(in: CharacterSet(charactersIn: "."))
        let port = sender.port > 0 ? sender.port : 8443
        guard !host.isEmpty else { return }
        var fp = ""
        if let txtData = sender.txtRecordData() {
            let dict = NetService.dictionary(fromTXTRecord: txtData)
            if let fpData = dict["tls_fp"], let fpStr = String(data: fpData, encoding: .utf8) {
                fp = fpStr
            }
        }
        let url = "https://\(host):\(port)"
        let label = "\(sender.name) (\(url))"
        if !discoveredEndpoints.contains(where: { $0.url == url }) {
            discoveredEndpoints.append((label: label, url: url, fp: fp))
            discoveredPopup.addItem(withTitle: label)
            statusLabel.stringValue = "Found \(discoveredEndpoints.count) RayFlock Controller(s) on LAN."
            if discoveredEndpoints.count == 1 {
                managerField.stringValue = url
                if !fp.isEmpty { fpField.stringValue = fp }
            }
        }
    }

    @objc private func selectDiscovered() {
        let idx = discoveredPopup.indexOfSelectedItem - 1
        guard idx >= 0 && idx < discoveredEndpoints.count else { return }
        let entry = discoveredEndpoints[idx]
        managerField.stringValue = entry.url
        if !entry.fp.isEmpty { fpField.stringValue = entry.fp }
    }

    @objc private func submitPair() {
        let manager = managerField.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
        let pin = pinField.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
        let fp = fpField.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
        let workerID = workerIDField.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)

        guard !manager.isEmpty, !pin.isEmpty else {
            statusLabel.stringValue = "Enter both Manager URL and 6-digit PIN."
            return
        }
        pairButton.isEnabled = false
        statusLabel.stringValue = "Pairing with \(manager)..."

        DispatchQueue.global(qos: .userInitiated).async {
            try? FileManager.default.createDirectory(at: RayFlockPaths.workerDir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            var args = [
                "worker", "join",
                "--manager", manager,
                "--pin", pin,
                "--data-dir", RayFlockPaths.workerDir.path,
                "--token-file", RayFlockPaths.workerTokenFile.path,
            ]
            if !workerID.isEmpty { args += ["--worker-id", workerID] }
            if !fp.isEmpty { args += ["--tls-fp", fp] }

            let res = ShellRunner.run(RayFlockPaths.bundledRayFlockBinary(), args: args)
            DispatchQueue.main.async {
                self.pairButton.isEnabled = true
                if res.exitCode == 0 {
                    self.statusLabel.stringValue = "Paired! Starting worker..."
                    self.window?.close()
                    self.onPaired(manager, workerID)
                } else {
                    self.statusLabel.stringValue = (res.stderr + " " + res.stdout).trimmingCharacters(in: .whitespacesAndNewlines)
                }
            }
        }
    }
}

final class WorkerAppDelegate: NSObject, NSApplicationDelegate {
    private var statusItem: NSStatusItem!
    private var statusHeaderItem: NSMenuItem!
    private var loginToggleItem: NSMenuItem!
    private var trayWindow: PinnedWebWindowController?
    private var pairingWindow: PairingWindowController?
    private var pollTimer: Timer?

    func applicationDidFinishLaunching(_ notification: Notification) {
        installStandardEditMenu(appName: "RayFlock Worker")
        setupMenuBar()

        if isEnrolled() {
            ensureWorkerStarted()
            refreshWorkerState()
        } else {
            openPairingDialog()
        }

        pollTimer = Timer.scheduledTimer(withTimeInterval: 4.0, repeats: true) { [weak self] _ in
            self?.refreshWorkerState()
        }
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        if !flag {
            if isEnrolled() { openTrayWindow() } else { openPairingDialog() }
        }
        return true
    }

    private func setupMenuBar() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        if let btn = statusItem.button {
            btn.image = makeMenuBarIcon()
            btn.imagePosition = .imageLeading
            btn.title = " Worker"
        }

        let menu = NSMenu()
        statusHeaderItem = NSMenuItem(title: "RayFlock Worker · Checking...", action: nil, keyEquivalent: "")
        statusHeaderItem.isEnabled = false
        menu.addItem(statusHeaderItem)
        menu.addItem(NSMenuItem.separator())

        menu.addItem(withTitle: "Open Worker Control Panel...", action: #selector(openTrayWindow), keyEquivalent: "w")

        let modeItem = NSMenuItem(title: "Worker Mode", action: nil, keyEquivalent: "")
        let modeMenu = NSMenu()
        for (title, mode) in [
            ("Active (Always Ready)", "active"),
            ("Idle-Only (Owner-First)", "idle_only"),
            ("Drain (Finish Active Slice)", "drain"),
            ("Pause", "paused"),
        ] {
            let item = NSMenuItem(title: title, action: #selector(setWorkerMode(_:)), keyEquivalent: "")
            item.representedObject = mode
            item.target = self
            modeMenu.addItem(item)
        }
        modeItem.submenu = modeMenu
        menu.addItem(modeItem)
        menu.addItem(NSMenuItem.separator())

        menu.addItem(withTitle: "Pair with Controller...", action: #selector(openPairingDialog), keyEquivalent: "p")
        menu.addItem(withTitle: "Install / Update Blender Extension...", action: #selector(installBlenderExtension), keyEquivalent: "b")
        menu.addItem(NSMenuItem.separator())

        loginToggleItem = NSMenuItem(title: "Start at Login (Aqua LaunchAgent)", action: #selector(toggleLaunchAtLogin), keyEquivalent: "")
        loginToggleItem.state = isLaunchAgentInstalled() ? .on : .off
        menu.addItem(loginToggleItem)

        menu.addItem(withTitle: "Restart Worker Service", action: #selector(restartWorker), keyEquivalent: "r")
        menu.addItem(withTitle: "Open Logs Folder", action: #selector(openLogs), keyEquivalent: "")
        menu.addItem(NSMenuItem.separator())

        menu.addItem(withTitle: "Quit Worker UI (Keep Worker Running)", action: #selector(quitUIOnly), keyEquivalent: "q")
        menu.addItem(withTitle: "Stop Worker & Quit", action: #selector(stopWorkerAndQuit), keyEquivalent: "")

        for item in menu.items where item.action != nil {
            item.target = self
        }
        statusItem.menu = menu
    }

    private func isEnrolled() -> Bool {
        guard let attrs = try? FileManager.default.attributesOfItem(atPath: RayFlockPaths.workerTokenFile.path),
              let size = attrs[.size] as? Int else { return false }
        return size > 0
    }

    private func isLaunchAgentInstalled() -> Bool {
        FileManager.default.fileExists(atPath: RayFlockPaths.workerPlist.path)
    }

    private func enrolledManagerAndID() -> (String, String) {
        guard let data = try? Data(contentsOf: RayFlockPaths.workerTokenFile),
              let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else {
            return ("", "")
        }
        return (json["manager_url"] as? String ?? "", json["worker_id"] as? String ?? "")
    }

    private func writeWorkerLaunchAgentPlist(managerURL: String, workerID: String) {
        let fm = FileManager.default
        try? fm.createDirectory(at: RayFlockPaths.logsDir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        try? fm.createDirectory(at: RayFlockPaths.launchAgentsDir, withIntermediateDirectories: true)
        try? fm.createDirectory(at: RayFlockPaths.workerDir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])

        let binary = RayFlockPaths.bundledRayFlockBinary()
        let scripts = RayFlockPaths.ensureRuntimeInstalled()
        let blender = RayFlockPaths.detectBlenderBinary()

        var args = [
            binary, "worker",
            "--data-dir", RayFlockPaths.workerDir.path,
            "--token-file", RayFlockPaths.workerTokenFile.path,
            "--blender-scripts-dir", scripts,
            "--blender", blender,
            "--tray-listen", "127.0.0.1:8445",
        ]
        if !managerURL.isEmpty { args += ["--manager", managerURL] }
        if !workerID.isEmpty { args += ["--worker-id", workerID] }

        let plist: [String: Any] = [
            "Label": "com.rayflock.worker",
            "ProgramArguments": args,
            "LimitLoadToSessionType": "Aqua",
            "ProcessType": "Interactive",
            "RunAtLoad": true,
            "KeepAlive": true,
            "ThrottleInterval": 5,
            "EnvironmentVariables": [
                "PATH": "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
                "HOME": RayFlockPaths.home.path,
            ],
            "StandardOutPath": RayFlockPaths.logsDir.appendingPathComponent("worker.out.log").path,
            "StandardErrorPath": RayFlockPaths.logsDir.appendingPathComponent("worker.err.log").path,
        ]
        if let data = try? PropertyListSerialization.data(fromPropertyList: plist, format: .xml, options: 0) {
            try? data.write(to: RayFlockPaths.workerPlist, options: .atomic)
        }
    }

    private func bootstrapWorkerService(managerURL: String = "", workerID: String = "") {
        let (enrolledMgr, enrolledID) = enrolledManagerAndID()
        let mgr = managerURL.isEmpty ? enrolledMgr : managerURL
        let wid = workerID.isEmpty ? enrolledID : workerID
        if !isLaunchAgentInstalled() || !managerURL.isEmpty {
            writeWorkerLaunchAgentPlist(managerURL: mgr, workerID: wid)
        }
        let domain = ShellRunner.guiDomain()
        _ = ShellRunner.run("/bin/launchctl", args: ["bootout", "\(domain)/com.rayflock.worker"])
        _ = ShellRunner.run("/bin/launchctl", args: ["bootstrap", domain, RayFlockPaths.workerPlist.path])
        _ = ShellRunner.run("/bin/launchctl", args: ["enable", "\(domain)/com.rayflock.worker"])
        _ = ShellRunner.run("/bin/launchctl", args: ["kickstart", "-k", "\(domain)/com.rayflock.worker"])
        DispatchQueue.main.async {
            self.loginToggleItem.state = self.isLaunchAgentInstalled() ? .on : .off
        }
    }

    private func trayRequest(path: String, method: String = "GET") -> URLRequest? {
        guard let url = URL(string: "http://127.0.0.1:8445" + path) else { return nil }
        var req = URLRequest(url: url)
        req.httpMethod = method
        if let tok = RayFlockPaths.readTrayToken(in: RayFlockPaths.workerDir) {
            req.setValue(tok, forHTTPHeaderField: "X-RayFlock-Tray-Token")
        }
        return req
    }

    private func ensureWorkerStarted() {
        guard let req = trayRequest(path: "/tray/api/state") else { return }
        URLSession.shared.dataTask(with: req) { [weak self] _, resp, _ in
            if let http = resp as? HTTPURLResponse, http.statusCode == 200 {
                return
            }
            self?.bootstrapWorkerService()
        }.resume()
    }

    private func refreshWorkerState() {
        if !isEnrolled() {
            DispatchQueue.main.async {
                self.statusItem.button?.title = " Unpaired"
                self.statusHeaderItem.title = "RayFlock Worker · Not Paired"
            }
            return
        }
        guard let req = trayRequest(path: "/tray/api/state") else { return }
        URLSession.shared.dataTask(with: req) { [weak self] data, resp, _ in
            guard let self = self else { return }
            if let http = resp as? HTTPURLResponse, http.statusCode == 200,
               let data = data,
               let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
               let policy = json["policy"] as? [String: Any] {
                let mode = (policy["mode"] as? String ?? "active").uppercased()
                let wid = json["worker_id"] as? String ?? "worker"
                DispatchQueue.main.async {
                    self.statusItem.button?.title = " \(mode == "ACTIVE" ? "Ready" : mode)"
                    self.statusHeaderItem.title = "\(wid) · \(mode)"
                }
            } else {
                DispatchQueue.main.async {
                    self.statusItem.button?.title = " Starting"
                    self.statusHeaderItem.title = "RayFlock Worker · Starting..."
                }
            }
        }.resume()
    }

    private func updateActivationPolicy() {
        let anyVisible = (trayWindow?.window?.isVisible == true) || (pairingWindow?.window?.isVisible == true)
        if !anyVisible {
            NSApp.setActivationPolicy(.accessory)
        }
    }

    @objc func openTrayWindow() {
        if trayWindow == nil {
            trayWindow = PinnedWebWindowController(
                title: "RayFlock Worker Control",
                size: NSSize(width: 980, height: 740),
                pinnedFPProvider: { nil },
                onClose: { [weak self] in self?.updateActivationPolicy() }
            )
            if let url = RayFlockPaths.trayDashboardURL(in: RayFlockPaths.workerDir) {
                trayWindow?.load(url: url)
            }
        }
        trayWindow?.showAndFocus()
    }

    @objc func openPairingDialog() {
        NSApp.setActivationPolicy(.regular)
        pairingWindow = PairingWindowController { [weak self] manager, workerID in
            DispatchQueue.global(qos: .userInitiated).async {
                self?.bootstrapWorkerService(managerURL: manager, workerID: workerID)
                Thread.sleep(forTimeInterval: 1.5)
                DispatchQueue.main.async {
                    self?.refreshWorkerState()
                    self?.openTrayWindow()
                }
            }
        }
        pairingWindow?.showWindow(nil)
        pairingWindow?.window?.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    @objc func setWorkerMode(_ sender: NSMenuItem) {
        guard let mode = sender.representedObject as? String,
              var req = trayRequest(path: "/tray/api/policy", method: "POST") else { return }
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try? JSONSerialization.data(withJSONObject: ["mode": mode])
        URLSession.shared.dataTask(with: req) { [weak self] _, _, _ in
            self?.refreshWorkerState()
            DispatchQueue.main.async { self?.trayWindow?.reload() }
        }.resume()
    }

    @objc func installBlenderExtension() {
        BlenderInstaller.installExtensionInteractively()
    }

    @objc func toggleLaunchAtLogin() {
        let domain = ShellRunner.guiDomain()
        if isLaunchAgentInstalled() {
            _ = ShellRunner.run("/bin/launchctl", args: ["bootout", "\(domain)/com.rayflock.worker"])
            try? FileManager.default.removeItem(at: RayFlockPaths.workerPlist)
            loginToggleItem.state = .off
        } else {
            bootstrapWorkerService()
            loginToggleItem.state = .on
        }
        refreshWorkerState()
    }

    @objc func restartWorker() {
        DispatchQueue.global(qos: .userInitiated).async {
            self.bootstrapWorkerService()
            Thread.sleep(forTimeInterval: 1.5)
            DispatchQueue.main.async {
                self.refreshWorkerState()
                self.trayWindow?.reload()
            }
        }
    }

    @objc func openLogs() {
        try? FileManager.default.createDirectory(at: RayFlockPaths.logsDir, withIntermediateDirectories: true)
        NSWorkspace.shared.open(RayFlockPaths.logsDir)
    }

    @objc func quitUIOnly() {
        NSApp.terminate(nil)
    }

    @objc func stopWorkerAndQuit() {
        let domain = ShellRunner.guiDomain()
        _ = ShellRunner.run("/bin/launchctl", args: ["bootout", "\(domain)/com.rayflock.worker"])
        NSApp.terminate(nil)
    }
}

@main
enum RayFlockWorkerMain {
    static func main() {
        let app = NSApplication.shared
        let delegate = WorkerAppDelegate()
        app.delegate = delegate
        app.run()
    }
}
