// SPDX-License-Identifier: Apache-2.0
import Cocoa
import CryptoKit
import Security
import WebKit

struct CommandResult {
    let exitCode: Int32
    let stdout: String
    let stderr: String
}

enum RayFlockPaths {
    static let home = FileManager.default.homeDirectoryForCurrentUser
    static let appSupportUpper = home.appendingPathComponent("Library/Application Support/RayFlock")
    static let appSupportLower = home.appendingPathComponent("Library/Application Support/rayflock")
    static let managerDir = appSupportLower.appendingPathComponent("manager")
    static let adminTokenFile = appSupportLower.appendingPathComponent("admin.token")
    static let workerDir = appSupportUpper.appendingPathComponent("worker")
    static let workerTokenFile = workerDir.appendingPathComponent("worker.token")
    static let blenderScriptsDir = appSupportUpper.appendingPathComponent("blender")
    static let logsDir = home.appendingPathComponent("Library/Logs/RayFlock")
    static let launchAgentsDir = home.appendingPathComponent("Library/LaunchAgents")
    static let controllerPlist = launchAgentsDir.appendingPathComponent("com.rayflock.up.plist")
    static let workerPlist = launchAgentsDir.appendingPathComponent("com.rayflock.worker.plist")
    static let companionDiscovery = home.appendingPathComponent(".config/rayflock/companion.json")

    static func bundledRayFlockBinary() -> String {
        if let res = Bundle.main.resourceURL {
            let bundled = res.appendingPathComponent("bin/rayflock").path
            if FileManager.default.isExecutableFile(atPath: bundled) {
                return bundled
            }
        }
        for candidate in [
            "/opt/homebrew/bin/rayflock",
            "/usr/local/bin/rayflock",
            home.appendingPathComponent(".local/bin/rayflock").path,
        ] {
            if FileManager.default.isExecutableFile(atPath: candidate) {
                return candidate
            }
        }
        return "/opt/homebrew/bin/rayflock"
    }

    static func bundledExtensionZip() -> String? {
        guard let res = Bundle.main.resourceURL else { return nil }
        let zip = res.appendingPathComponent("rayflock_blender_extension.zip").path
        return FileManager.default.fileExists(atPath: zip) ? zip : nil
    }

    static func bundledBlenderRuntimeDir() -> String? {
        guard let res = Bundle.main.resourceURL else { return nil }
        let dir = res.appendingPathComponent("blender").path
        let probe = res.appendingPathComponent("blender/runtime/probe_node.py").path
        return FileManager.default.fileExists(atPath: probe) ? dir : nil
    }

