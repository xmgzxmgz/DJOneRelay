# DJOneRelay Android 客户端

Kotlin + Jetpack Compose，遵循 `docs/CLIENT-PROTOCOL.md`（原生 TCP，
首行 `CLIENT <token>`，控制面 JSON 行，7580 裸 PCM 通话）。

## 构建

```bash
# 需要 Android Studio（Ladybug+）或命令行 SDK
cd clients/android
./gradlew :app:assembleDebug
# 产物: app/build/outputs/apk/debug/app-debug.apk
```

## 权限

- `INTERNET`：连接云端
- `RECORD_AUDIO`：通话上行（运行时申请）

## 结构

| 文件 | 职责 |
|---|---|
| `RelayClient.kt` | TCP 连接、Token 认证、JSON 协议、状态流、音频通道 |
| `AudioBridge.kt` | AudioTrack 播下行 / AudioRecord 采上行（8k/16bit/mono，20ms 帧） |
| `MainActivity.kt` | Compose UI：设置/状态/短信/通话四页 |

## 已知限制（v0.1）

- 通话音频依赖模块侧语音桥（`agent` 的 `--pcm` 设备）；无语音桥时仅信令。
- 车载场景建议加前台 Service 保活（TODO）。
- TCP 明文传输，建议云端前置 TLS 并让客户端走 stunnel/NGINX 443 转发。
