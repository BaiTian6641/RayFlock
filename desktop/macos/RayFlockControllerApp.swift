// SPDX-License-Identifier: Apache-2.0
import Cocoa
import WebKit

final class ControllerAppDelegate: NSObject, NSApplicationDelegate {
    private var statusItem: NSStatusItem!
    private var statusHeaderItem: NSMenuItem!
    private var loginToggleItem: NSMenuItem!
    private var monitorWindow: PinnedWebWindowController?
    private var trayWindow: PinnedWebWindowController?
    private var pollTimer: Timer?
    private var urlSession: URLSession!

    private var lastWorkersReady = 0
    private var lastWorkersTotal = 0
    private var lastManagerOnline = false
    private var lastTLSFP = ""

    func applicationDidFinishLaunching(_ notification: Notification) {
        installStandardEditMenu(appName: "RayFlock Controller")
        urlSession = URLSession(
            configuration: .ephemeral,
            delegate: PinnedURLSessionDelegate { [weak self] in self?.currentTLSFingerprint() },
            delegateQueue: nil
        )

        setupMenuBar()
        ensureClusterStarted { [weak self] in
            DispatchQueue.main.async {
                self?.refreshStatus()
                self?.openMonitorWindow()
            }
        }
        pollTimer = Timer.scheduledTimer(withTimeInterval: 5.0, repeats: true) { [weak self] _ in
            self?.refreshStatus()
        }
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        if !flag {
            openMonitorWindow()
        }
        return true
    }

    private func setupMenuBar() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        if let btn = statusItem.button {
            btn.image = makeMenuBarIcon()
            btn.imagePosition = .imageLeading
            btn.title = " RF"
        }

        let menu = NSMenu()
        statusHeaderItem = NSMenuItem(title: "RayFlock Controller · Starting...", action: nil, keyEquivalent: "")
        statusHeaderItem.isEnabled = false
        menu.addItem(statusHeaderItem)
        menu.addItem(NSMenuItem.separator())

