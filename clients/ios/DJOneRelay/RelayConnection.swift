// RelayConnection.swift —— 原生 TCP + Token 认证 + JSON 行控制协议
// （协议见 docs/CLIENT-PROTOCOL.md；音频通道为裸 PCM 8k/16bit/mono）
import Foundation
import Network
import Combine

struct ModuleStatus: Codable {
    var signal: Int = 0
    var net: String = ""
    var operatorName: String = ""
    var number: String = ""
}

struct SmsItem: Identifiable, Codable {
    var id: String
    var from: String
    var text: String
    var time: String
    var unread: Bool
}

struct ThreadItem: Identifiable {
    var id: String { from }
    var from: String
    var last: String
    var time: String
    var count: Int
    var unread: Bool
}

struct CallRec: Identifiable {
    var id: String { number + start }
    var number: String
    var direction: String
    var start: String
    var duration: Int
}

final class RelayConnection: ObservableObject {
    static let shared = RelayConnection()

    @Published var connected = false
    @Published var status = ModuleStatus()
    @Published var sms: [SmsItem] = []
    @Published var threads: [ThreadItem] = []
    @Published var callLog: [CallRec] = []
    @Published var ip = ""
    @Published var callState = ""      // dialing/ringing/incoming/active/ended
    @Published var callNumber = ""
    @Published var voiceCap = false
    @Published var toast = ""

    var server = ""     // host:port
    var token = ""
    var openThreadFrom: String?

    private var ctrlConn: NWConnection?
    private var audioConn: NWConnection?
    private var buffer = Data()

    private var downlinkHandler: ((Data) -> Void)?

    // MARK: - 连接
    func connect(server: String, token: String) {
        self.server = server
        self.token = token
        disconnect()
        let parts = server.split(separator: ":")
        guard let host = NWEndpoint.Host(parts.first ?? ""),
              let port = NWEndpoint.Port(parts.count > 1 ? parts[1] : "7575") else {
            toast = "云端地址格式错误（host:port）"
            return
        }
        let conn = NWConnection(host: host, port: port, using: .tcp)
        ctrlConn = conn
        conn.stateUpdateHandler = { [weak self] state in
            DispatchQueue.main.async {
                switch state {
                case .ready:
                    self?.connected = true
                    self?.sendCtrlLine("CLIENT \(self?.token ?? "")")
                    self?.send(json: ["op": "hello"])
                    self?.send(json: ["op": "status"])
                    self?.send(json: ["op": "sms.threads"])
                    self?.send(json: ["op": "call.log"])
                case .failed, .cancelled:
                    self?.connected = false
                default: break
                }
            }
        }
        conn.start(queue: .global())
        receiveLoop(conn)
    }

    func disconnect() {
        ctrlConn?.cancel()
        ctrlConn = nil
        audioConn?.cancel()
        audioConn = nil
        DispatchQueue.main.async { self.connected = false }
    }

    private func receiveLoop(_ conn: NWConnection) {
        conn.receive(minimumIncompleteLength: 1, maximumLength: 64 * 1024) { [weak self] data, _, isComplete, error in
            guard let self else { return }
            if let data, !data.isEmpty {
                self.buffer.append(data)
                self.processBuffer()
            }
            if error == nil && !isComplete {
                self.receiveLoop(conn)
            } else {
                DispatchQueue.main.async { self.connected = false; self.toast = "连接断开" }
            }
        }
    }

    private func processBuffer() {
        while let idx = buffer.firstIndex(of: 0x0A) {
            var line = buffer.subdata(in: buffer.startIndex..<idx)
            buffer.removeSubrange(buffer.startIndex...idx)
            if line.last == 0x0D { line.removeLast() }
            guard let obj = try? JSONSerialization.jsonObject(with: line) as? [String: Any] else { continue }
            handle(obj)
        }
    }

