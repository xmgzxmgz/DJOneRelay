// djonrelay-agent 主程序：7575 控制面 + 7580 语音 PCM
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"log"
	"net"
	nethttp "net/http"
	url2 "net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// modem 全局实例（fake 或真机 AT）
var modem Modem

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func capLog(p string) {
	if st, err := os.Stat(p); err == nil && st.Size() > logMaxBytes {
		_ = os.Truncate(p, 0)
	}
}

func init() {
	base := envOr("DJONRELAY_HOME", "/data/djonrelay")
	_ = os.MkdirAll(base+"/log", 0o755)
	if f, err := os.OpenFile(base+"/log/agent.log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(f)
		capLog(base + "/log/agent.log")
	}
}

func main() {
	atDev := flag.String("at", "", "AT 串口设备（空则读 $DJONRELAY_HOME/agent.at 或走 fake）")
	atBaud := flag.Int("baud", 115200, "AT 串口波特率")
	ctrl := flag.String("ctrl", "127.0.0.1:7575", "控制面监听")
	audio := flag.String("audio", "127.0.0.1:7580", "语音 PCM 监听")
	socks := flag.String("socks", "", "SOCKS5 蜂窝代理监听（空则关闭）")
	pcmDev := flag.String("pcm", "", "PCM 设备（如 /dev/pcm_bridge，空则无音频转发）")
	flag.Parse()

	if *atDev == "" {
		*atDev = envOr("DJONRELAY_HOME", "/data/djonrelay") + "/agent.at"
	}
	switch {
	case os.Getenv("DJONRELAY_AGENT_FAKE") == "1":
		log.Printf("使用 fake modem（联调模式）")
		modem = NewFakeModem()
	default:
		if b, err := os.ReadFile(*atDev); err == nil && len(b) > 0 {
			line := strings2Trim(string(b))
			if line != "" {
				*atDev = line
			}
		}
		m, err := NewSerialModem(*atDev, *atBaud)
		if err != nil {
			log.Fatalf("打不开 AT 串口 %s: %v", *atDev, err)
		}
		modem = m
	}
	defer modem.Close()

	go serveCtrl(*ctrl, modem)
	if *pcmDev != "" || modem.Voice() {
		go serveAudio(*audio, *pcmDev)
	}
	if *socks != "" {
		if _, p, err := net.SplitHostPort(*socks); err == nil {
			socksPort, _ = strconv.Atoi(p)
			socksOn = true
		}
		go serveSocks(*socks)
	}
	select {} // 常驻
}

func strings2Trim(s string) string {
	// 独立小函数避免与 strings 包混淆；仅去首尾空白与注释行
	out := ""
	for _, ln := range splitLines(s) {
		ln = trimSpace(ln)
		if ln == "" || ln[0] == '#' {
			continue
		}
		out = ln
		break
	}
	return out
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func trimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\r') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t' || s[len(s)-1] == '\r' || s[len(s)-1] == '\n') {
		s = s[:len(s)-1]
	}
	return s
}

// ---------------------------------------------------------------------------
// 控制面：JSON 行协议
// ---------------------------------------------------------------------------

type connCtx struct {
	modem Modem
	w     *jsonWriter
	c     net.Conn
}

type jsonWriter struct {
	mu sync.Mutex
	c  net.Conn
}

func (w *jsonWriter) send(v map[string]any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.c.Write(append(b, '\n'))
}

func serveCtrl(addr string, modem Modem) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("控制面监听失败: %v", err)
		return
	}
	log.Printf("控制面监听 %s", addr)
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go handleCtrl(modem, c)
	}
}

