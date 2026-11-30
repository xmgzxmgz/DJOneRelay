# SIMRelay

开源的「USB 4G 模块 ↔ 云端中转」全套自建方案：给处于运营商 CGNAT 后面
（只有 4G、没有公网 IP）的 4G 模块，提供**反向隧道 + 云端按 Token 路由 +
浏览器网页直刷**的完整能力。相当于把某闭源"云端版"同类产品的架构，
用干净的原创实现开源出来。

> ⚠️ **用途声明**：本项目仅用于管理**你自己名下实名**的 SIM 卡与设备。
> 禁止用于代收他人验证码、批量卡池、或任何违反当地法律 / 运营商条款的用途。

## 架构

```
┌─────────────────────── 模块侧（4G，CGNAT 后）───────────────────────┐
│  业务服务（如 DJOneHub 等开源工具的 7575 控制面 / 7580 PCM 音频）    │
│            ▲                                                        │
│            │ 本机 127.0.0.1                                         │
│  simrelay-device ──── 主动外连 ────► 云端 :19000（反向隧道）        │
└─────────────────────────────────────────────────────────────────────┘
                                        │
                              云端 serverd（一台有公网 IP 的 VPS）
                              - 按 Token 把客户端连接路由到对应模块
                              - Token 管理 API（/api/token 等）
                              - 托管 /payload（载荷）与 /flash（网页直刷）
                                        │
┌───────────────────────── 客户端侧（任意网络）───────────────────────┐
│  手机 App / 脚本 ── 连云端 :7575/:7580，首行发 CLIENT <token>       │
│  浏览器 ── /flash/ 网页直刷：WebUSB 内实现 ADB 协议，推送载荷       │
└─────────────────────────────────────────────────────────────────────┘
```

三个组件：

| 组件 | 位置 | 语言 | 说明 |
|---|---|---|---|
| `serverd` | 云 VPS | Go | 隧道服务 + Token API + 静态托管 |
| `simrelay-device` | 4G 模块 | Go (ARM32) | 反向隧道客户端，静态编译 ~2MB |
| `web/` | 云 VPS | 原生 JS | 浏览器内实现 ADB（WebUSB），网页直刷 |

## 快速开始

### 1. 编译

```bash
# 云端服务端
go build -o serverd ./cmd/serverd

# 模块端（EG25-G / QDC507 等 ARM32 模块）
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 \
  go build -trimpath -ldflags='-s -w' -o payload/simrelay-device ./cmd/simrelay-device

# 生成载荷清单（网页直刷按它逐文件校验 sha256）
go run ./cmd/mkmanifest payload
```

### 2. 部署云端

```bash
./serverd \
  -listen :19000 \        # 模块反向隧道
  -ports 7575,7580 \      # 对外业务端口（对应模块本地端口）
  -http :8443 \           # API + 网页
  -tokens tokens.json \
  -payload-dir payload \
  -web-dir web
# 生产环境建议配 TLS：
#   -cert fullchain.pem -key privkey.pem
```

### 3. 网页直刷（Chrome / Edge 打开 `https://你的服务器:8443/flash/`）

1. 点「连接设备」→ 浏览器弹窗选择模块（WebUSB）
2. 填设备号（IMEI / 序列号，连接成功会自动带出）→ 点「开始刷机」
   - 页面向 `/api/token` 预注册设备、取回 Token
   - 逐文件下载载荷、校验 sha256、经 ADB sync 推入模块最终路径
   - 写入 token / server 配置，运行 `install.sh` 装开机自启
3. 刷完显示 Token，重启模块即自动上线；忘了 Token 随时在页面「回查」

### 4. 客户端接入

任何 TCP 客户端，连云端业务端口，**首行**发送：

```
CLIENT <token>\n
```

服务端回 `OK\n` 之后即为到模块本地端口的**透明字节流**：

```bash
{ printf 'CLIENT <token>\n'; cat; } | nc cloud.example.com 7575
```

手机 App 侧同理（先发一行 CLIENT 再收发业务数据）。

## 模块侧文件布局

```
/data/simrelay/
  simrelay-device   # 隧道客户端（Go 静态二进制）
  run.sh            # 守护循环（退出 5s 拉起，OOM 自愈，日志 512KB 就地截断）
  token             # 本机 Token（0600）
  server            # 云端地址 host:port（一行）
  ports             # 暴露的本地端口（默认 7575,7580）
  portmap           # 可选：云端端口=本地端口 映射（每行一条）
  kernel/           # 可选：需加载的内核模块（运营方自备，本仓库不内置闭源 .ko）
  voice-runtime/    # 可选：语音运行时（同上）
  log/              # device.log / install.log
/etc/init.d/simrelay + /etc/rc5.d/S99zz_simrelay   # 开机自启（setsid 脱离会话）
```

## 协议（详见 docs/PROTOCOL.md）

- **模块 → 云端**：`DEVICE <token>` 认证后，云端下发 `OPEN <id> <port>`、
  双向 `DATA <id> <len>\n + 原始字节`、`CLOSE <id>`；`PING/PONG` 保活。
- **客户端 → 云端**：首行 `CLIENT <token>`，之后透明转发。
- Token 与设备解耦存储（`tokens.json`），换服务端地址只改模块 `server` 文件一行。

## 已验证

- [x] `go build` + `go vet` 通过
- [x] ARM32 交叉编译产出静态 ELF（约 1.9MB）
- [x] 本机端到端：serverd + simrelay-device + 模拟业务服务，
      客户端经云端按 Token 路由转发，双向数据正确，错误 Token 被拒
- [ ] 真机（QDC507 / EG25-G）刷机验证 —— 需要 USB 硬件，欢迎 PR 补充实测记录

## 与闭源"云端版"的差异

| | 闭源云端版 | SIMRelay |
|---|---|---|
| 服务端 | 闭源 | Go 开源，自部署 |
| 模块端 agent | 闭源二进制（7.6MB） | 开源 Go（~2MB，含 source map） |
| 网页直刷 | JS 混淆 | 原生可读 JS，零依赖 |
| 业务能力（短信/语音桥） | 内置闭源 .ko | **不内置**，由你自己选择开源方案提供 |
| Token 管理 | 平台黑盒 | tokens.json 明文自管 |

## License

MIT，见 [LICENSE](LICENSE)。贡献前请阅读 `docs/PROTOCOL.md` 保持协议兼容。
