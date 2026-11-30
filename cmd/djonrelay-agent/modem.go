// djonrelay-agent —— DJOneRelay 模块侧控制面
//
// 监听 127.0.0.1:7575（控制面，JSON 行，见 docs/CLIENT-PROTOCOL.md）
//        与 127.0.0.1:7580（语音 PCM，若配置了 pcm 设备）。
// 经 djonrelay-device 反向隧道暴露给云端客户端。
//
// AT 串口：打开配置的设备文件（如 /dev/ttyUSB0），用 busybox stty 配成
// raw 115200，之后直接文件读写收发 AT 命令与 URC。
//
// 无硬件联调：DJONRELAY_AGENT_FAKE=1 时用内置 fake modem，可在普通电脑上
// 跑通整条链路（serverd + device + agent + 客户端）。
package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	protoVersion = 1
	logMaxBytes  = 512 * 1024
)

// ---------------------------------------------------------------------------
// Modem 抽象
// ---------------------------------------------------------------------------

type Event struct {
	Kind string // "sms" | "call"
	From string
	Text string
	Time string
	State string
	Number string
}

type Modem interface {
	// Cmd 执行一条 AT 命令，返回 OK 之前的响应文本（不含 OK/ERROR 行本身）。
	// ERROR 时返回 err 非 nil，响应文本为错误行（如 +CMS ERROR: ...）。
	Cmd(cmd string, timeout time.Duration) (string, error)
	// SmsSend 发送短信（内部处理 CMGS 两段式：等 ">" 提示符再写正文+Ctrl-Z）。
	SmsSend(to, text string) error
	// 通话控制（内部维护状态机，状态变化经 Events() 推送）
	Dial(number string) error
	Answer() error
	Hangup() error
	Events() <-chan Event
	Voice() bool // 是否有 PCM 音频能力
	Number() string
	Signal() int
	Net() string
	Operator() string
	Close()
}

// ---------------------------------------------------------------------------
// 真·串口 modem
// ---------------------------------------------------------------------------

type SerialModem struct {
	dev     string
	f       *os.File
	rmu     sync.Mutex
	wmu     sync.Mutex
	events  chan Event
	curCall string // CLCC 轮询用
	callSt  string
}

func openSerial(dev string, baud int) (*os.File, error) {
	f, err := os.OpenFile(dev, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	// busybox stty 配 raw
	cmd := exec.Command("stty", "-F", dev, "raw", "-echo", "-echoe", "-echok",
		strconv.Itoa(baud), "cread", "clocal")
	cmd.Stderr = nil
	if out, err := cmd.CombinedOutput(); err != nil {
		f.Close()
		return nil, fmt.Errorf("stty 配置失败: %v: %s", err, out)
	}
	return f, nil
}

func NewSerialModem(dev string, baud int) (*SerialModem, error) {
	f, err := openSerial(dev, baud)
	if err != nil {
		return nil, err
	}
	m := &SerialModem{dev: dev, f: f, events: make(chan Event, 16)}
	go m.readLoop()
	// 基础初始化
	m.Cmd("ATZ", 3*time.Second)
	m.Cmd("ATE0", 2*time.Second)            // 关回显
	m.Cmd("AT+CMEE=1", 2*time.Second)       // 错误带数字码
	m.Cmd("AT+CMGF=1", 2*time.Second)       // 文本模式
	m.Cmd(`AT+CSCS="UCS2"`, 2*time.Second)  // UCS2 编码（中文兼容）
	m.Cmd("AT+CNMI=2,1,0,2,0", 2*time.Second) // 新短信 URC
	m.Cmd("AT+CLIP=1", 2*time.Second)       // 来电号码
	go m.callPoller()
	return m, nil
}

func (m *SerialModem) Events() <-chan Event { return m.events }
func (m *SerialModem) Voice() bool          { return false } // 无内置语音桥，由运营方接 pcm 设备后扩展
func (m *SerialModem) Number() string {
	s, _ := m.Cmd("AT+CNUM", 3*time.Second) // +CNUM: "","13xxxxxxxxx",129
	if i := strings.Index(s, `,"`); i >= 0 {
		rest := s[i+2:]
		if j := strings.Index(rest, `"`); j >= 0 {
			return decodeUCS2IfHex(rest[:j])
		}
	}
	return ""
}
func (m *SerialModem) Signal() int {
	s, _ := m.Cmd("AT+CSQ", 2*time.Second) // +CSQ: 23,99
	if i := strings.Index(s, ":"); i >= 0 {
		v, _ := strconv.Atoi(strings.TrimSpace(strings.SplitN(s[i+1:], ",", 2)[0]))
		return v
	}
	return 0
}
func (m *SerialModem) Net() string {
	s, _ := m.Cmd("AT+CEREG?", 2*time.Second)
	if strings.Contains(s, ",1") || strings.Contains(s, ",5") {
		return "LTE"
	}
	return "—"
}
func (m *SerialModem) Operator() string {
	s, _ := m.Cmd(`AT+COPS?`, 4*time.Second) // +COPS: 0,0,"CMCC",7
	if i := strings.Index(s, `,"`); i >= 0 {
		rest := s[i+2:]
		if j := strings.Index(rest, `"`); j >= 0 {
			return decodeUCS2IfHex(rest[:j])
		}
	}
	return ""
}

// readLoop 收 URC（RING / +CLIP / +CMTI / +CMT）
func (m *SerialModem) readLoop() {
	br := bufio.NewReaderSize(m.f, 4096)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			log.Printf("串口读断开: %v", err)
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "RING"):
			// 来电提示（号码由 +CLIP 带出）
		case strings.HasPrefix(line, "+CLIP:"):
			num := extractQuoted(line)
			select {
			case m.events <- Event{Kind: "call", State: "incoming", Number: decodeUCS2IfHex(num)}:
			default:
			}
		case strings.HasPrefix(line, "+CMTI:"):
			// 新短信已入存储，取第一条未读
			if from, text, tm := m.readFirstUnread(); from != "" {
				select {
				case m.events <- Event{Kind: "sms", From: from, Text: text, Time: tm}:
				default:
				}
			}
		}
	}
}