func handleCtrl(modem Modem, c net.Conn) {
	defer c.Close()
	ctx := &connCtx{modem: modem, w: &jsonWriter{c: c}, c: c}

	// 异步事件分发 + 通话记录/短信转发钩子
	done := make(chan struct{})
	defer close(done)
	var curCall struct {
		number, dir string
		start       time.Time
	}
	go func() {
		for {
			select {
			case ev := <-modem.Events():
				switch ev.Kind {
				case "sms":
					ctx.w.send(map[string]any{"ev": "sms.recv", "from": ev.From, "text": ev.Text, "time": ev.Time})
					forwardSMSMulti(ev.From, ev.Text)
				case "call":
					ctx.w.send(map[string]any{"ev": "call.state", "state": ev.State, "number": ev.Number})
					switch ev.State {
					case "dialing":
						curCall.number, curCall.dir = ev.Number, "out"
						curCall.start = time.Now()
					case "incoming":
						curCall.number, curCall.dir = ev.Number, "in"
						curCall.start = time.Now()
					case "active":
						gRec.Start(curCall.number)
					case "ended":
						gRec.Stop()
						if curCall.number != "" {
							dur := int(time.Since(curCall.start).Seconds())
							if dur < 0 || dur > 86400 {
								dur = 0
							}
							recordCall(callRecord{Number: curCall.number, Direction: curCall.dir,
								Start: curCall.start.UTC().Format(time.RFC3339), Duration: dur})
							curCall.number = ""
						}
					}
				}
			case <-done:
				return
			}
		}
	}()

	br := bufio.NewReaderSize(c, 4096)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		line = trimSpace(line)
		if line == "" {
			continue
		}
		var req map[string]any
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			log.Printf("JSON 解析失败: %q", line)
			ctx.w.send(map[string]any{"ev": "error", "what": "JSON 解析失败: " + line})
			continue
		}
		op, _ := req["op"].(string)
		switch op {
		case "hello":
			ctx.w.send(map[string]any{"ev": "hello", "proto": protoVersion, "agent": "djonrelay-agent/0.1", "voice": modem.Voice()})
		case "status":
			ctx.w.send(map[string]any{"ev": "status", "signal": modem.Signal(), "net": modem.Net(),
				"operator": modem.Operator(), "number": modem.Number()})
		case "sms.send":
			to, _ := req["to"].(string)
			text, _ := req["text"].(string)
			if to == "" || text == "" {
				ctx.w.send(map[string]any{"ev": "sms.sent", "ok": false, "err": "缺 to/text"})
				continue
			}
			if err := modem.SmsSend(to, text); err != nil {
				ctx.w.send(map[string]any{"ev": "sms.sent", "ok": false, "err": err.Error()})
			} else {
				ctx.w.send(map[string]any{"ev": "sms.sent", "ok": true, "to": to})
			}
		case "sms.list":
			start := intOf(req["start"])
			count := intOf(req["count"])
			if count <= 0 || count > 50 {
				count = 20
			}
			s, err := modem.Cmd(`AT+CMGL="ALL"`, 6*time.Second)
			items := []map[string]any{}
			if err == nil {
				all := parseCMGL(s)
				total := len(all)
				for i := start; i < total && len(items) < count; i++ {
					it := all[i]
					items = append(items, map[string]any{
						"id":     it.idx,
						"from":   decodeUCS2IfHex(it.from),
						"text":   decodeUCS2IfHex(it.text),
						"time":   it.time,
						"unread": true,
					})
				}
				ctx.w.send(map[string]any{"ev": "sms.list", "total": total, "items": items})
			} else {
				ctx.w.send(map[string]any{"ev": "error", "what": "读短信失败: " + err.Error()})
			}
		case "sms.del":
			id, _ := req["id"].(string)
			if id == "" {
				if v, ok := req["id"].(float64); ok {
					id = strconv.Itoa(int(v))
				}
			}
			_, err := modem.Cmd("AT+CMGD="+id, 3*time.Second)
			ctx.w.send(map[string]any{"ev": "sms.del", "ok": err == nil})
		case "sms.read":
			// 文本模式下 list 已带正文；此处仅标记已读回执
			ctx.w.send(map[string]any{"ev": "sms.read", "ok": true})
		case "call.dial":
			num, _ := req["number"].(string)
			if num == "" {
				ctx.w.send(map[string]any{"ev": "error", "what": "缺 number"})
				continue
			}
			if err := modem.Dial(num); err != nil {
				ctx.w.send(map[string]any{"ev": "call.state", "state": "ended", "number": num, "err": err.Error()})
			}
			// 后续状态经 Events 推送
		case "call.answer":
			if err := modem.Answer(); err != nil {
				ctx.w.send(map[string]any{"ev": "error", "what": "接听失败: " + err.Error()})
			}
		case "call.hangup":
			_ = modem.Hangup()
		case "call.dtmf":
			d, _ := req["digit"].(string)
			modem.Cmd("AT+VTS="+d, 2*time.Second)
		case "at.cmd":
			// AT 透传（工具页控制台用）。允许任意指令——面板本身就是调试口。
			cmd, _ := req["cmd"].(string)
			if cmd == "" {
				ctx.w.send(map[string]any{"ev": "at.out", "ok": false, "err": "缺 cmd"})
				continue
			}
			out, err := modem.Cmd(cmd, 6*time.Second)
			resp := map[string]any{"ev": "at.out", "cmd": cmd, "text": out}
			if err != nil {
				resp["ok"] = false
				resp["err"] = err.Error()
			} else {
				resp["ok"] = true
			}
			ctx.w.send(resp)
		case "sms.threads":
			// 会话聚合：按号码分组，返回最近消息 + 条数 + 未读标记
			s, err := modem.Cmd(`AT+CMGL="ALL"`, 6*time.Second)
			if err != nil {
				ctx.w.send(map[string]any{"ev": "error", "what": "读短信失败: " + err.Error()})
				continue
			}
			all := parseCMGL(s)
			type th struct {
				from, last, lastTime string
				count, unread        int
				lastIdx              int
			}
			byFrom := map[string]*th{}
			var order []string
			for i := len(all) - 1; i >= 0; i-- { // 从新到旧
				it := all[i]
				key := decodeUCS2IfHex(it.from)
				t, ok := byFrom[key]
				if !ok {
					t = &th{from: key, lastIdx: i}
					byFrom[key] = t
					order = append(order, key)
				}
				t.count++
				t.unread++
				if t.last == "" {
					t.last = decodeUCS2IfHex(it.text)
					t.lastTime = it.time
				}
			}
			items := []map[string]any{}
			for _, k := range order {
				t := byFrom[k]
				items = append(items, map[string]any{
					"from": k, "last": t.last, "time": t.lastTime,
					"count": t.count, "unread": t.unread > 0,
				})
			}
			ctx.w.send(map[string]any{"ev": "sms.threads", "items": items})
		case "sms.thread":
			from, _ := req["from"].(string)
			s, err := modem.Cmd(`AT+CMGL="ALL"`, 6*time.Second)
			if err != nil {
				ctx.w.send(map[string]any{"ev": "error", "what": "读短信失败: " + err.Error()})
				continue
			}
			items := []map[string]any{}
			for _, it := range parseCMGL(s) {
				if decodeUCS2IfHex(it.from) != from {
					continue
				}
				items = append(items, map[string]any{
					"id": it.idx, "from": from, "text": decodeUCS2IfHex(it.text),
					"time": it.time, "unread": true,
				})
			}
			ctx.w.send(map[string]any{"ev": "sms.thread", "from": from, "items": items})
		case "contact.list":
			out, err := modem.Cmd("AT+CPBR=1,50", 6*time.Second)
			contacts := []map[string]any{}
			if err == nil {
				for _, line := range strings.Split(out, "\n") {
					line = strings.TrimSpace(line)
					if !strings.HasPrefix(line, "+CPBR:") {
						continue
					}
					body := strings.TrimPrefix(line, "+CPBR:")
					f := splitQuotedCSV(body)
					if len(f) >= 4 {
						idx, _ := strconv.Atoi(strings.TrimSpace(f[0]))
						contacts = append(contacts, map[string]any{
							"index": idx, "name": decodeUCS2IfHex(f[3]), "number": f[1],
						})
					}
				}
			}
			ctx.w.send(map[string]any{"ev": "contact.list", "items": contacts, "ok": err == nil})
		case "call.log":
			ctx.w.send(map[string]any{"ev": "call.log", "items": loadCallLog()})
		case "device.net":
			ip, _ := modem.Cmd("AT+CGPADDR", 3*time.Second)
			cell, _ := modem.Cmd(`AT+QENG="servingcell"`, 4*time.Second)
			ctx.w.send(map[string]any{"ev": "device.net", "ip": lastLine(ip), "cell": lastLine(cell)})
		case "ussd.send":
			code, _ := req["code"].(string)
			ctx.w.send(ussdSendOp(code))
		case "contact.add":
			name, _ := req["name"].(string)
			number, _ := req["number"].(string)
			if name == "" || number == "" {
				ctx.w.send(map[string]any{"ev": "error", "what": "缺 name/number"})
				continue
			}
			msg, err := contactAdd(name, number)
			if err != nil {
				ctx.w.send(map[string]any{"ev": "error", "what": err.Error()})
			} else {
				ctx.w.send(map[string]any{"ev": "contact.saved", "ok": true, "msg": msg})
			}
		case "contact.del":
			idx := intOf(req["index"])
			msg, err := contactDel(idx)
			if err != nil {
				ctx.w.send(map[string]any{"ev": "error", "what": err.Error()})
			} else {
				ctx.w.send(map[string]any{"ev": "contact.saved", "ok": true, "msg": msg})
			}
		case "rec.list":
			ctx.w.send(recListOp())
		case "rec.data":
			name, _ := req["name"].(string)
			ctx.w.send(recDataOp(name))
		case "rec.del":
			base, _ := req["name"].(string)
			ctx.w.send(recDelOp(base))
		case "proxy.info":
			ctx.w.send(proxyInfoOp())
		case "forward.get":
			ctx.w.send(map[string]any{"ev": "forward.cfg", "url": loadForwardURL()})
		case "forward.set":
			url, _ := req["url"].(string)
			if err := saveForwardURL(url); err != nil {
				ctx.w.send(map[string]any{"ev": "forward.saved", "ok": false, "err": err.Error()})
			} else {
				ctx.w.send(map[string]any{"ev": "forward.saved", "ok": true, "url": url})
			}
		case "modem.disguise":
			// 一键伪装成标准 Quectel EC25：AT+QCFG="usbcfg",0x2C7C,0x0125
			// 写入后模块重启生效（连接会断，客户端重连即可）。
			if v, _ := req["confirm"].(bool); !v {
				ctx.w.send(map[string]any{"ev": "disguise", "ok": false, "err": "缺少 confirm（危险操作）"})
				continue
			}
			out, err := modem.Cmd(`AT+QCFG="usbcfg",0x2C7C,0x0125`, 6*time.Second)
			if err != nil {
				ctx.w.send(map[string]any{"ev": "disguise", "ok": false, "err": err.Error(), "text": out})
				continue
			}
			modem.Cmd("AT+CFUN=1,1", 3*time.Second) // 重启生效；隧道会断，device 会自动重连
			ctx.w.send(map[string]any{"ev": "disguise", "ok": true,
				"msg": "已写入 EC25 身份，模块重启中（约 30 秒后重连）"})
		case "sim.list":
			ctx.w.send(simOp(ctx, "list", ""))
		case "sim.enable":
			iccid, _ := req["iccid"].(string)
			ctx.w.send(simOp(ctx, "enable", iccid))
		case "sim.delete":
			iccid, _ := req["iccid"].(string)
			ctx.w.send(simOp(ctx, "delete", iccid))
		default:
			ctx.w.send(map[string]any{"ev": "error", "what": "未知 op: " + op})
		}
	}
}