    private static func runtimeFingerprint(at dir: String) -> String {
        var hasher = SHA256()
        let baseURL = URL(fileURLWithPath: dir, isDirectory: true).standardizedFileURL
        var relPaths: [String] = []
        if let enumerator = FileManager.default.enumerator(
            at: baseURL,
            includingPropertiesForKeys: [.isRegularFileKey],
            options: [.skipsHiddenFiles]
        ) {
            for case let fileURL as URL in enumerator {
                if fileURL.pathExtension == "py" {
                    let std = fileURL.standardizedFileURL.path
                    let prefix = baseURL.path.hasSuffix("/") ? baseURL.path : baseURL.path + "/"
                    if std.hasPrefix(prefix) {
                        relPaths.append(String(std.dropFirst(prefix.count)))
                    }
                }
            }
        }
        relPaths.sort()
        for rel in relPaths {
            if let relData = (rel + "\n").data(using: .utf8) {
                hasher.update(data: relData)
            }
            if let data = try? Data(contentsOf: baseURL.appendingPathComponent(rel)) {
                hasher.update(data: data)
            }
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
    }

    static func readTrayToken(in dir: URL) -> String? {
        let tokenURL = dir.appendingPathComponent("tray.token")
        guard let raw = try? String(contentsOf: tokenURL, encoding: .utf8) else { return nil }
        let tok = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        return tok.isEmpty ? nil : tok
    }

    static func trayDashboardURL(in dir: URL) -> URL? {
        if let tok = readTrayToken(in: dir) {
            return URL(string: "http://127.0.0.1:8445/?token=\(tok)")
        }
        return URL(string: "http://127.0.0.1:8445")
    }

    static func ensureRuntimeInstalled() -> String {
        let probeTarget = blenderScriptsDir.appendingPathComponent("runtime/probe_node.py").path
        let stampURL = blenderScriptsDir.appendingPathComponent(".rayflock_runtime.sha256")
        if let bundled = bundledBlenderRuntimeDir() {
            let expectedFP = runtimeFingerprint(at: bundled)
            let installedFP = (try? String(contentsOf: stampURL, encoding: .utf8))?.trimmingCharacters(in: .whitespacesAndNewlines)
            if FileManager.default.fileExists(atPath: probeTarget), installedFP == expectedFP {
                return blenderScriptsDir.path
            }
            try? FileManager.default.createDirectory(at: appSupportUpper, withIntermediateDirectories: true)
            let fm = FileManager.default
            let staging = appSupportUpper.appendingPathComponent("blender.staging.\(ProcessInfo.processInfo.processIdentifier)")
            try? fm.removeItem(at: staging)
            if (try? fm.copyItem(atPath: bundled, toPath: staging.path)) != nil {
                try? expectedFP.write(to: staging.appendingPathComponent(".rayflock_runtime.sha256"), atomically: true, encoding: .utf8)
                try? fm.removeItem(at: blenderScriptsDir)
                try? fm.moveItem(at: staging, to: blenderScriptsDir)
            }
            if fm.fileExists(atPath: probeTarget) {
                return blenderScriptsDir.path
            }
            return bundled
        }
        return blenderScriptsDir.path
    }

    static func detectBlenderBinary() -> String {
        let defaultPath = "/Applications/Blender.app/Contents/MacOS/Blender"
        if FileManager.default.isExecutableFile(atPath: defaultPath) {
            return defaultPath
        }
        let userApp = home.appendingPathComponent("Applications/Blender.app/Contents/MacOS/Blender").path
        if FileManager.default.isExecutableFile(atPath: userApp) {
            return userApp
        }
        return defaultPath
    }
}

enum ShellRunner {
    @discardableResult
    static func run(_ executable: String, args: [String], env: [String: String]? = nil) -> CommandResult {
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: executable)
        proc.arguments = args
        var fullEnv = ProcessInfo.processInfo.environment
        fullEnv["PATH"] = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
        if let env = env {
            for (k, v) in env { fullEnv[k] = v }
        }
        proc.environment = fullEnv

        let outPipe = Pipe()
        let errPipe = Pipe()
        proc.standardOutput = outPipe
        proc.standardError = errPipe

        do {
            try proc.run()
            proc.waitUntilExit()
        } catch {
            return CommandResult(exitCode: -1, stdout: "", stderr: error.localizedDescription)
        }
        let outStr = String(data: outPipe.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
        let errStr = String(data: errPipe.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
        return CommandResult(exitCode: proc.terminationStatus, stdout: outStr, stderr: errStr)
    }

    static func localLANIP() -> String {
        for iface in ["en0", "en1", "en2"] {
            let res = run("/usr/sbin/ipconfig", args: ["getifaddr", iface])
            let ip = res.stdout.trimmingCharacters(in: .whitespacesAndNewlines)
            if res.exitCode == 0 && !ip.isEmpty {
                return ip
            }
        }
        return "127.0.0.1"
    }

    static func guiDomain() -> String {
        return "gui/\(getuid())"
    }
}

enum TLSFingerprint {
    static func sha256Hex(of trust: SecTrust) -> String? {
        guard let chain = SecTrustCopyCertificateChain(trust) as? [SecCertificate],
              let leaf = chain.first else {
            return nil
        }
        let der = SecCertificateCopyData(leaf) as Data
        let digest = SHA256.hash(data: der)
        return digest.map { String(format: "%02x", $0) }.joined()
    }