        menu.addItem(withTitle: "Open Cluster Monitor...", action: #selector(openMonitorWindow), keyEquivalent: "m")
        menu.addItem(withTitle: "Open Local Worker Panel...", action: #selector(openTrayWindow), keyEquivalent: "w")
        menu.addItem(NSMenuItem.separator())

        menu.addItem(withTitle: "New 6-Digit Pairing PIN...", action: #selector(mintPairingPIN), keyEquivalent: "p")
        menu.addItem(withTitle: "Install / Update Blender Extension...", action: #selector(installBlenderExtension), keyEquivalent: "b")
        menu.addItem(NSMenuItem.separator())

        loginToggleItem = NSMenuItem(title: "Start at Login (LaunchAgent)", action: #selector(toggleLaunchAtLogin), keyEquivalent: "")
        loginToggleItem.state = isLaunchAgentInstalled() ? .on : .off
        menu.addItem(loginToggleItem)

        menu.addItem(withTitle: "Restart Manager Service", action: #selector(restartService), keyEquivalent: "r")
        menu.addItem(withTitle: "Open Logs Folder", action: #selector(openLogs), keyEquivalent: "")
        menu.addItem(NSMenuItem.separator())

        menu.addItem(withTitle: "Quit Controller UI (Keep Cluster Running)", action: #selector(quitUIOnly), keyEquivalent: "q")
        menu.addItem(withTitle: "Stop Cluster & Quit", action: #selector(stopClusterAndQuit), keyEquivalent: "")

        for item in menu.items where item.action != nil {
            item.target = self
        }
        statusItem.menu = menu
    }

    private func currentTLSFingerprint() -> String? {
        let certURL = RayFlockPaths.managerDir.appendingPathComponent("tls/server.crt")
        if let fp = TLSFingerprint.readPEMFingerprint(at: certURL) {
            return fp
        }
        return lastTLSFP.isEmpty ? nil : lastTLSFP
    }

    private func readAdminToken() -> String? {
        if let raw = try? String(contentsOf: RayFlockPaths.adminTokenFile, encoding: .utf8) {
            let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty { return trimmed }
        }
        // Fallback: parse bootstrap Admin Token from manager.out.log and persist to 0600 admin.token.
        let logURL = RayFlockPaths.logsDir.appendingPathComponent("manager.out.log")
        if let log = try? String(contentsOf: logURL, encoding: .utf8) {
            for line in log.components(separatedBy: .newlines) {
                if let range = line.range(of: "Admin Token:") {
                    let token = line[range.upperBound...].trimmingCharacters(in: .whitespaces)
                    if token.hasPrefix("rf_adm_") {
                        try? FileManager.default.createDirectory(at: RayFlockPaths.appSupportLower, withIntermediateDirectories: true)
                        FileManager.default.createFile(
                            atPath: RayFlockPaths.adminTokenFile.path,
                            contents: (token + "\n").data(using: .utf8),
                            attributes: [.posixPermissions: 0o600]
                        )
                        return token
                    }
                }
            }
        }
        return nil
    }

    private func isLaunchAgentInstalled() -> Bool {
        FileManager.default.fileExists(atPath: RayFlockPaths.controllerPlist.path)
    }

    private func writeControllerLaunchAgentPlist() {
        let fm = FileManager.default
        try? fm.createDirectory(at: RayFlockPaths.logsDir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        try? fm.createDirectory(at: RayFlockPaths.launchAgentsDir, withIntermediateDirectories: true)
        try? fm.createDirectory(at: RayFlockPaths.managerDir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])

        let binary = RayFlockPaths.bundledRayFlockBinary()
        let scripts = RayFlockPaths.ensureRuntimeInstalled()
        let blender = RayFlockPaths.detectBlenderBinary()
        let policy = RayFlockPaths.managerDir.appendingPathComponent("tray_policy.json").path

        let plist: [String: Any] = [
            "Label": "com.rayflock.up",
            "ProgramArguments": [
                binary, "up",
                "--listen", ":8443",
                "--worker-id", "wrk-\(Host.current().localizedName?.lowercased().replacingOccurrences(of: " ", with: "-") ?? "mac-controller")",
                "--blender", blender,
                "--blender-scripts-dir", scripts,
                "--vram-reserve-mb", "4096",
                "--idle-only=false",
                "--policy-file", policy,
                "--tray-listen", "127.0.0.1:8445",
                "--companion-listen", "127.0.0.1:8446",
            ],
            "LimitLoadToSessionType": "Aqua",
            "ProcessType": "Interactive",
            "RunAtLoad": true,
            "KeepAlive": true,
            "ThrottleInterval": 5,
            "EnvironmentVariables": [
                "PATH": "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
                "HOME": RayFlockPaths.home.path,
            ],
            "StandardOutPath": RayFlockPaths.logsDir.appendingPathComponent("manager.out.log").path,
            "StandardErrorPath": RayFlockPaths.logsDir.appendingPathComponent("manager.err.log").path,
        ]
        if let data = try? PropertyListSerialization.data(fromPropertyList: plist, format: .xml, options: 0) {
            try? data.write(to: RayFlockPaths.controllerPlist, options: .atomic)
        }
    }

    private func bootstrapControllerService() {
        if !isLaunchAgentInstalled() {
            writeControllerLaunchAgentPlist()
        }
        let domain = ShellRunner.guiDomain()
        _ = ShellRunner.run("/bin/launchctl", args: ["bootout", "\(domain)/com.rayflock.up"])
        _ = ShellRunner.run("/bin/launchctl", args: ["bootstrap", domain, RayFlockPaths.controllerPlist.path])
        _ = ShellRunner.run("/bin/launchctl", args: ["enable", "\(domain)/com.rayflock.up"])
        _ = ShellRunner.run("/bin/launchctl", args: ["kickstart", "-k", "\(domain)/com.rayflock.up"])
    }

    private func ensureClusterStarted(completion: @escaping () -> Void) {
        DispatchQueue.global(qos: .userInitiated).async {
            if self.probeHealthSync() {
                completion()
                return
            }
            self.bootstrapControllerService()
            for _ in 0..<20 {
                Thread.sleep(forTimeInterval: 0.3)
                if self.probeHealthSync() { break }
            }
            DispatchQueue.main.async {
                self.loginToggleItem.state = self.isLaunchAgentInstalled() ? .on : .off
            }
            completion()
        }
    }

    private func probeHealthSync() -> Bool {
        guard let url = URL(string: "https://127.0.0.1:8443/api/v1/health") else { return false }
        let sem = DispatchSemaphore(value: 0)
        var ok = false
        let task = urlSession.dataTask(with: url) { data, resp, _ in
            if let http = resp as? HTTPURLResponse, http.statusCode == 200,
               let data = data,
               let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any] {
                ok = true
                if let fp = json["tls_fingerprint_sha256"] as? String {
                    self.lastTLSFP = fp
                }
            }
            sem.signal()
        }
        task.resume()
        _ = sem.wait(timeout: .now() + 2.0)
        return ok
    }

    private func refreshStatus() {
        guard let url = URL(string: "https://127.0.0.1:8443/api/v1/health") else { return }
        urlSession.dataTask(with: url) { [weak self] data, resp, _ in
            guard let self = self else { return }
            if let http = resp as? HTTPURLResponse, http.statusCode == 200,
               let data = data,
               let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any] {
                let ready = json["workers_ready"] as? Int ?? 0
                let total = json["workers_total"] as? Int ?? 0
                let fp = json["tls_fingerprint_sha256"] as? String ?? self.lastTLSFP
                DispatchQueue.main.async {
                    self.lastManagerOnline = true
                    self.lastWorkersReady = ready
                    self.lastWorkersTotal = total
                    self.lastTLSFP = fp
                    self.statusItem.button?.title = " \(ready)/\(total)"
                    self.statusHeaderItem.title = "RayFlock Controller · \(ready)/\(total) Ready"
                }
            } else {
                DispatchQueue.main.async {
                    self.lastManagerOnline = false
                    self.statusItem.button?.title = " Off"
                    self.statusHeaderItem.title = "RayFlock Controller · Offline"
                }
            }
        }.resume()
    }

    private func updateActivationPolicy() {
        let anyVisible = (monitorWindow?.window?.isVisible == true) || (trayWindow?.window?.isVisible == true)
        if !anyVisible {
            NSApp.setActivationPolicy(.accessory)
        }
    }

    @objc func openMonitorWindow() {
        if monitorWindow == nil {
            monitorWindow = PinnedWebWindowController(
                title: "RayFlock Cluster Monitor",
                size: NSSize(width: 1280, height: 820),
                authToken: readAdminToken(),
                pinnedFPProvider: { [weak self] in self?.currentTLSFingerprint() },
                onClose: { [weak self] in self?.updateActivationPolicy() }
            )
            if let url = URL(string: "https://127.0.0.1:8443") {
                monitorWindow?.load(url: url)
            }
        }
        monitorWindow?.showAndFocus()
    }

    @objc func openTrayWindow() {
        if trayWindow == nil {
            trayWindow = PinnedWebWindowController(
                title: "RayFlock Local Worker Control",
                size: NSSize(width: 960, height: 720),
                pinnedFPProvider: { nil },
                onClose: { [weak self] in self?.updateActivationPolicy() }
            )
            if let url = RayFlockPaths.trayDashboardURL(in: RayFlockPaths.managerDir) {
                trayWindow?.load(url: url)
            }
        }
        trayWindow?.showAndFocus()
    }

    @objc func mintPairingPIN() {
        guard let token = readAdminToken(), let fp = currentTLSFingerprint() else {
            let alert = NSAlert()
            alert.alertStyle = .warning
            alert.messageText = "Manager Credentials Not Ready"
            alert.informativeText = "Start RayFlock Manager first and verify admin.token exists in ~/Library/Application Support/rayflock/."
            alert.runModal()
            return
        }
        let bin = RayFlockPaths.bundledRayFlockBinary()
        let res = ShellRunner.run(bin, args: [
            "token", "pin",
            "--manager", "https://127.0.0.1:8443",
            "--tls-fp", fp,
        ], env: ["RAYFLOCK_TOKEN": token])
        guard res.exitCode == 0 else {
            let alert = NSAlert()
            alert.alertStyle = .warning
            alert.messageText = "Failed to Mint Pairing PIN"
            alert.informativeText = res.stderr + "\n" + res.stdout
            alert.runModal()
            return
        }
        var pin = ""
        for line in res.stdout.components(separatedBy: .newlines) {
            if let r = line.range(of: "Pairing PIN:") {
                let rest = line[r.upperBound...].trimmingCharacters(in: .whitespaces)
                pin = rest.components(separatedBy: " ").first ?? rest
            }
        }
        let lanIP = ShellRunner.localLANIP()
        let managerURL = "https://\(lanIP):8443"
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(pin, forType: .string)

        let alert = NSAlert()
        alert.messageText = "6-Digit Worker Pairing PIN: \(pin)"
        alert.informativeText = """
        The PIN has been copied to your clipboard (valid 10 minutes).

        Manager URL: \(managerURL)
        TLS TOFU FP: \(fp)
        """
        alert.addButton(withTitle: "OK")
        alert.addButton(withTitle: "Copy Full Join Command")
        if alert.runModal() == .alertSecondButtonReturn {
            let cmd = "rayflock worker join --manager \(managerURL) --tls-fp \(fp) --pin \(pin)"
            NSPasteboard.general.clearContents()
            NSPasteboard.general.setString(cmd, forType: .string)
        }
    }

    @objc func installBlenderExtension() {
        BlenderInstaller.installExtensionInteractively()
    }

    @objc func toggleLaunchAtLogin() {
        let domain = ShellRunner.guiDomain()
        if isLaunchAgentInstalled() {
            _ = ShellRunner.run("/bin/launchctl", args: ["bootout", "\(domain)/com.rayflock.up"])
            try? FileManager.default.removeItem(at: RayFlockPaths.controllerPlist)
            loginToggleItem.state = .off
        } else {
            writeControllerLaunchAgentPlist()
            bootstrapControllerService()
            loginToggleItem.state = .on
        }
        refreshStatus()
    }

    @objc func restartService() {
        DispatchQueue.global(qos: .userInitiated).async {
            self.bootstrapControllerService()
            Thread.sleep(forTimeInterval: 1.5)
            DispatchQueue.main.async {
                self.refreshStatus()
                self.monitorWindow?.reload()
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

    @objc func stopClusterAndQuit() {
        let domain = ShellRunner.guiDomain()
        _ = ShellRunner.run("/bin/launchctl", args: ["bootout", "\(domain)/com.rayflock.up"])
        NSApp.terminate(nil)
    }
}

@main
enum RayFlockControllerMain {
    static func main() {
        let app = NSApplication.shared
        let delegate = ControllerAppDelegate()
        app.delegate = delegate
        app.run()
    }
}
