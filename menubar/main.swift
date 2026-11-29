import AppKit

// Menu bar controller for the local system: Postgres, the LLM (Gemma), the embedder, the Burrow server and the
// local GopherMind site. Postgres is a container (burrow/deploy/local/compose.yaml). The rest are launchd agents,
// installed by gophermind/scripts/local-llm.sh, burrow/scripts/local-service.sh (embedder and Burrow) and
// gophermind/scripts/local-service.sh. Each service is one port to probe plus shell commands to start and stop it.

let home = NSHomeDirectory()
let uid = getuid()
let llmLabel = "com.gophermind.local.llm"
let llmPlist = "\(home)/Library/LaunchAgents/\(llmLabel).plist"
let embLabel = "com.gophermind.local.embedder"
let embPlist = "\(home)/Library/LaunchAgents/\(embLabel).plist"
let burrowLabel = "com.gophermind.local.burrow"
let burrowPlist = "\(home)/Library/LaunchAgents/\(burrowLabel).plist"
let localLogs = "\(home)/Library/Logs/gophermind-local"
let gmLabel = "com.gophermind.local.server"
let gmPlist = "\(home)/Library/LaunchAgents/\(gmLabel).plist"
// build.sh records the checkout it built from, so the app works wherever the repository is cloned.
let repoRoot = Bundle.main.object(forInfoDictionaryKey: "TeamGopherRoot") as? String ?? "\(home)/Projects/TeamGopher"
func shellQuote(_ s: String) -> String { "'" + s.replacingOccurrences(of: "'", with: "'\\''") + "'" }
let compose = "docker compose -f " + shellQuote("\(repoRoot)/burrow/deploy/local/compose.yaml")

struct Service {
    let name: String
    let port: Int
    let path: String?  // nil: not an HTTP service, an open port means up
    let start: String
    let stop: String
    let log: String?
    let openURL: String?
}

// Order matters: Burrow needs Postgres, the LLM and the embedder, so they start first and stop last.
func agentStart(_ label: String, _ plist: String) -> String {
    "launchctl print gui/\(uid)/\(label) >/dev/null 2>&1 && launchctl kickstart gui/\(uid)/\(label) || launchctl bootstrap gui/\(uid) \(plist)"
}
func agentStop(_ label: String) -> String { "launchctl bootout gui/\(uid)/\(label)" }

let services: [Service] = [
    Service(
        name: "Postgres (Burrow catalog)", port: 5433, path: nil,
        start: "open -ga OrbStack; for i in {1..60}; do docker info >/dev/null 2>&1 && break; sleep 1; done; \(compose) up -d --wait db",
        stop: "\(compose) stop db",
        log: nil, openURL: nil),
    Service(
        name: "LLM (Gemma 4)", port: 8081, path: "/v1/models",
        start: agentStart(llmLabel, llmPlist), stop: agentStop(llmLabel),
        log: "\(localLogs)/llm.log", openURL: nil),
    Service(
        name: "Embedder (nomic)", port: 8083, path: "/health",
        start: agentStart(embLabel, embPlist), stop: agentStop(embLabel),
        log: "\(localLogs)/embedder.log", openURL: nil),
    // Burrow's agent also starts OrbStack and the Postgres container if they are down.
    Service(
        name: "Burrow server", port: 8085, path: "/healthz",
        start: agentStart(burrowLabel, burrowPlist),
        stop: agentStop(burrowLabel),
        log: "\(localLogs)/burrow.log", openURL: "http://localhost:8085/"),
    Service(
        name: "Gophermind (local site)", port: 8090, path: "/",
        start: agentStart(gmLabel, gmPlist), stop: agentStop(gmLabel),
        log: "\(localLogs)/server.log", openURL: "http://127.0.0.1:8090/"),
]

func sh(_ cmd: String) {
    let p = Process()
    p.executableURL = URL(fileURLWithPath: "/bin/zsh")
    p.arguments = ["-lc", cmd]
    p.standardOutput = FileHandle.nullDevice
    p.standardError = FileHandle.nullDevice
    try? p.run()
    p.waitUntilExit()
}

func tcpOpen(_ port: Int) -> Bool {
    let fd = socket(AF_INET, SOCK_STREAM, 0)
    if fd < 0 { return false }
    defer { close(fd) }
    var addr = sockaddr_in()
    addr.sin_family = sa_family_t(AF_INET)
    addr.sin_port = in_port_t(port).bigEndian
    addr.sin_addr.s_addr = inet_addr("127.0.0.1")
    return withUnsafePointer(to: &addr) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
            connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) == 0
        }
    }
}

// Up means an HTTP service answers (any response, including 401), or a plain TCP service accepts connections.
func isUp(_ s: Service) -> Bool {
    guard let path = s.path else { return tcpOpen(s.port) }
    return httpUp(s.port, path)
}

func httpUp(_ port: Int, _ path: String) -> Bool {
    var req = URLRequest(url: URL(string: "http://127.0.0.1:\(port)\(path)")!)
    req.timeoutInterval = 1.5
    let sem = DispatchSemaphore(value: 0)
    var up = false
    URLSession.shared.dataTask(with: req) { _, resp, _ in
        up = resp is HTTPURLResponse
        sem.signal()
    }.resume()
    _ = sem.wait(timeout: .now() + 2)
    return up
}

func waitDown(_ s: Service, seconds: Int = 30) {
    for _ in 0..<seconds where isUp(s) { Thread.sleep(forTimeInterval: 1) }
}

final class App: NSObject, NSApplicationDelegate {
    let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
    let queue = DispatchQueue(label: "work")
    var rows: [NSMenuItem] = []
    var up = [Bool](repeating: false, count: services.count)
    var busy = Set<Int>()