func (m *SerialModem) readFirstUnread() (from, text, tm string) {
	s, err := m.Cmd(`AT+CMGL="REC UNREAD"`, 5*time.Second)
	if err != nil {
		return
	}
	items := parseCMGL(s)
	if len(items) == 0 {
		return
	}
	from = decodeUCS2IfHex(items[0].from)
	text = decodeUCS2IfHex(items[0].text)
	tm = items[0].time
	// 标记已读，避免重复推送
	m.Cmd("AT+CMGD=" + items[0].idx, 2*time.Second)
	return
}

type cmglItem struct{ idx, from, time, text string }

func parseCMGL(resp string) []cmglItem {
	var items []cmglItem
	lines := strings.Split(resp, "\n")
	for i := 0; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(l, "+CMGL:") {
			continue
		}
		f := strings.SplitN(strings.TrimPrefix(l, "+CMGL:"), ",", 4)
		if len(f) < 3 {
			continue
		}
		it := cmglItem{idx: strings.TrimSpace(f[0])}
		if len(f) >= 3 {
			it.from = extractQuoted(f[2])
		}
		if len(f) >= 4 {
			it.time = extractQuoted(f[3])
		}
		if i+1 < len(lines) {
			it.text = strings.TrimSpace(lines[i+1])
		}
		items = append(items, it)
	}
	return items
}

func extractQuoted(s string) string {
	i := strings.Index(s, `"`)
	if i < 0 {
		return ""
	}
	rest := s[i+1:]
	j := strings.Index(rest, `"`)
	if j < 0 {
		return rest
	}
	return rest[:j]
}

// Cmd 串口命令（写命令 → 读到 OK/ERROR 为止）
func (m *SerialModem) Cmd(cmd string, timeout time.Duration) (string, error) {
	m.rmu.Lock()
	defer m.rmu.Unlock()
	m.wmu.Lock()
	if _, err := m.f.Write([]byte(cmd + "\r\n")); err != nil {
		m.wmu.Unlock()
		return "", err
	}
	m.wmu.Unlock()

	deadline := time.Now().Add(timeout)
	var sb strings.Builder
	buf := make([]byte, 512)
	for time.Now().Before(deadline) {
		m.f.SetReadDeadline(deadline)
		n, err := m.f.Read(buf)
		if n > 0 {
			sb.Write(buf[:n])
			acc := sb.String()
			lines := strings.Split(strings.TrimRight(acc, "\r\n"), "\n")
			last := strings.TrimSpace(lines[len(lines)-1])
			if last == "OK" {
				out := strings.Join(lines[:len(lines)-1], "\n")
				return strings.TrimPrefix(strings.TrimSuffix(out, "\r"), "\r"), nil
			}
			if last == "ERROR" || strings.Contains(acc, "+CMS ERROR") || strings.Contains(acc, "+CME ERROR") {
				out := strings.Join(lines[:len(lines)-1], "\n")
				return out, fmt.Errorf("modem error: %s", last)
			}
		}
		if err != nil {
			if os.IsTimeout(err) {
				return sb.String(), fmt.Errorf("AT 超时")
			}
			return sb.String(), err
		}
	}
	return sb.String(), fmt.Errorf("AT 超时")
}

