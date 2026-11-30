// djonrelay-agent 扩展能力：通话录音 / SOCKS5 蜂窝代理 / USSD / 联系人写 / 多通道转发
package main

import (
	"encoding/base64"
	"encoding/json"
	"bytes"
	"fmt"
	"io"
	"log"
	"net"
	nethttp "net/http"
	url2 "net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// 通话录音：上下行各存一个 WAV（8kHz/16bit/mono），通话结束自动落盘
// ---------------------------------------------------------------------------

type recorder struct {
	mu      sync.Mutex
	active  bool
	number  string
	started time.Time
	downF   *os.File
	upF     *os.File
	downN   uint32
	upN     uint32
}

var gRec recorder

func recDir() string { return envOr("DJONRELAY_HOME", "/data/djonrelay") + "/recordings" }

func wavHeader(f *os.File) {
	// RIFF 占位头，Stop 时回填真实长度
	h := make([]byte, 44)
	copy(h[0:], "RIFF")
	put32(h, 4, 36) // 待回填
	copy(h[8:], "WAVEfmt ")
	put32(h, 16, 16)
	put16(h, 20, 1) // PCM
	put16(h, 22, 1) // mono
	put32(h, 24, 8000)
	put32(h, 28, 16000)
	put16(h, 32, 2)
	put16(h, 34, 16)
	copy(h[36:], "data")
	put32(h, 40, 0) // 待回填
	f.Write(h)
}

func put32(b []byte, off int, v uint32) { b[off], b[off+1], b[off+2], b[off+3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24) }
func put16(b []byte, off int, v uint16) { b[off], b[off+1] = byte(v), byte(v>>8) }

func recBase(t time.Time, number string) string {
	base := t.Format("20060102_150405")
	safe := regexp.MustCompile(`[^0-9+A-Za-z]`).ReplaceAllString(number, "")
	if safe != "" {
		base += "_" + safe
	}
	return base
}

func (r *recorder) Start(number string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active {
		return
	}
	_ = os.MkdirAll(recDir(), 0o755)
	base := recBase(time.Now(), number)
	df, err := os.Create(filepath.Join(recDir(), base+"_down.wav"))
	if err != nil {
		return
	}
	wavHeader(df)
	uf, err := os.Create(filepath.Join(recDir(), base+"_up.wav"))
	if err != nil {
		df.Close()
		return
	}
	wavHeader(uf)
	r.downF, r.upF = df, uf
	r.downN, r.upN = 0, 0
	r.number = number
	r.started = time.Now()
	r.active = true
	log.Printf("录音开始: %s", base)
}

func (r *recorder) TapDown(p []byte) {
	r.mu.Lock()
	if r.active && r.downF != nil {
		r.downF.Write(p)
		r.downN += uint32(len(p))
	}
	r.mu.Unlock()
}

func (r *recorder) TapUp(p []byte) {
	r.mu.Lock()
	if r.active && r.upF != nil {
		r.upF.Write(p)
		r.upN += uint32(len(p))
	}
	r.mu.Unlock()
}

func (r *recorder) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active {
		return
	}
	finish := func(f *os.File, n uint32) {
		if f == nil {
			return
		}
		put32 := func(b []byte, off int, v uint32) {
			b[off], b[off+1], b[off+2], b[off+3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
		}
		h := make([]byte, 44)
		f.ReadAt(h, 0)
		put32(h, 40, n)
		put32(h, 4, 36+n)
		f.WriteAt(h, 0)
		f.Close()
	}
	finish(r.downF, r.downN)
	finish(r.upF, r.upN)
	// 两路都几乎无数据 → 不留垃圾文件
	if r.downN < 3200 && r.upN < 3200 { // < 0.2s
		base := recBase(r.started, r.number)
		os.Remove(filepath.Join(recDir(), base+"_down.wav"))
		os.Remove(filepath.Join(recDir(), base+"_up.wav"))
	}
	r.downF, r.upF = nil, nil
	r.active = false
	log.Printf("录音结束: %s（下行 %dB / 上行 %dB）", recBase(r.started, r.number), r.downN, r.upN)
}

func listRecordings() []map[string]any {
	entries, err := os.ReadDir(recDir())
	if err != nil {
		return []map[string]any{}
	}
	type item struct {
		name       string
		size       int64
		mod        time.Time
	}
	byBase := map[string]*item{}
	var order []string
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".wav") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		base := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		base = strings.TrimSuffix(base, "_down")
		base = strings.TrimSuffix(base, "_up")
		it, ok := byBase[base]
		if !ok {
			it = &item{name: base}
			byBase[base] = it
			order = append(order, base)
		}
		it.size += info.Size()
		if info.ModTime().After(it.mod) {
			it.mod = info.ModTime()
		}
	}
	sort.Slice(order, func(i, j int) bool { return order[i] > order[j] }) // 新的在前
	out := []map[string]any{}
	for _, base := range order {
		it := byBase[base]
		sec := (it.size - 44) / 2 / 8000 // 单声道 16bit；两路合计近似
		if sec < 0 {
			sec = 0
		}
		out = append(out, map[string]any{
			"name": base, "size": it.size, "dur": sec,
			"time": it.mod.Format("2006-01-02 15:04"),
		})
	}
	return out
}

