# DJOneRelay 客户端协议 v1

本文定义**手机/网页客户端 ↔ 模块**之间的开放协议。客户端经云端中转
（见 `PROTOCOL.md`）访问模块的两个本地端口，本协议即这两个端口上承载的内容。
所有客户端实现（Web / Android / iOS）都遵循本协议，任何模块侧服务只要
实现它即可被全部官方客户端使用。

## 1. 端口与传输

| 端口 | 内容 | 帧格式 |
|---|---|---|
| 7575 | 控制面（信令） | UTF-8 JSON，**每行一个对象**（`\n` 分隔） |
| 7580 | 语音（可选） | 裸 PCM：8000 Hz / 16-bit / 单声道 / 小端，20ms 一帧（320 字节） |

连接链路：`客户端 → 云端:7575 → [隧道] → 模块 127.0.0.1:7575`。
云端侧客户端首行发 `CLIENT <token>`（原生 TCP）或直连 WS 网关
（`/ws/7575?token=...`，见下）后即进入本协议。

## 2. 控制面（7575，JSON 行）

### 2.1 客户端 → 模块（请求）

```json
{"op":"hello"}                              // 建立后先发
{"op":"status"}                             // 查询状态
{"op":"sms.send","to":"+8613800138000","text":"你好"}
{"op":"sms.list","start":0,"count":20}      // start 从 0 计
{"op":"sms.read","id":3}                    // 标记已读并取回
{"op":"sms.del","id":3}
{"op":"call.dial","number":"10086"}         // 呼出
{"op":"call.answer"}                        // 接听来电
{"op":"call.hangup"}                        // 挂断（呼出/来电/通话中均可用）
{"op":"call.dtmf","digit":"5"}              // 通话中发 DTMF
{"op":"at.cmd","cmd":"AT+CSQ"}              // AT 透传（工具页控制台）
{"op":"modem.disguise","confirm":true}      // 永久伪装 EC25（需 confirm，模组重启）
{"op":"sim.list"}                           // eSIM Profile 列表（模块需有 lpac）
{"op":"sim.enable","iccid":"8986..."}       // 启用 Profile
{"op":"sim.delete","iccid":"8986..."}       // 删除 Profile（不可逆）
{"op":"sms.threads"}                        // 会话聚合（按号码分组，含未读/条数）
{"op":"sms.thread","from":"+86..."}         // 取单个会话全部消息
{"op":"contact.list"}                       // SIM 电话本（AT+CPBR）
{"op":"call.log"}                           // 呼叫记录（模组侧持久化，200 条滚动）
{"op":"device.net"}                         // 数据 IP + 蜂窝小区信息
{"op":"forward.get"} / {"op":"forward.set","url":"https://api.day.app/KEY"}  // 短信转发配置（多通道）
{"op":"ussd.send","code":"*100#"}           // USSD（响应经 ussd.out）
{"op":"contact.add","name":"...","number":"..."} / {"op":"contact.del","index":3}  // SIM 电话本写/删
{"op":"rec.list"} / {"op":"rec.data","name":"..."} / {"op":"rec.del","name":"..."} // 通话录音（WAV）
{"op":"proxy.info"}                         // SOCKS5 蜂窝代理状态
```

### 2.2 模块 → 客户端（响应与事件）

对每个请求回一条同 `op` 的响应；异步事件用 `ev`。约定：
**请求-响应必须回执**，事件随时可来，客户端必须都能处理。