func intOf(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(x)
		return n
	}
	return 0
}

// simOp 之前先补几个小工具函数：行处理 / CSV 拆分 / 通话记录 / 转发配置
func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// splitQuotedCSV 拆分带引号字段的逗号分隔行（+CPBR 等 AT 响应）
func splitQuotedCSV(s string) []string {
	var out []string
	var cur strings.Builder
	inQ := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			inQ = !inQ
		case c == ',' && !inQ:
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	out = append(out, strings.TrimSpace(cur.String()))
	return out
}

// ---------- 通话记录（模组侧持久化，容量 200 条滚动） ----------

type callRecord struct {
	Number   string `json:"number"`
	Direction string `json:"direction"` // out / in
	Start    string `json:"start"`
	Duration int    `json:"duration"`
}

var callMu sync.Mutex

func callLogFile() string { return envOr("DJONRELAY_HOME", "/data/djonrelay") + "/callhistory.json" }

func loadCallLog() []callRecord {
	callMu.Lock()
	defer callMu.Unlock()
	b, err := os.ReadFile(callLogFile())
	if err != nil {
		return []callRecord{}
	}
	var list []callRecord
	_ = json.Unmarshal(b, &list)
	if list == nil {
		list = []callRecord{}
	}
	return list
}

func recordCall(rec callRecord) {
	callMu.Lock()
	defer callMu.Unlock()
	list := []callRecord{}
	if b, err := os.ReadFile(callLogFile()); err == nil {
		_ = json.Unmarshal(b, &list)
	}
	list = append([]callRecord{rec}, list...) // 新的在前
	if len(list) > 200 {
		list = list[:200]
	}
	if b, err := json.MarshalIndent(list, "", " "); err == nil {
		_ = os.WriteFile(callLogFile(), b, 0o644)
	}
}