// SmsSend 两段式：AT+CMGS="<num>" → 等 ">" → 写 UCS2 + Ctrl-Z → 等 OK
func (m *SerialModem) SmsSend(to, text string) error {
	m.rmu.Lock()
	defer m.rmu.Unlock()
	m.wmu.Lock()
	if _, err := m.f.Write([]byte(`AT+CMGS="` + strings.TrimPrefix(to, "+") + `"` + "\r")); err != nil {
		m.wmu.Unlock()
		return err
	}
	m.wmu.Unlock()

	// 等 ">" 提示符
	deadline := time.Now().Add(8 * time.Second)
	buf := make([]byte, 256)
	acc := ""
	for time.Now().Before(deadline) {
		m.f.SetReadDeadline(deadline)
		n, err := m.f.Read(buf)
		if n > 0 {
			acc += string(buf[:n])
			if strings.Contains(acc, ">") {
				break
			}
			if strings.Contains(acc, "ERROR") {
				return fmt.Errorf("CMGS 被拒: %s", strings.TrimSpace(acc))
			}
		}
		if err != nil {
			if os.IsTimeout(err) {
				return fmt.Errorf("等 > 提示符超时")
			}
			return err
		}
	}
	if !strings.Contains(acc, ">") {
		return fmt.Errorf("等 > 提示符超时")
	}

	// 正文（UCS2 hex）+ Ctrl-Z
	body := []byte(encodeUCS2(text) + "\x1a")
	m.wmu.Lock()
	_, werr := m.f.Write(body)
	m.wmu.Unlock()
	if werr != nil {
		return werr
	}

	// 等 OK / +CMS ERROR
	acc = ""
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		m.f.SetReadDeadline(deadline)
		n, err := m.f.Read(buf)
		if n > 0 {
			acc += string(buf[:n])
			if strings.Contains(acc, "OK") {
				return nil
			}
			if strings.Contains(acc, "ERROR") {
				return fmt.Errorf("发送失败: %s", strings.TrimSpace(acc))
			}
		}
		if err != nil {
			if os.IsTimeout(err) {
				return fmt.Errorf("发送确认超时")
			}
			return err
		}
	}
	return fmt.Errorf("发送确认超时")
}

func (m *SerialModem) Close() { _ = m.f.Close() }

// callPoller：通话中每秒查 CLCC 维护状态机
func (m *SerialModem) callPoller() {
	for range time.Tick(1 * time.Second) {
		if m.callSt == "" || m.callSt == "ended" {
			continue
		}
		s, err := m.Cmd("AT+CLCC", 2*time.Second)
		if err != nil || !strings.Contains(s, "+CLCC:") {
			if m.callSt == "active" || m.callSt == "dialing" || m.callSt == "ringing" {
				m.pushCall("ended")
			}
			continue
		}
		// +CLCC: 1,0,3,0,0,"",129  → stat 2=ringing-out 3=dialing 0=active 4=waiting 5=held...
		l := strings.Split(s, "\n")[0]
		f := strings.Split(strings.TrimPrefix(strings.TrimSpace(l), "+CLCC:"), ",")
		if len(f) >= 3 {
			stat := strings.TrimSpace(f[2])
			var st string
			switch stat {
			case "3":
				st = "dialing"
			case "2":
				st = "ringing"
			case "0":
				st = "active"
			case "4", "5", "6":
				st = "active"
			default:
				st = "ended"
			}
			if st != m.callSt {
				m.pushCall(st)
			}
		}
	}
}

func (m *SerialModem) pushCall(st string) {
	m.callSt = st
	if st == "ended" {
		m.curCall = ""
	}
	select {
	case m.events <- Event{Kind: "call", State: st, Number: m.curCall}:
	default:
	}
}

