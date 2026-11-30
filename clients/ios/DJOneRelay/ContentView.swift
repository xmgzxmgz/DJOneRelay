// ContentView.swift —— 主界面：设置 / 状态 / 短信 / 通话
import SwiftUI

struct ContentView: View {
    @ObservedObject var r = RelayConnection.shared
    @AppStorage("server") var server = ""
    @AppStorage("token") var token = ""
    @State var tab = 0
    @State var smsTo = ""
    @State var smsText = ""
    @State var callNum = ""
    @State var openThread: String?

    var body: some View {
        NavigationStack {
            VStack(spacing: 0) {
                HStack {
                    Circle().fill(r.connected ? .green : .gray).frame(width: 9, height: 9)
                    Text(r.connected ? "DJOneRelay · 已连接" : "DJOneRelay · 未连接").font(.headline)
                    Spacer()
                }.padding()

                if !r.connected {
                    setupForm
                } else {
                    Picker("", selection: $tab) {
                        Text("状态").tag(0)
                        Text("短信").tag(1)
                        Text("通话").tag(2)
                    }.pickerStyle(.segmented).padding(.horizontal)

                    switch tab {
                    case 0: statusView
                    case 1: smsView
                    default: callView
                    }                }
                Spacer()
                if !r.toast.isEmpty {
                    Text(r.toast).font(.footnote).padding(8)
                        .background(.ultraThinMaterial, in: Capsule()).padding(.bottom, 20)
                }
            }
            .background(Color(.systemGroupedBackground))
            .navigationBarTitleDisplayMode(.inline)
        }
    }

    private var setupForm: some View {
        VStack(spacing: 12) {
            Form {
                TextField("云端地址 host:port", text: $server)
                    .textInputAutocapitalization(.never).autocorrectionDisabled()
                TextField("Token", text: $token)
                    .textInputAutocapitalization(.never).autocorrectionDisabled()
                Button("连接") {
                    RelayConnection.shared.connect(server: server.trimmingCharacters(in: .whitespaces), token: token.trimmingCharacters(in: .whitespaces))
                }
            }
        }
    }

    private var statusView: some View {
        List {
            LabeledContent("信号", value: "\(r.status.signal)/31")
            LabeledContent("网络", value: r.status.net)
            LabeledContent("运营商", value: r.status.operatorName)
            LabeledContent("本机号", value: r.status.number)
            LabeledContent("数据 IP", value: r.ip)
            Button("刷新状态") { r.refreshStatus() }
        }
    }

    private var smsView: some View {
        Group {
            if let from = openThread {
                List {
                    Button("‹ 返回会话列表") { openThread = nil; r.refreshThreads() }
                        .buttonStyle(.borderless)
                    ForEach(r.sms) { it in
                        VStack(alignment: .leading, spacing: 2) {
                            Text(it.text).font(.subheadline)
                            Text(it.time).font(.caption2).foregroundStyle(.secondary)
                        }
                    }
                    Section("回复") {
                        TextField("内容", text: $smsText, axis: .vertical)
                        Button("发送") { r.sendSms(to: from, text: smsText); smsText = "" }
                            .disabled(smsText.isEmpty)
                    }
                }
            } else {
                List {
                    Button("刷新会话") { r.refreshThreads() }
                    ForEach(r.threads) { t in
                        Button {
                            openThread = t.from
                            r.openThread(t.from)
                        } label: {
                            VStack(alignment: .leading, spacing: 2) {
                                HStack {
                                    Text(t.from).foregroundColor(.blue).font(.subheadline)
                                    if t.unread { Text("●").font(.caption2).foregroundColor(.orange) }
                                    Spacer()
                                    Text("\(t.count) 条").font(.caption2).foregroundStyle(.secondary)
                                }
                                Text(t.last).font(.footnote).lineLimit(1)
                                Text(t.time).font(.caption2).foregroundStyle(.secondary)
                            }
                        }.buttonStyle(.borderless)
                    }
                }
            }
        }
    }

    private var callView: some View {
        List {
            Section("拨号") {
                TextField("号码", text: $callNum)
                    .keyboardType(.phonePad)
                Button("拨号") { r.dial(callNum) }.disabled(callNum.isEmpty)
            }
            Section("当前") {
                Text(callLabel).foregroundStyle(r.callState == "incoming" ? .orange : .primary)
                if r.callState == "incoming" {
                    Button("接听") { r.answer() }.buttonStyle(.borderedProminent)
                }
                if r.callState != "ended" && !r.callState.isEmpty {
                    Button("挂断", role: .destructive) { r.hangup() }
                }
                Text(r.voiceCap ? "语音通道可用" : "本模块未配置语音桥，仅信令")
                    .font(.caption).foregroundStyle(.secondary)
            }
            Section("呼叫记录") {
                Button("刷新记录") { r.refreshCallLog() }
                ForEach(r.callLog) { it in
                    HStack {
                        VStack(alignment: .leading, spacing: 1) {
                            Text(it.number).font(.subheadline)
                            Text("\(it.direction == "in" ? "来电" : "呼出") · \(it.start.prefix(16).replacingOccurrences(of: "T", with: " "))")
                                .font(.caption2).foregroundStyle(.secondary)
                        }
                        Spacer()
                        Text("\(it.duration)s").font(.caption).foregroundStyle(.secondary)
                    }
                    .contentShape(Rectangle())
                    .onTapGesture { callNum = it.number }
                }
            }
        }
    }

    private var callLabel: String {
        let names = ["dialing": "拨号中", "ringing": "对方振铃", "incoming": "来电", "active": "通话中", "ended": "已挂断"]
        let base = names[r.callState] ?? r.callState
        return r.callNumber.isEmpty ? base : base + " · " + r.callNumber
    }
}