// ---------- 短信转发（Bark / 自定义 webhook） ----------

func forwardConfFile() string {
	return envOr("DJONRELAY_HOME", "/data/djonrelay") + "/forward.json"
}

func loadForwardURL() string {
	b, err := os.ReadFile(forwardConfFile())
	if err != nil {
		return ""
	}
	var cfg struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(b, &cfg) == nil {
		return cfg.URL
	}
	return ""
}

func saveForwardURL(url string) error {
	if url == "" {
		return os.Remove(forwardConfFile())
	}
	b, _ := json.MarshalIndent(map[string]string{"url": url}, "", " ")
	return os.WriteFile(forwardConfFile(), b, 0o600)
}

// forwardSMS 异步推送新短信（不阻塞事件循环）
func forwardSMS(from, text string) {
	url := loadForwardURL()
	if url == "" {
		return
	}
	go func() {
		client := &nethttp.Client{Timeout: 6 * time.Second}
		if strings.Contains(url, "api.day.app") {
			// Bark: GET {url}/{title}/{body}
			u := strings.TrimRight(url, "/") + "/" + url2.PathEscape(from) + "/" + url2.PathEscape(text)
			resp, err := client.Get(u)
			if err == nil {
				resp.Body.Close()
			}
			return
		}
		payload, _ := json.Marshal(map[string]string{"from": from, "text": text})
		resp, err := client.Post(url, "application/json", bytes.NewReader(payload))
		if err == nil {
			resp.Body.Close()
		}
	}()
}