    static func readPEMFingerprint(at url: URL) -> String? {
        guard let pem = try? String(contentsOf: url, encoding: .utf8) else { return nil }
        let lines = pem
            .components(separatedBy: .newlines)
            .filter { !$0.hasPrefix("-----") && !$0.trimmingCharacters(in: .whitespaces).isEmpty }
        guard let der = Data(base64Encoded: lines.joined()) else { return nil }
        let digest = SHA256.hash(data: der)
        return digest.map { String(format: "%02x", $0) }.joined()
    }
}

/// Template vector menu bar icon representing RayFlock's distributed light beams.
func makeMenuBarIcon() -> NSImage {
    let size = NSSize(width: 18, height: 18)
    let img = NSImage(size: size, flipped: false) { rect in
        NSColor.labelColor.setStroke()
        NSColor.labelColor.setFill()

        let prism = NSBezierPath()
        prism.move(to: NSPoint(x: 9, y: 15.5))
        prism.line(to: NSPoint(x: 3.0, y: 4.0))
        prism.line(to: NSPoint(x: 15.0, y: 4.0))
        prism.close()
        prism.lineWidth = 1.6
        prism.lineJoinStyle = .round
        prism.stroke()

        // Three ray nodes inside/emanating from the prism.
        for pt in [NSPoint(x: 9, y: 9.2), NSPoint(x: 6.5, y: 6.0), NSPoint(x: 11.5, y: 6.0)] {
            let dot = NSBezierPath(ovalIn: NSRect(x: pt.x - 1.3, y: pt.y - 1.3, width: 2.6, height: 2.6))
            dot.fill()
        }
        return true
    }
    img.isTemplate = true
    return img
}

/// Installs standard Cmd+C/V/X/A/W/Q menu commands so WKWebView text fields work naturally.
func installStandardEditMenu(appName: String) {
    let mainMenu = NSMenu()
    let appItem = NSMenuItem()
    let appMenu = NSMenu()
    appMenu.addItem(withTitle: "Hide \(appName)", action: #selector(NSApplication.hide(_:)), keyEquivalent: "h")
    appMenu.addItem(NSMenuItem.separator())
    appMenu.addItem(withTitle: "Quit \(appName)", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
    appItem.submenu = appMenu
    mainMenu.addItem(appItem)

    let editItem = NSMenuItem()
    let editMenu = NSMenu(title: "Edit")
    editMenu.addItem(withTitle: "Undo", action: Selector(("undo:")), keyEquivalent: "z")
    editMenu.addItem(withTitle: "Redo", action: Selector(("redo:")), keyEquivalent: "Z")
    editMenu.addItem(NSMenuItem.separator())
    editMenu.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
    editMenu.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
    editMenu.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
    editMenu.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
    editItem.submenu = editMenu
    mainMenu.addItem(editItem)

    let winItem = NSMenuItem()
    let winMenu = NSMenu(title: "Window")
    winMenu.addItem(withTitle: "Close Window", action: #selector(NSWindow.performClose(_:)), keyEquivalent: "w")
    winItem.submenu = winMenu
    mainMenu.addItem(winItem)

    NSApp.mainMenu = mainMenu
}

/// Reusable WKWebView window with pinned TLS verification for local self-signed Manager certs.
final class PinnedWebWindowController: NSWindowController, WKNavigationDelegate, NSWindowDelegate {
    private let webView: WKWebView
    private var pinnedFPProvider: () -> String?
    private let onClose: (() -> Void)?

    init(title: String, size: NSSize, authToken: String? = nil, pinnedFPProvider: @escaping () -> String?, onClose: (() -> Void)? = nil) {
        self.pinnedFPProvider = pinnedFPProvider
        self.onClose = onClose

        let config = WKWebViewConfiguration()
        config.websiteDataStore = .default()
        if let token = authToken, !token.isEmpty {
            let escaped = token
                .replacingOccurrences(of: "\\", with: "\\\\")
                .replacingOccurrences(of: "'", with: "\\'")
            let js = """
            try {
              if (window.location.origin === 'https://127.0.0.1:8443' || window.location.origin === 'https://localhost:8443') {
                window.localStorage.removeItem('rayflock.api.baseUrl');
                window.localStorage.removeItem('rayflock.api.base');
                window.localStorage.setItem('rayflock.auth.token', '\(escaped)');
              }
            } catch(e) {}
            """
            let script = WKUserScript(source: js, injectionTime: .atDocumentStart, forMainFrameOnly: true)
            config.userContentController.addUserScript(script)
        }

        self.webView = WKWebView(frame: NSRect(origin: .zero, size: size), configuration: config)
        let window = NSWindow(
            contentRect: NSRect(origin: .zero, size: size),
            styleMask: [.titled, .closable, .miniaturizable, .resizable],
            backing: .buffered,
            defer: false
        )
        window.title = title
        window.center()
        window.isReleasedWhenClosed = false
        window.contentView = webView
        super.init(window: window)
        window.delegate = self
        webView.navigationDelegate = self
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) not supported") }

    func load(url: URL) {
        webView.load(URLRequest(url: url))
    }

    func reload() {
        webView.reload()
    }

    func showAndFocus() {
        NSApp.setActivationPolicy(.regular)
        showWindow(nil)
        window?.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    func windowWillClose(_ notification: Notification) {
        onClose?()
    }

    func webView(_ webView: WKWebView, didReceive challenge: URLAuthenticationChallenge,
                 completionHandler: @escaping (URLSession.AuthChallengeDisposition, URLCredential?) -> Void) {
        guard challenge.protectionSpace.authenticationMethod == NSURLAuthenticationMethodServerTrust,
              let trust = challenge.protectionSpace.serverTrust else {
            completionHandler(.performDefaultHandling, nil)
            return
        }
        let host = challenge.protectionSpace.host
        if (host == "127.0.0.1" || host == "localhost"),
           let expected = pinnedFPProvider()?.lowercased(),
           !expected.isEmpty {
            if let actual = TLSFingerprint.sha256Hex(of: trust)?.lowercased(), actual == expected {
                completionHandler(.useCredential, URLCredential(trust: trust))
            } else {
                completionHandler(.cancelAuthenticationChallenge, nil)
            }
            return
        }
        completionHandler(.performDefaultHandling, nil)
    }

    func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction,
                 decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        if let url = navigationAction.request.url,
           let host = url.host,
           host != "127.0.0.1" && host != "localhost" && navigationAction.navigationType == .linkActivated {
            NSWorkspace.shared.open(url)
            decisionHandler(.cancel)
            return
        }
        decisionHandler(.allow)
    }
}

final class PinnedURLSessionDelegate: NSObject, URLSessionDelegate {
    private let fpProvider: () -> String?
    init(fpProvider: @escaping () -> String?) { self.fpProvider = fpProvider }

    func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge,
                    completionHandler: @escaping (URLSession.AuthChallengeDisposition, URLCredential?) -> Void) {
        guard challenge.protectionSpace.authenticationMethod == NSURLAuthenticationMethodServerTrust,
              let trust = challenge.protectionSpace.serverTrust else {
            completionHandler(.performDefaultHandling, nil)
            return
        }
        if let expected = fpProvider()?.lowercased(), !expected.isEmpty {
            if let actual = TLSFingerprint.sha256Hex(of: trust)?.lowercased(), actual == expected {
                completionHandler(.useCredential, URLCredential(trust: trust))
            } else {
                completionHandler(.cancelAuthenticationChallenge, nil)
            }
            return
        }
        completionHandler(.performDefaultHandling, nil)
    }
}

enum BlenderInstaller {
    static func installExtensionInteractively() {
        guard let zipPath = RayFlockPaths.bundledExtensionZip() else {
            let alert = NSAlert()
            alert.messageText = "Blender Extension Bundle Not Found"
            alert.informativeText = "rayflock_blender_extension.zip was not found inside this app bundle."
            alert.runModal()
            return
        }
        var blenderPath = RayFlockPaths.detectBlenderBinary()
        if !FileManager.default.isExecutableFile(atPath: blenderPath) {
            let panel = NSOpenPanel()
            panel.title = "Select Blender.app (5.3.1+ / 5.2 LTS / 4.5 LTS)"
            panel.allowedContentTypes = [.applicationBundle]
            panel.canChooseFiles = true
            panel.canChooseDirectories = false
            guard panel.runModal() == .OK, let appURL = panel.url else { return }
            blenderPath = appURL.appendingPathComponent("Contents/MacOS/Blender").path
        }

        let res = ShellRunner.run(blenderPath, args: [
            "--command", "extension", "install-file", "-r", "user_default", "-e", zipPath,
        ])
        let alert = NSAlert()
        if res.exitCode == 0 {
            alert.messageText = "RayFlock Blender Extension Installed"
            alert.informativeText = "Installed and enabled into:\n\(blenderPath)\n\nRestart Blender if it is already open. RayFlock will auto-connect and route F12 / Ctrl+F12 to your cluster."
        } else {
            alert.alertStyle = .warning
            alert.messageText = "Blender Extension Installation Failed"
            alert.informativeText = (res.stderr + "\n" + res.stdout).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        alert.runModal()
    }
}
