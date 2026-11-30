// modemrelay-agent 主程序：7575 控制面 + 7580 语音 PCM
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"sync"
	"time"
)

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
	base := envOr("MODEMRELAY_HOME", "/data/modemrelay")
	_ = os.MkdirAll(base+"/log", 0o755)
	if f, err := os.OpenFile(base+"/log/agent.log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(f)
		capLog(base + "/log/agent.log")
	}
}

func main() {
	atDev := flag.String("at", "", "AT 串口设备（空则读 $MODEMRELAY_HOME/agent.at 或走 fake）")
	atBaud := flag.Int("baud", 115200, "AT 串口波特率")
	ctrl := flag.String("ctrl", "127.0.0.1:7575", "控制面监听")
	audio := flag.String("audio", "127.0.0.1:7580", "语音 PCM 监听")
	pcmDev := flag.String("pcm", "", "PCM 设备（如 /dev/pcm_bridge，空则无音频转发）")
	flag.Parse()

	var modem Modem
	if *atDev == "" {
		*atDev = envOr("MODEMRELAY_HOME", "/data/modemrelay") + "/agent.at"
	}
	switch {
	case os.Getenv("MODEMRELAY_AGENT_FAKE") == "1":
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

	// 异步事件分发
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case ev := <-modem.Events():
				switch ev.Kind {
				case "sms":
					ctx.w.send(map[string]any{"ev": "sms.recv", "from": ev.From, "text": ev.Text, "time": ev.Time})
				case "call":
					ctx.w.send(map[string]any{"ev": "call.state", "state": ev.State, "number": ev.Number})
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
			ctx.w.send(map[string]any{"ev": "hello", "proto": protoVersion, "agent": "modemrelay-agent/0.1", "voice": modem.Voice()})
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
		io.Copy(io.Discard, c) // 吸掉上行
		return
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
		}
		if err != nil {
			return
		}
	}
}