func (m *SerialModem) Dial(number string) error {
	m.curCall = number
	m.callSt = "dialing"
	m.events <- Event{Kind: "call", State: "dialing", Number: number}
	_, err := m.Cmd("ATD"+number+";", 5*time.Second)
	if err != nil {
		m.pushCall("ended")
	}
	return err
}

func (m *SerialModem) Answer() error {
	_, err := m.Cmd("ATA", 3*time.Second)
	if err == nil {
		m.pushCall("active")
	}
	return err
}

func (m *SerialModem) Hangup() error {
	_, err := m.Cmd("ATH", 3*time.Second)
	m.pushCall("ended")
	return err
}

// ---------------------------------------------------------------------------
// Fake modem（无硬件联调 / CI）
// ---------------------------------------------------------------------------

type FakeModem struct {
	mu      sync.Mutex
	sms     []map[string]any
	nextID  int
	callSt  string
	curCall string
	events  chan Event
}

func NewFakeModem() *FakeModem {
	m := &FakeModem{nextID: 1, events: make(chan Event, 16)}
	m.sms = append(m.sms, map[string]any{"id": 0, "from": "+8613800138000", "text": "DJOneRelay fake 短信一", "time": "26/11/30,09:00:00+32", "unread": true})
	m.nextID = 2
	return m
}

func (m *FakeModem) Events() <-chan Event { return m.events }
func (m *FakeModem) Voice() bool          { return true } // fake 提供假音频（静音帧）
func (m *FakeModem) Number() string       { return "+86199990000001" }
func (m *FakeModem) Signal() int          { return 23 }
func (m *FakeModem) Net() string          { return "LTE" }
func (m *FakeModem) Operator() string     { return "FAKE" }
func (m *FakeModem) Close()               {}

func (m *FakeModem) SmsSend(to, text string) error {
	m.mu.Lock()
	m.sms = append(m.sms, map[string]any{"id": m.nextID, "from": to, "text": "[已发] " + text, "time": "26/11/30,09:00:00+32", "unread": false})
	m.nextID++
	m.mu.Unlock()
	// 3 秒后回一条自动回复，方便联调
	go func() {
		time.Sleep(3 * time.Second)
		m.mu.Lock()
		m.events <- Event{Kind: "sms", From: to, Text: "自动回复: " + text, Time: "26/11/30,09:00:30+32"}
		m.mu.Unlock()
	}()
	return nil
}

func (m *FakeModem) Dial(number string) error {
	m.Cmd("ATD"+number+";", time.Second)
	return nil
}

func (m *FakeModem) Answer() error {
	m.Cmd("ATA", time.Second)
	return nil
}

func (m *FakeModem) Hangup() error {
	m.Cmd("ATH", time.Second)
	return nil
}

