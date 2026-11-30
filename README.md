# DJOneRelay

面向**大疆一代 4G 模组**（DJOneHub 生态硬件，EG25-G/QDC507 同源）的云端中继：
把模组放在异地（充电宝/车载 USB 供电，只有 4G 网络），你在任何地方通过云端
中转查看状态、收发短信、接打电话。

定位：DJOneHub / VoHive / HiDeck 等本地管理工具负责"模组插在电脑上"的场景，
本项目补上"模组在千里之外"的场景——反向隧道 + 云端按 Token 路由，模组侧
控制面实现与这些工具可以互替。

![DJOneRelay 架构](docs/architecture.svg)

## 界面预览

| 网页刷机（/flash/） | 控制台 · 会话列表（/app/） |
|---|---|
| ![网页一键刷机](docs/screenshots/ui-flash.png) | ![控制台·会话](docs/screenshots/ui-console-sms.png) |

| 会话详情（验证码可点击复制） | 通话页（记录 + 录音回放 + DTMF） |
|---|---|
| ![会话详情](docs/screenshots/ui-console-thread.png) | ![通话页](docs/screenshots/ui-console-call.png) |

| 工具页（SOCKS5 代理 / USSD / 联系人 / eSIM） | 设备详情 |
|---|---|
| ![工具页](docs/screenshots/ui-console-proxy.png) | ![设备页](docs/screenshots/ui-console-status.png) |

由三部分组成，均可自行部署，无第三方服务依赖：

| 组件 | 运行位置 | 说明 |
|---|---|---|
| `djonrelay-server` | 公网 VPS | 接收模组反向隧道，按 Token 把客户端连接路由到对应模组；提供 Token 管理 API 与静态页面 |
| `djonrelay-device` | 4G 模组 | 反向隧道客户端，把模组本地端口经云端接出（ARM32 静态编译） |
| `djonrelay-agent` | 4G 模组 | 控制面服务：AT 串口驱动，实现短信/通话/状态协议，可选 PCM 语音转发 |

客户端：Web 控制台（浏览器）、Android（Kotlin/Compose）、iOS（SwiftUI），
共用 `docs/CLIENT-PROTOCOL.md` 定义的控制协议。网页直刷（`web/`）在浏览器内
实现 ADB 协议（WebUSB），无需安装 adb。

### 功能亮点（对标 CellDock / VoHive 等）

- **消息**：会话聚合、验证码自动提取与点击复制、新短信实时推送
- **通话**：拨号/接听/挂断、通话记录持久化（方向+时长）、**通话录音**（上下行
  WAV，模组侧落盘，网页播放）、通话中 DTMF 分机按键
- **短信转发**：Bark / Telegram Bot / 飞书 / 企业微信 / 自定义 webhook
- **SOCKS5 蜂窝代理**（:7590）：把模组流量出口暴露给任何地方的程序——
  浏览器/脚本把代理指向 `云端IP:7590`（用户名=Token）即可远程使用 SIM 流量
- **USSD**：余额/流量快捷查询
- **SIM 电话本**：读取/新增/删除
- **eSIM**：Profile 列表/启用/删除（lpac）
- **模组运维**：AT 控制台、一键伪装 EC25、呼叫记录、数据 IP/小区信息

> ⚠️ 用途边界：仅用于管理自己名下实名的 SIM 卡与设备。禁止用于代收他人
> 验证码、批量卡池或违反当地法律/运营商条款的用途。

## 架构

```
┌────────────────── 模组侧（异地，4G CGNAT 后）──────────────────┐
│  djonrelay-agent ── 127.0.0.1:7575(控制) / 7580(PCM 音频)     │
│        ▲                                                       │
│  djonrelay-device ── 主动外连 ──► 云端 :19000（反向隧道）     │
└─────────────────────────────────────────────────────────────────┘
                                   │
                        云端 djonrelay-server
                        - Token 路由（客户端 → 模组）
                        - Token 管理 API（/api/token）
                        - 静态托管 /flash（网页直刷）、/app（控制台）
                                   │
┌────────────────── 客户端侧（任意网络）─────────────────────────┐
│  浏览器 /app/  │  Android App  │  iOS App                      │
│  均以 Token 连接云端业务端口，首行 CLIENT <token> 后透明转发    │
└─────────────────────────────────────────────────────────────────┘
```

模组在运营商 CGNAT 之后没有公网地址，所以由模组侧**主动外连**云端建立隧道，
云端再按 Token 把客户端连接接进来——这就是"不用端口映射也能远程访问"的原理。

