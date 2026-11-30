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
                    }
                }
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
            Button("刷新状态") { r.refreshStatus() }
        }
    }

    private var smsView: some View {
        List {
            Section("发送") {
                TextField("收件人", text: $smsTo)
                TextField("内容", text: $smsText, axis: .vertical)
                Button("发送") {
                    r.sendSms(to: smsTo, text: smsText)
                    smsText = ""
                }.disabled(smsTo.isEmpty || smsText.isEmpty)
            }
            Section("收件箱") {
                Button("刷新列表") { r.refreshSms() }
                ForEach(r.sms) { it in
                    VStack(alignment: .leading, spacing: 2) {
                        HStack {
                            Text(it.from).foregroundColor(.blue).font(.subheadline)
                            if it.unread { Text("●").font(.caption2).foregroundColor(.orange) }
                            Spacer()
                            Text(it.time).font(.caption2).foregroundStyle(.secondary)
                            Button(role: .destructive) { r.delSms(it.id) } label: {
                                Text("删").font(.caption2)
                            }.buttonStyle(.borderless)
                        }
                        Text(it.text).font(.subheadline)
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
        }
    }

    private var callLabel: String {
        let names = ["dialing": "拨号中", "ringing": "对方振铃", "incoming": "来电", "active": "通话中", "ended": "已挂断"]
        let base = names[r.callState] ?? r.callState
        return r.callNumber.isEmpty ? base : base + " · " + r.callNumber
    }
}