```json
{"ev":"hello","proto":1,"agent":"djonrelay-agent/0.1","voice":true}
{"ev":"status","signal":23,"net":"LTE","operator":"CMCC","sim":1,"number":"+8613800138000"}
{"ev":"sms.sent","ok":true,"to":"+8613800138000}
{"ev":"sms.sent","ok":false,"err":"CMS ERROR: 500"}
{"ev":"sms.list","total":2,"items":[{"id":1,"from":"+86...","text":"...","time":"26/11/30,09:00:00+32","unread":false}]}
{"ev":"sms.read","ok":true,"id":3,"from":"...","text":"..."}
{"ev":"sms.del","ok":true}
{"ev":"call.state","state":"dialing|ringing|incoming|active|ended","number":"+86..."}
{"ev":"sms.recv","from":"+86...","text":"...","time":"..."}     // 异步：新短信
{"ev":"error","what":"..."}
{"ev":"at.out","cmd":"...","ok":true,"text":"+CSQ: 23,99"}       // AT 回显
{"ev":"disguise","ok":true,"msg":"已写入 EC25 身份，模块重启中"}
{"ev":"sim.list","items":[{"iccid":"...","nickname":"...","state":"enabled"}]}
{"ev":"sim.done","ok":true,"msg":"..."}
{"ev":"sms.threads","items":[{"from":"+86...","last":"...","time":"...","count":2,"unread":true}]}
{"ev":"sms.thread","from":"+86...","items":[...]}
{"ev":"contact.list","items":[{"name":"...","number":"+86..."}]}
{"ev":"call.log","items":[{"number":"+86...","direction":"out|in","start":"...","duration":42}]}
{"ev":"device.net","ip":"+CGPADDR: 1,\"10.0.0.1\"","cell":"+QENG: ..."}
{"ev":"forward.cfg","url":"..."} / {"ev":"forward.saved","ok":true}
{"ev":"ussd.out","code":"*100#","text":"余额：..."}
{"ev":"contact.saved","ok":true,"msg":"..."}
{"ev":"rec.list","items":[{"name":"...","size":19288,"dur":1,"time":"..."}]}
{"ev":"rec.data","name":"..._down.wav","b64":"..."}   // WAV，base64
{"ev":"proxy.info","on":true,"port":7590,"conns":0}
```

## 8. SOCKS5 蜂窝代理（7590）

把模组的蜂窝出口暴露为标准 SOCKS5：客户端连云端 7590，**用户名填 Token**
（密码任意），云端校验后透传给模组侧代理。也兼容脚本模式：先发一行
`CLIENT <token>` 再走标准 SOCKS5 握手。无认证客户端无法使用（无法携带
Token，设计上拒绝）。

`call.state` 状态机：`incoming`（来电）→ `active`（`call.answer`）→ `ended`；
呼出 `dialing` → `ringing`（对端振铃）→ `active`/`ended`。

## 3. 语音（7580，裸 PCM）

- 双方连上后即持续互发 320 字节/20ms 的 PCM 帧；上行=客户端麦克风，
  下行=对端声音。无 RTP 头（TCP 保序，丢包不适用；延迟抖动靠客户端 jitter buffer）。
- 模块 `voice:false` 时（无语音桥/无 pcm 设备），7580 无数据，客户端只做信令。

## 4. WebSocket 网关（浏览器专用）

serverd 内置两个 WS 端点，供浏览器使用（浏览器无法连裸 TCP）：

- `wss://云端/ws/7575?token=<token>` — 控制面。**每条 WS text 消息 = 一行 JSON**
  （网关自动补 `\n` / 按行切分）。
- `wss://云端/ws/7580?token=<token>` — 语音。**WS binary 消息 = 原样 PCM 字节**。

## 5. 客户端实现清单（官方）

| 端 | 位置 | 传输 |
|---|---|---|
| Web | `web/console/` | WebSocket 网关 |
| Android | `clients/android/` | 原生 TCP（`CLIENT <token>` 首行） |
| iOS | `clients/ios/` | Network.framework TCP（同上） |

## 6. v2 扩展说明（CellDock 式客户端能力）

- **会话聚合**在模组侧完成（agent 对 CMGL 结果分组），客户端无需缓存全量短信。
- **呼叫记录**由 agent 持久化（`/data/djonrelay/callhistory.json`，200 条滚动），
  重启不丢；方向与时长由 agent 状态机推算。
- **短信转发**：agent 收到新短信后异步推送（Bark 走 GET path，其它 URL 走
  POST JSON `{from, text}`），不阻塞信令。

## 7. 设计约束（模块侧，写实现前必读）

- 模块内存仅 ~43MB：agent 必须 `GOMEMLIMIT` 限流、禁止全量缓存短信历史。
- 客户端可能随时断开：所有会话状态以模块为准，重连后重新 `hello`/`status`。
- 短信中文用 UCS2 传输（AT 层历史原因），协议里 `text` 一律为 UTF-8 字符串，
  编解码由模块侧 agent 负责。