func readRecording(name string) (string, []byte, error) {
	// 只允许纯文件名，防路径穿越
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return "", nil, fmt.Errorf("非法文件名")
	}
	bestName, bestData := "", []byte(nil)
	for _, suffix := range []string{"_down.wav", "_up.wav", ".wav"} {
		b, err := os.ReadFile(filepath.Join(recDir(), name+suffix))
		if err == nil && len(b) > len(bestData) {
			bestName, bestData = name+suffix, b
		}
	}
	if bestData == nil {
		return "", nil, fmt.Errorf("录音文件不存在")
	}
	return bestName, bestData, nil
}

// ---------------------------------------------------------------------------
// SOCKS5 蜂窝代理（无认证，仅 CONNECT）：模块的蜂窝出口暴露给客户端
// ---------------------------------------------------------------------------

var proxyMu sync.Mutex
var proxyConns int

func serveSocks(addr string) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("SOCKS5 监听失败: %v", err)
		return
	}
	log.Printf("SOCKS5 蜂窝代理监听 %s", addr)
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		go handleSocks(c)
	}
}

// handleSocks 两种接入方式：
//  1. 标准 SOCKS5 + 用户名/密码认证（用户名 = 本模组 Token）——给浏览器/程序用
//  2. 先发一行 "CLIENT <token>" 再走标准 SOCKS5（给脚本/调试用）
func handleSocks(c net.Conn) {
	proxyMu.Lock()
	proxyConns++
	proxyMu.Unlock()
	defer func() {
		proxyMu.Lock()
		proxyConns--
		proxyMu.Unlock()
		c.Close()
	}()

	// 嗅探首字节：0x05 = 标准 SOCKS5；否则当作 CLIENT 认证行
	one := make([]byte, 1)
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.ReadFull(c, one); err != nil {
		return
	}
	if one[0] != 0x05 {
		// 读到行尾，校验 CLIENT <token>
		rest, err := readLine(c)
		if err != nil {
			return
		}
		f := strings.Fields(string(one) + rest)
		if len(f) != 2 || f[0] != "CLIENT" || f[1] != loadModuleToken() {
			c.Write([]byte("ERR usage: CLIENT <token>\n"))
			return
		}
	}

	// 读 NMETHODS + METHODS（one 已是 VER 字节）
	nm := make([]byte, 1)
	if _, err := io.ReadFull(c, nm); err != nil {
		return
	}
	methods := make([]byte, nm[0])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	// SOCKS5 握手：只接受 用户名密码（0x02）；客户端未提供则拒绝
	if !bytes.Contains(methods, []byte{2}) {
		c.Write([]byte{5, 255})
		return
	}
	c.Write([]byte{5, 2})
	{ // RFC1929 用户名密码子协商：ver(1) ulen(1) user plen(1) pass
		ver := make([]byte, 1)
		if _, err := io.ReadFull(c, ver); err != nil {
			return
		}
		ulen := make([]byte, 1)
		if _, err := io.ReadFull(c, ulen); err != nil {
			return
		}
		user := make([]byte, ulen[0])
		if _, err := io.ReadFull(c, user); err != nil {
			return
		}
		plen := make([]byte, 1)
		if _, err := io.ReadFull(c, plen); err != nil {
			return
		}
		pass := make([]byte, plen[0])
		if _, err := io.ReadFull(c, pass); err != nil {
			return
		}
		if string(user) != loadModuleToken() {
			c.Write([]byte{1, 1}) // 认证失败
			return
		}
		c.Write([]byte{1, 0})
	}

	// 请求：VER CMD RSV ATYP ADDR PORT
	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil || req[1] != 1 {
		c.Write([]byte{5, 7, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	var host string
	switch req[3] {
	case 1:
		b := make([]byte, 4)
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 3:
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			return
		}
		b := make([]byte, l[0])
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = string(b)
	case 4:
		b := make([]byte, 16)
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = net.IP(b).String()
	default:
		c.Write([]byte{5, 8, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(c, pb); err != nil {
		return
	}
	port := uint16(pb[0])<<8 | uint16(pb[1])

	target, err := net.DialTimeout("tcp",
		net.JoinHostPort(host, strconv.Itoa(int(port))), 10*time.Second)
	if err != nil {
		c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer target.Close()
	c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})

	done := make(chan struct{}, 2)
	go func() { io.Copy(target, c); done <- struct{}{} }()
	go func() { io.Copy(c, target); done <- struct{}{} }()
	<-done
}

func readLine(c net.Conn) (string, error) {
	b := make([]byte, 0, 128)
	one := []byte{0}
	for {
		if len(b) > 512 {
			return "", fmt.Errorf("行过长")
		}
		if _, err := io.ReadFull(c, one); err != nil {
			return "", err
		}
		if one[0] == '\n' {
			return strings.TrimSuffix(string(b), "\r"), nil
		}
		b = append(b, one[0])
	}
}

// loadModuleToken：模组自己的 token（SOCKS5 认证用）
func loadModuleToken() string {
	b, err := os.ReadFile(envOr("DJONRELAY_HOME", "/data/djonrelay") + "/token")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// ---------------------------------------------------------------------------
// 短信转发多通道：Bark / Telegram / 飞书 / 通用 webhook
// ---------------------------------------------------------------------------

func forwardSMSMulti(from, text string) {
	u := loadForwardURL()
	if u == "" {
		return
	}
	go func() {
		client := &nethttp.Client{Timeout: 6 * time.Second}
		body := from + ": " + text
		defer func() { recover() }()
		switch {
		case strings.Contains(u, "api.day.app"):
			// Bark: GET {url}/{title}/{body}
			resp, err := client.Get(strings.TrimRight(u, "/") + "/" + url2.PathEscape(from) + "/" + url2.PathEscape(text))
			if err == nil {
				resp.Body.Close()
			}
		case strings.Contains(u, "api.telegram.org"):
			// Telegram: URL 里带 bot token 与 chat_id 查询参数，追加 text
			sep := "?"
			if strings.Contains(u, "?") {
				sep = "&"
			}
			resp, err := client.Get(u + sep + "text=" + url2.QueryEscape(body))
			if err == nil {
				resp.Body.Close()
			}
		case strings.Contains(u, "open.feishu.cn"):
			// 飞书自定义机器人
			payload, _ := json.Marshal(map[string]any{
				"msg_type": "text",
				"content":  map[string]string{"text": body},
			})
			resp, err := client.Post(u, "application/json", strings.NewReader(string(payload)))
			if err == nil {
				resp.Body.Close()
			}
		case strings.Contains(u, "qyapi.weixin.qq.com"):
			// 企业微信群机器人
			payload, _ := json.Marshal(map[string]any{
				"msgtype": "text",
				"text":    map[string]string{"content": body},
			})
			resp, err := client.Post(u, "application/json", strings.NewReader(string(payload)))
			if err == nil {
				resp.Body.Close()
			}
		default:
			// 通用 webhook：POST JSON {from, text, time}
			payload, _ := json.Marshal(map[string]string{"from": from, "text": text})
			resp, err := client.Post(u, "application/json", strings.NewReader(string(payload)))
			if err == nil {
				resp.Body.Close()
			}
		}
	}()
}

// ---------------------------------------------------------------------------
// 联系人写入/删除（AT+CPBW；fake 模式走内存）
// ---------------------------------------------------------------------------

var fakeContacts = struct {
	sync.Mutex
	m map[int][2]string // idx -> [number, name]
}{m: map[int][2]string{}}

func contactAdd(name, number string) (string, error) {
	if strings.ContainsAny(number+name, "\"\n\r") {
		return "", fmt.Errorf("含非法字符")
	}
	_, err := modem.Cmd(fmt.Sprintf("AT+CPBW=\"%s\",129,\"%s\"", number, encodeUCS2IfAscii(name)), 5*time.Second)
	if err != nil {
		return "", err
	}
	return "已添加联系人 " + name, nil
}

func contactDel(index int) (string, error) {
	_, err := modem.Cmd(fmt.Sprintf("AT+CPBW=%d", index), 5*time.Second)
	if err != nil {
		return "", err
	}
	return "已删除联系人 #" + strconv.Itoa(index), nil
}

// encodeUCS2IfAscii：名字含非 ASCII 时转 UCS2 hex（与短信编码一致）
func encodeUCS2IfAscii(s string) string {
	for _, r := range s {
		if r > 127 {
			return encodeUCS2(s)
		}
	}
	return s
}

// ---------------------------------------------------------------------------
// ops 封装
// ---------------------------------------------------------------------------

func recListOp() map[string]any {
	return map[string]any{"ev": "rec.list", "items": listRecordings()}
}

func recDataOp(name string) map[string]any {
	_, b, err := readRecording(name)
	if err != nil {
		return map[string]any{"ev": "error", "what": "录音读取失败: " + err.Error()}
	}
	if len(b) > 8*1024*1024 {
		return map[string]any{"ev": "error", "what": "录音过大（>8MB）"}
	}
	return map[string]any{"ev": "rec.data", "name": name, "b64": base64.StdEncoding.EncodeToString(b)}
}

func recDelOp(base string) map[string]any {
	if strings.ContainsAny(base, "/\\") || strings.Contains(base, "..") {
		return map[string]any{"ev": "error", "what": "非法文件名"}
	}
	os.Remove(filepath.Join(recDir(), base+"_down.wav"))
	os.Remove(filepath.Join(recDir(), base+"_up.wav"))
	return map[string]any{"ev": "rec.deleted", "ok": true, "name": base}
}

func proxyInfoOp() map[string]any {
	proxyMu.Lock()
	n := proxyConns
	proxyMu.Unlock()
	return map[string]any{"ev": "proxy.info", "on": socksOn, "port": socksPort, "conns": n}
}

var (
	socksOn   = false
	socksPort = 0
)

func ussdSendOp(code string) map[string]any {
	if code == "" || strings.ContainsAny(code, "\"\n\r") {
		return map[string]any{"ev": "error", "what": "非法 USSD 码"}
	}
	out, err := modem.Cmd(fmt.Sprintf("AT+CUSD=1,\"%s\",15", code), 20*time.Second)
	if err != nil {
		return map[string]any{"ev": "error", "what": "USSD 失败: " + err.Error()}
	}
	text := lastLine(out)
	return map[string]any{"ev": "ussd.out", "code": code, "text": decodeUCS2IfHex(text)}
}