// ---------------------------------------------------------------------------
// eSIM 管理：模块上有 lpac 时走 lpac，fake 模式返回模拟数据
// ---------------------------------------------------------------------------

func simOp(ctx *connCtx, action, iccid string) map[string]any {
	fake := os.Getenv("DJONRELAY_AGENT_FAKE") == "1"
	if fake {
		switch action {
		case "list":
			return map[string]any{"ev": "sim.list", "lpac": true, "items": []map[string]any{
				{"iccid": "89860123456789012345", "nickname": "主卡-移动", "state": "enabled"},
				{"iccid": "89860987654321098765", "nickname": "备用-联通", "state": "disabled"},
			}}
		case "enable":
			return map[string]any{"ev": "sim.done", "ok": true, "msg": "（fake）已启用 " + iccid}
		case "delete":
			return map[string]any{"ev": "sim.done", "ok": true, "msg": "（fake）已删除 " + iccid}
		}
	}
	lpac := "/data/djonrelay/bin/lpac"
	if _, err := os.Stat(lpac); err != nil {
		return map[string]any{"ev": "error", "what": "模块上未部署 lpac（放到 /data/djonrelay/bin/lpac 并重刷即可）"}
	}
	var out []byte
	var err error
	switch action {
	case "list":
		out, err = exec.Command(lpac, "profile", "list").CombinedOutput()
	case "enable":
		out, err = exec.Command(lpac, "profile", "enable", iccid).CombinedOutput()
	case "delete":
		out, err = exec.Command(lpac, "profile", "delete", iccid).CombinedOutput()
	}
	if err != nil {
		return map[string]any{"ev": "error", "what": "lpac 执行失败: " + string(out)}
	}
	if action == "list" {
		return map[string]any{"ev": "sim.list", "lpac": true, "text": string(out)}
	}
	return map[string]any{"ev": "sim.done", "ok": true, "msg": string(out)}
}

// ---------------------------------------------------------------------------
// 语音：7580 裸 PCM 中转
// ---------------------------------------------------------------------------

const pcmFrame = 320 // 20ms @ 8kHz 16-bit mono

func serveAudio(addr, pcmDev string) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("语音监听失败: %v", err)
		return
	}
	log.Printf("语音 PCM 监听 %s（设备=%s）", addr, pcmDev)
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go handleAudio(c, pcmDev)
	}
}

// handleAudio：把客户端 PCM 写进 pcmDev，把 pcmDev 读出的 PCM 回给客户端。
// 没有 pcmDev 时回静音帧（保持客户端 jitter buffer 稳定），上行丢弃。
func handleAudio(c net.Conn, pcmDev string) {
	defer c.Close()

	if pcmDev == "" {
		// 无真实音频：持续回静音帧，客户端可听"通"但无声（fake 联调模式）
		silence := make([]byte, pcmFrame)
		go func() {
			t := time.NewTicker(20 * time.Millisecond)
			defer t.Stop()
			for range t.C {
				if _, err := c.Write(silence); err != nil {
					return
				}
			}
		}()
		up := make([]byte, pcmFrame)
		for {
			n, err := c.Read(up)
			if n > 0 {
				gRec.TapUp(up[:n])
			}
			if err != nil {
				return
			}
		}
	}

	pcm, err := os.OpenFile(pcmDev, os.O_RDWR, 0)
	if err != nil {
		log.Printf("打开 PCM 设备失败: %v", err)
		return
	}
	defer pcm.Close()
	go func() {
		buf := make([]byte, pcmFrame)
		for {
			n, err := c.Read(buf)
			if n > 0 {
				pcm.Write(buf[:n])
				gRec.TapUp(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	buf := make([]byte, pcmFrame)
	for {
		n, err := pcm.Read(buf)
		if n > 0 {
			if _, werr := c.Write(buf[:n]); werr != nil {
				return
			}
			gRec.TapDown(buf[:n])
		}
		if err != nil {
			return
		}
	}
}