func (m *FakeModem) Cmd(cmd string, timeout time.Duration) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case cmd == "AT+CSQ":
		return "+CSQ: 23,99", nil
	case cmd == "AT+CEREG?":
		return "+CEREG: 0,1", nil
	case cmd == "AT+COPS?":
		return `+COPS: 0,0,"FAKE",7`, nil
	case cmd == "AT+CNUM":
		return `+CNUM: "","+86199990000001",129`, nil
	case cmd == "AT+CGPADDR":
		return `+CGPADDR: 1,"10.22.33.44"`, nil
	case cmd == `AT+QENG="servingcell"`:
		return `+QENG: "servingcell","NOCONN","LTE","BAND3",460,00,EA33E01,255,20,4,-85,-12,-75,4`, nil
	case cmd == "AT+CPBR=1,50":
		fakeContacts.Lock()
		defer fakeContacts.Unlock()
		var lines []string
		idxs := []int{}
		for k := range fakeContacts.m {
			idxs = append(idxs, k)
		}
		sort.Ints(idxs)
		for _, i := range idxs {
			c := fakeContacts.m[i]
			lines = append(lines, fmt.Sprintf("+CPBR: %d,\"%s\",129,\"%s\"", i, c[0], encodeUCS2(c[1])))
		}
		if len(lines) == 0 {
			lines = append(lines,
				"+CPBR: 1,\"+8613800138000\",129,\""+encodeUCS2("张三")+"\"",
				"+CPBR: 2,\"+8613900139000\",129,\""+encodeUCS2("李四")+"\"")
		}
		return strings.Join(lines, "\n"), nil
	case strings.HasPrefix(cmd, "AT+CPBW="):
		body := strings.TrimPrefix(cmd, "AT+CPBW=")
		// 两种形式：CPBW=<idx>（删除） / CPBW="<num>",129,"<name>"（新增）
		if num := regexp.MustCompile(`^\d+$`); num.MatchString(body) {
			idx, _ := strconv.Atoi(body)
			fakeContacts.Lock()
			delete(fakeContacts.m, idx)
			fakeContacts.Unlock()
			return "", nil
		}
		f := splitQuotedCSV(body)
		if len(f) >= 3 {
			name := f[2]
			if dec := decodeUCS2IfHex(name); dec != "" && !strings.Contains(dec, "?") {
				name = dec
			}
			fakeContacts.Lock()
			next := 1
			for k := range fakeContacts.m {
				if k >= next {
					next = k + 1
				}
			}
			fakeContacts.m[next] = [2]string{f[0], name}
			fakeContacts.Unlock()
		}
		return "", nil
	case strings.HasPrefix(cmd, "AT+CUSD="):
		return `+CUSD: 0,"余额：¥25.30，流量剩余 3.2GB",15`, nil
	case strings.HasPrefix(cmd, `AT+CMGL`):
		var lines []string
		for _, s := range m.sms {
			lines = append(lines, fmt.Sprintf(`+CMGL: %d,"REC UNREAD","+%s",,"26/11/30,09:00:00+32"`,
				s["id"], strings.TrimPrefix(s["from"].(string), "+")))
			lines = append(lines, encodeUCS2(s["text"].(string)))
		}
		if len(lines) == 0 {
			return "", nil
		}
		return strings.Join(lines, "\n"), nil
	case strings.HasPrefix(cmd, "AT+CMGD="):
		idx := strings.TrimPrefix(cmd, "AT+CMGD=")
		var out []map[string]any
		for _, s := range m.sms {
			if strconv.Itoa(s["id"].(int)) != idx {
				out = append(out, s)
			}
		}
		m.sms = out
		return "", nil
	case cmd == "AT+CLCC":
		switch m.callSt {
		case "dialing":
			return `+CLCC: 1,0,3,0,0,"",129`, nil
		case "ringing":
			return `+CLCC: 1,0,2,0,0,"",129`, nil
		case "active":
			return `+CLCC: 1,0,0,0,0,"",129`, nil
		}
		return "", nil
	case strings.HasPrefix(cmd, "ATD"):
		m.callSt = "dialing"
		m.curCall = strings.TrimSuffix(strings.TrimPrefix(cmd, "ATD"), ";")
		m.events <- Event{Kind: "call", State: "dialing", Number: m.curCall}
		go func() {
			time.Sleep(1500 * time.Millisecond)
			m.mu.Lock()
			m.callSt = "ringing"
			m.mu.Unlock()
			m.events <- Event{Kind: "call", State: "ringing", Number: m.curCall}
			time.Sleep(2500 * time.Millisecond)
			m.mu.Lock()
			m.callSt = "active"
			m.mu.Unlock()
			m.events <- Event{Kind: "call", State: "active", Number: m.curCall}
		}()
		return "", nil
	case cmd == "ATA":
		m.callSt = "active"
		m.events <- Event{Kind: "call", State: "active", Number: m.curCall}
		return "", nil
	case cmd == "ATH" || cmd == "AT+CHUP":
		m.callSt = "ended"
		m.events <- Event{Kind: "call", State: "ended", Number: m.curCall}
		return "", nil
	default:
		return "", nil
	}
}

// ---------------------------------------------------------------------------
// 通用工具
// ---------------------------------------------------------------------------

func encodeUCS2(s string) string {
	r := []rune(s)
	b := make([]byte, 0, len(r)*2)
	for _, c := range r {
		var tmp [2]byte
		binary.BigEndian.PutUint16(tmp[:], uint16(c))
		b = append(b, tmp[:]...)
	}
	return strings.ToUpper(fmt.Sprintf("%x", b))
}

func decodeUCS2IfHex(s string) string {
	s = strings.TrimSpace(s)
	// UCS2 十六进制串：长度偶数且全为 hex
	if len(s)%2 != 0 || len(s) < 4 {
		return s
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return s
		}
	}
	b := make([]byte, len(s)/2)
	for i := 0; i < len(b); i++ {
		hi := hexVal(s[i*2])
		lo := hexVal(s[i*2+1])
		b[i] = byte(hi<<4 | lo)
	}
	r := make([]rune, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		r = append(r, rune(uint16(b[i])<<8|uint16(b[i+1])))
	}
	return string(r)
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return 0
}