## 快速开始

### 编译

```bash
# 云端
go build -o djonrelay-server ./cmd/serverd

# 模组侧（ARM32 静态）
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 \
  go build -trimpath -ldflags='-s -w' -o payload/djonrelay-device ./cmd/djonrelay-device
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 \
  go build -trimpath -ldflags='-s -w' -o payload/djonrelay-agent ./cmd/djonrelay-agent

# 载荷校验清单（网页直刷用）
go run ./cmd/mkmanifest payload
```

### 部署云端

```bash
./djonrelay-server \
  -listen :19000 \
  -ports 7575,7580 \
  -http :8443 \
  -tokens tokens.json
# TLS：-cert fullchain.pem -key privkey.pem
# 防火墙放行 19000 / 7575 / 7580 / 8443
```

### 刷入模组

1. 编译好的 `payload/` 目录放到云端服务运行目录（server 会托管它）。
2. 模组用数据线连电脑，Chrome/Edge 打开 `https://<云端>:8443/flash/`。
3. 若本机装有 adb，先 `adb kill-server`（adb 会独占 USB 接口）。
4. 页面里连接设备 → 填设备号（IMEI/序列号）→ 开始刷机（约 1~3 分钟）。
5. 刷完页面显示 Token；模组通电后约 1 分钟上线，"Token 回查"可随时查询。

刷机内容：向模组 `/data/djonrelay/` 推入两个静态二进制与脚本，写
`/etc/init.d/djonrelay` 自启（remount rw → 写入 → remount ro），不改动
基带固件，删除 `/data/djonrelay` 与 init 脚本即可完全卸载。

### 使用

- **Web 控制台**：`https://<云端>:8443/app/`，填 Token 连接。
  状态 / 短信收发 / 通话信令 / 音频（WebAudio）。
- **Android**：`clients/android/` Android Studio 构建安装。
- **iOS**：`clients/ios/` 按 README 在 Xcode 导入源码构建。
- **裸 TCP 调试**：连接云端业务端口，首行发 `CLIENT <token>\n`，之后为
  到模组本地端口的透明字节流。

```bash
{ printf 'CLIENT <token>\n'; cat; } | nc <云端> 7575
```

## 配置

模组侧 `/data/djonrelay/`（均为一行式文本文件，网页直刷自动写入）：

| 文件 | 内容 | 默认 |
|---|---|---|
| `token` | 本模组 Token | 刷机时写入 |
| `server` | 云端地址 host:port | 刷机时写入 |
| `ports` | 暴露的本地端口 | `7575,7580` |
| `portmap` | 可选，云端端口=本地端口映射 | 无 |
| `agent.at` | AT 串口设备路径 | 空则用 `-at` 参数 |

模组侧数据分区很小（约十几 MB）、内存有限（约 43MB）：载荷直推最终路径
不留副本、`GOMEMLIMIT` 限流、日志超 512KB 就地截断、进程退出 5 秒自愈。

## 协议文档

- 隧道与转发：`docs/PROTOCOL.md`（OPEN/DATA/CLOSE 帧，明文 TCP，生产建议前置 TLS）
- 客户端↔模组：`docs/CLIENT-PROTOCOL.md`（7575 JSON 行控制面；7580 裸 PCM
  8kHz/16bit/单声道/20ms 帧）

## 兼容性

- 按 EG25-G / QDC507（大疆图传一代同源硬件）设计适配；其它高通 AT 模组
  理论可用，AT 时序差异集中在 `cmd/djonrelay-agent/modem.go`。
- 刷机要求模组处于带 ADB 的 USB 模式；通话音频依赖模组侧语音桥（agent
  的 `--pcm <设备>` 参数），未接语音桥时客户端只提供通话信令。

## 当前状态

- `go build` / `go vet` 通过；ARM32 交叉编译产出静态 ELF（device 2.1MB / agent 2.7MB）。
- 本机端到端验证通过：隧道转发、Token 路由、控制面协议（fake modem 联调模式，
  环境变量 `DJONRELAY_AGENT_FAKE=1`）、WebSocket 网关。
- **真机刷机与真实 AT 尚未实测**；AT 实现按标准 Quectel 语义编写，实测问题
  欢迎提 issue / PR。
- Android / iOS 客户端源码就绪，未做真机构建验证。

## License

MIT（附加使用条款见 [LICENSE](LICENSE)）。

## 致谢

模组玩法生态来自社区：MacCellular、VoHive、DJOneHub 及各家衍生项目。
本项目参考其公开架构思路，代码为独立实现。