    func applicationDidFinishLaunching(_ n: Notification) {
        let menu = NSMenu()
        for (i, s) in services.enumerated() {
            let row = NSMenuItem(title: s.name, action: nil, keyEquivalent: "")
            let sub = NSMenu()
            for (title, sel) in [("Start", #selector(start(_:))), ("Stop", #selector(stop(_:))),
                                 ("Restart", #selector(restart(_:)))] {
                let m = NSMenuItem(title: title, action: sel, keyEquivalent: "")
                m.target = self; m.tag = i; sub.addItem(m)
            }
            sub.addItem(.separator())
            if s.openURL != nil {
                let m = NSMenuItem(title: "Open in browser", action: #selector(openSite(_:)), keyEquivalent: "")
                m.target = self; m.tag = i; sub.addItem(m)
            }
            if s.log != nil {
                let l = NSMenuItem(title: "Show log", action: #selector(showLog(_:)), keyEquivalent: "")
                l.target = self; l.tag = i; sub.addItem(l)
            }
            if sub.items.last?.isSeparatorItem == true { sub.removeItem(at: sub.items.count - 1) }
            row.submenu = sub
            menu.addItem(row)
            rows.append(row)
        }
        menu.addItem(.separator())
        for (title, sel) in [("Start all", #selector(startAll)), ("Stop all", #selector(stopAll))] {
            let m = NSMenuItem(title: title, action: sel, keyEquivalent: "")
            m.target = self; menu.addItem(m)
        }
        menu.addItem(.separator())
        menu.addItem(NSMenuItem(title: "Quit", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q"))
        item.menu = menu
        render()
        Timer.scheduledTimer(withTimeInterval: 5, repeats: true) { [weak self] _ in self?.poll() }
        poll()
    }

    func poll() {
        queue.async {
            let now = services.map(isUp)
            DispatchQueue.main.async { self.up = now; self.render() }
        }
    }

    func dot(_ i: Int) -> NSColor {
        busy.contains(i) ? .systemYellow : (up[i] ? .systemGreen : .systemRed)
    }

    func render() {
        // Gopher glyph (template image, recolored by the system) plus one dot for overall health.
        let all = up.allSatisfy { $0 }
        let none = !up.contains(true)
        let color: NSColor = !busy.isEmpty ? .systemYellow : (all ? .systemGreen : (none ? .systemRed : .systemOrange))
        if let path = Bundle.main.path(forResource: "gopher", ofType: "png"), let img = NSImage(contentsOfFile: path) {
            img.size = NSSize(width: 18, height: 18)
            img.isTemplate = true
            item.button?.image = img
            item.button?.imagePosition = .imageLeft
        }
        item.button?.attributedTitle = NSAttributedString(string: "\u{25CF}", attributes: [.foregroundColor: color])
        for (i, row) in rows.enumerated() {
            let state = busy.contains(i) ? "working" : (up[i] ? "running" : "stopped")
            let t = NSMutableAttributedString(string: "\u{25CF} ", attributes: [.foregroundColor: dot(i)])
            t.append(NSAttributedString(string: "\(services[i].name): \(state)"))
            row.attributedTitle = t
            row.submenu?.items.first { $0.title == "Start" }?.isEnabled = !up[i] && !busy.contains(i)
            row.submenu?.items.first { $0.title == "Stop" }?.isEnabled = up[i] && !busy.contains(i)
            row.submenu?.items.first { $0.title == "Restart" }?.isEnabled = !busy.contains(i)
        }
    }

    // Run work for one service on the background queue, with the row marked busy.
    func run(_ i: Int, _ work: @escaping () -> Void) {
        busy.insert(i); render()
        queue.async {
            work()
            let now = isUp(services[i])
            DispatchQueue.main.async { self.busy.remove(i); self.up[i] = now; self.render() }
        }
    }

    func startWork(_ s: Service) {
        sh(s.start)
        for _ in 0..<120 where !isUp(s) { Thread.sleep(forTimeInterval: 1) }
    }

    func stopWork(_ s: Service) { sh(s.stop); waitDown(s) }

    @objc func start(_ m: NSMenuItem) { let s = services[m.tag]; run(m.tag) { self.startWork(s) } }
    @objc func stop(_ m: NSMenuItem) { let s = services[m.tag]; run(m.tag) { self.stopWork(s) } }
    @objc func restart(_ m: NSMenuItem) {
        let s = services[m.tag]; run(m.tag) { self.stopWork(s); self.startWork(s) }
    }
    @objc func startAll() {
        for i in services.indices { busy.insert(i) }
        render()
        queue.async {
            for (i, s) in services.enumerated() where !isUp(s) {
                self.startWork(s)
                DispatchQueue.main.async { self.busy.remove(i); self.render() }
            }
            DispatchQueue.main.async { self.busy.removeAll(); self.poll() }
        }
    }
    @objc func stopAll() {
        for i in services.indices { busy.insert(i) }
        render()
        queue.async {
            for (i, s) in services.enumerated().reversed() {
                self.stopWork(s)
                DispatchQueue.main.async { self.busy.remove(i); self.render() }
            }
            DispatchQueue.main.async { self.busy.removeAll(); self.poll() }
        }
    }
    @objc func openSite(_ m: NSMenuItem) {
        if let u = services[m.tag].openURL, let url = URL(string: u) { NSWorkspace.shared.open(url) }
    }
    @objc func showLog(_ m: NSMenuItem) {
        if let log = services[m.tag].log { NSWorkspace.shared.open(URL(fileURLWithPath: log)) }
    }
}

let app = NSApplication.shared
app.setActivationPolicy(.accessory)
let delegate = App()
app.delegate = delegate
app.run()
