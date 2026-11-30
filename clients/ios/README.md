# ModemRelay iOS 客户端

SwiftUI + Network.framework，遵循 `docs/CLIENT-PROTOCOL.md`（原生 TCP，
首行 `CLIENT <token>`，控制面 JSON 行，7580 裸 PCM 通话）。

## 构建（Xcode 手动导入，~2 分钟）

1. Xcode → File → New → Project → **iOS App**
   - Product Name: `ModemRelay`；Interface: **SwiftUI**；Language: Swift
   - 勾掉 Core Data / Tests
2. 删除模板生成的 `ContentView.swift` 与 `ModemRelayApp.swift`
3. 把本目录 `ModemRelay/` 下 4 个 `.swift` 拖进工程（勾 Copy items）
4. Signing & Capabilities：
   - Team 选你的账号
   - **Info.plist 需要 NSMicrophoneUsageDescription**（麦克风，通话用）：
     Build Settings → Info.plist Values → 新增
     `Privacy - Microphone Usage Description` = "通话音频需要使用麦克风"
5. ⌘B 构建，真机/模拟器运行

## 文件

| 文件 | 职责 |
|---|---|
| `ModemRelayApp.swift` | App 入口 |
| `ContentView.swift` | 主界面（设置/状态/短信/通话） |
| `RelayConnection.swift` | NWConnection TCP、Token 认证、JSON 协议、音频通道 |
| `CallAudio.swift` | AVAudioEngine 麦克风上行（tap→PCM16）/ AVAudioPlayerNode 播下行 |

## 已知限制（v0.1）

- 通话音频依赖模块侧语音桥（agent `--pcm`）；无语音桥时仅信令。
- 后台保活需要 Background Modes（audio）权限，正式发布再加。
- ATS：连接自建 http/ws 云端时需在 Info.plist 加 `NSAllowsLocalNetworking`
  或对应域名例外；建议云端配 TLS 后直接用 https 域名。