    private func handle(_ m: [String: Any]) {
        DispatchQueue.main.async {
            switch m["ev"] as? String {
            case "hello":
                self.voiceCap = (m["voice"] as? Bool) ?? false
            case "status":
                self.status = ModuleStatus(
                    signal: (m["signal"] as? Int) ?? 0,
                    net: (m["net"] as? String) ?? "",
                    operatorName: (m["operator"] as? String) ?? "",
                    number: (m["number"] as? String) ?? "")
            case "sms.list":
                if let items = m["items"] as? [[String: Any]] {
                    self.sms = items.map {
                        SmsItem(id: "\($0["id"] ?? "")", from: ($0["from"] as? String) ?? "",
                                text: ($0["text"] as? String) ?? "", time: ($0["time"] as? String) ?? "",
                                unread: ($0["unread"] as? Bool) ?? false)
                    }
                }
            case "sms.threads":
                if let items = m["items"] as? [[String: Any]] {
                    self.threads = items.map {
                        ThreadItem(from: ($0["from"] as? String) ?? "", last: ($0["last"] as? String) ?? "",
                                   time: ($0["time"] as? String) ?? "", count: ($0["count"] as? Int) ?? 0,
                                   unread: ($0["unread"] as? Bool) ?? false)
                    }
                }
            case "sms.thread":
                if let items = m["items"] as? [[String: Any]] {
                    self.sms = items.map {
                        SmsItem(id: "\($0["id"] ?? "")", from: ($0["from"] as? String) ?? "",
                                text: ($0["text"] as? String) ?? "", time: ($0["time"] as? String) ?? "",
                                unread: ($0["unread"] as? Bool) ?? false)
                    }
                }
            case "call.log":
                if let items = m["items"] as? [[String: Any]] {
                    self.callLog = items.map {
                        CallRec(number: ($0["number"] as? String) ?? "", direction: ($0["direction"] as? String) ?? "",
                                start: ($0["start"] as? String) ?? "", duration: ($0["duration"] as? Int) ?? 0)
                    }
                }
            case "device.net":
                let raw = (m["ip"] as? String) ?? ""
                if let r = raw.range(of: "\"([0-9.]+)\"", options: .regularExpression) {
                    self.ip = String(raw[r]).replacingOccurrences(of: "\"", with: "")
                }
            case "sms.recv":
                self.toast = "新短信：\(m["from"] ?? "")"
                if self.openThreadFrom != nil { self.openThread(self.openThreadFrom!) }
                else { self.refreshThreads() }
            case "call.state":
                self.callState = (m["state"] as? String) ?? ""
                self.callNumber = (m["number"] as? String) ?? ""
                if self.callState == "active" && self.voiceCap { self.openAudio() }
                if self.callState == "ended" { self.closeAudio() }
            case "sms.sent":
                self.toast = (m["ok"] as? Bool) == true ? "短信已发送" : "发送失败：\(m["err"] ?? "")"
            case "error":
                self.toast = "错误：\(m["what"] ?? "")"
            default: break
            }
        }
    }

    // MARK: - 控制面发送
    private func send(json: [String: Any]) {
        guard var data = try? JSONSerialization.data(withJSONObject: json) else { return }
        data.append(0x0A)
        ctrlConn?.send(content: data, completion: .contentProcessed { _ in })
    }

    private func sendCtrlLine(_ s: String) {
        ctrlConn?.send(content: Data((s + "\n").utf8), completion: .contentProcessed { _ in })
    }

    func refreshStatus() { send(json: ["op": "status"]) }
    func refreshThreads() { send(json: ["op": "sms.threads"]) }
    func openThread(_ from: String) { send(json: ["op": "sms.thread", "from": from]) }
    func refreshCallLog() { send(json: ["op": "call.log"]) }
    func sendSms(to: String, text: String) { send(json: ["op": "sms.send", "to": to, "text": text]) }
    func delSms(_ id: String) {
        send(json: ["op": "sms.del", "id": id])
        DispatchQueue.main.asyncAfter(deadline: .now() + 0.4) { self.refreshSms() }
    }
    func dial(_ n: String) { send(json: ["op": "call.dial", "number": n]) }
    func answer() { send(json: ["op": "call.answer"]) }
    func hangup() { send(json: ["op": "call.hangup"]) }

    // MARK: - 语音（裸 PCM over TCP；播放/采集见 CallAudio）
    func openAudio() {
        guard audioConn == nil else { return }
        let parts = server.split(separator: ":")
        guard let host = NWEndpoint.Host(parts.first ?? ""),
              let port = NWEndpoint.Port(parts.count > 1 ? parts[1] : "7580") else { return }
        let conn = NWConnection(host: host, port: port, using: .tcp)
        audioConn = conn
        conn.stateUpdateHandler = { [weak self] state in
            if case .ready = state {
                self?.sendCtrlAudio("CLIENT \(self?.token ?? "")")
                CallAudio.shared.start(downlink: { data in
                    // 下行回调由 receive 处理
                })
            }
        }
        conn.start(queue: .global())
        receiveAudio(conn)
    }

    private func receiveAudio(_ conn: NWConnection) {
        conn.receive(minimumIncompleteLength: 320, maximumLength: 64 * 1024) { [weak self] data, _, isComplete, error in
            guard let self else { return }
            if let data, !data.isEmpty {
                CallAudio.shared.enqueue(data)
            }
            if error == nil && !isComplete {
                self.receiveAudio(conn)
            }
        }
    }

    private func sendCtrlAudio(_ s: String) {
        audioConn?.send(content: Data((s + "\n").utf8), completion: .contentProcessed { _ in })
    }

    func sendUplink(_ data: Data) {
        audioConn?.send(content: data, completion: .contentProcessed { _ in })
    }

    func closeAudio() {
        audioConn?.cancel()
        audioConn = nil
        CallAudio.shared.stop()
    }
}
