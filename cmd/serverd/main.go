// serverd —— DJOneRelay 云端中转服务端
//
// 职责：
//   1. 接受模块端的反向隧道连接（模块在 4G CGNAT 后，只能主动外连）
//   2. 按 Token 把"手机客户端"的连接转发到对应模块的本地端口
//   3. 提供 Token 管理 API、Token 回查，并托管 /payload（刷机载荷）与 /flash（网页直刷）
//
// 线路协议见 docs/PROTOCOL.md。
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"djonrelay/internal/ws"
)

// ---------------------------------------------------------------------------
// Token 存储：deviceID -> token，JSON 落盘
// ---------------------------------------------------------------------------

type TokenStore struct {
	mu     sync.Mutex
	path   string
	tokens map[string]string
}

func NewTokenStore(path string) *TokenStore {
	s := &TokenStore{path: path, tokens: map[string]string{}}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &s.tokens)
	}
	return s
}

func (s *TokenStore) getOrCreate(deviceID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.tokens[deviceID]; ok {
		return t
	}
	buf := make([]byte, 18)
	_, _ = rand.Read(buf)
	t := hex.EncodeToString(buf)
	s.tokens[deviceID] = t
	if b, err := json.MarshalIndent(s.tokens, "", "  "); err == nil {
		_ = os.WriteFile(s.path, b, 0o600)
	}
	return t
}

func (s *TokenStore) lookup(deviceID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[deviceID]
	return t, ok
}

func (s *TokenStore) deviceByToken(token string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, t := range s.tokens {
		if t == token {
			return id, true
		}
	}
	return "", false
}

// ---------------------------------------------------------------------------
// Hub：在线模块表
// ---------------------------------------------------------------------------

type Session struct {
	id       uint64
	port     int
	client   clientConn
	socksEat int // SOCKS 透传：吞掉模块侧回显的握手应答字节数（2+2）
}

// clientConn —— 客户端侧连接的最小接口（裸 TCP 或 WS 适配器都能满足）
type clientConn interface {
	io.Writer
	Close() error
}

type Device struct {
	token string
	conn  net.Conn
	br    *bufio.Reader
	wmu   sync.Mutex
	smu   sync.Mutex
	sess  map[uint64]*Session
	next  uint64
}

func (d *Device) writeLine(s string) error {
	d.wmu.Lock()
	defer d.wmu.Unlock()
	_, err := d.conn.Write([]byte(s))
	return err
}

func (d *Device) writeData(id uint64, data []byte) error {
	d.wmu.Lock()
	defer d.wmu.Unlock()
	if _, err := fmt.Fprintf(d.conn, "DATA %d %d\n", id, len(data)); err != nil {
		return err
	}
	_, err := d.conn.Write(data)
	return err
}

func (d *Device) writeClose(id uint64) error {
	return d.writeLine(fmt.Sprintf("CLOSE %d\n", id))
}

func (d *Device) addSession(s *Session) {
	d.smu.Lock()
	d.sess[s.id] = s
	d.smu.Unlock()
}

func (d *Device) getSession(id uint64) *Session {
	d.smu.Lock()
	defer d.smu.Unlock()
	return d.sess[id]
}

func (d *Device) dropSession(id uint64) {
	d.smu.Lock()
	s := d.sess[id]
	delete(d.sess, id)
	d.smu.Unlock()
	if s != nil {
		_ = s.client.Close()
	}
}

// closeAll 模块掉线/被顶替时：断隧道连接 + 断开所有客户端
func (d *Device) closeAll() {
	d.smu.Lock()
	all := make([]*Session, 0, len(d.sess))
	for _, s := range d.sess {
		all = append(all, s)
	}
	d.sess = map[uint64]*Session{}
	d.smu.Unlock()
	_ = d.conn.Close()
	for _, s := range all {
		_ = s.client.Close()
	}
}

type Hub struct {
	mu      sync.Mutex
	devices map[string]*Device // token -> device
}

func (h *Hub) register(d *Device) (old *Device) {
	h.mu.Lock()
	defer h.mu.Unlock()
	old = h.devices[d.token]
	h.devices[d.token] = d
	return old
}

func (h *Hub) unregister(d *Device) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.devices[d.token] == d {
		delete(h.devices, d.token)
	}
}

func (h *Hub) byToken(token string) *Device {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.devices[token]
}

// ---------------------------------------------------------------------------
// 模块侧连接处理
// ---------------------------------------------------------------------------

func readLine(br *bufio.Reader) (string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func handleDeviceConn(hub *Hub, store *TokenStore, conn net.Conn) {
	br := bufio.NewReader(conn)
	line, err := readLine(br)
	if err != nil {
		_ = conn.Close()
		return
	}
	f := strings.Fields(line)
	if len(f) != 2 || f[0] != "DEVICE" {
		fmt.Fprint(conn, "ERR usage: DEVICE <token>\n")
		_ = conn.Close()
		return
	}
	deviceID, ok := store.deviceByToken(f[1])
	if !ok {
		fmt.Fprint(conn, "ERR unknown token\n")
		_ = conn.Close()
		return
	}
	fmt.Fprint(conn, "OK\n")

	d := &Device{token: f[1], conn: conn, br: br, sess: map[uint64]*Session{}}
	if old := hub.register(d); old != nil {
		log.Printf("[device %s] 被新连接顶替，断开旧隧道", deviceID)
		old.closeAll()
	}
	log.Printf("[device %s] 已上线", deviceID)
	d.serve(deviceID)
	log.Printf("[device %s] 已离线", deviceID)
}

func (d *Device) serve(deviceID string) {
	for {
		header, err := readLine(d.br)
		if err != nil {
			return
		}
		f := strings.Fields(header)
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "DATA":
			if len(f) != 3 {
				return
			}
			id, e1 := strconv.ParseUint(f[1], 10, 64)
			n, e2 := strconv.Atoi(f[2])
			if e1 != nil || e2 != nil || n < 0 || n > 4<<20 {
				return
			}
			buf := make([]byte, n)
			if _, err := io.ReadFull(d.br, buf); err != nil {
				return
			}
			s := d.getSession(id)
			if s == nil {
				_ = d.writeClose(id)
				continue
			}
			if s.socksEat > 0 {
				eat := n
				if eat > s.socksEat {
					eat = s.socksEat
				}
				s.socksEat -= eat
				buf = buf[eat:]
				n -= eat
			}
			if n > 0 {
				if _, err := s.client.Write(buf); err != nil {
					log.Printf("[device %s] 会话 %d 客户端写入失败: %v", deviceID, id, err)
					_ = d.writeClose(id)
					d.dropSession(id)
				}
			}
		case "CLOSE":
			if len(f) != 2 {
				return
			}
			id, err := strconv.ParseUint(f[1], 10, 64)
			if err != nil {
				return
			}
			d.dropSession(id)
		case "PING":
			_ = d.writeLine("PONG\n")
		default:
			// 未知帧忽略，保持向前兼容
		}
	}
}

// ---------------------------------------------------------------------------
// 手机/网页客户端侧连接处理
// ---------------------------------------------------------------------------

func (hub *Hub) handleClientConn(port int, c net.Conn) {
	// 注意：本函数建立会话后即返回，客户端 conn 的生命周期交给
	// dropSession（pump 退出 / serve 收到 CLOSE / 模块掉线 closeAll）管理，
	// 不能在这里 defer c.Close()，否则会话刚建立就被关闭。
	br := bufio.NewReader(c)
	// 嗅探首字节：'C' = 传统 CLIENT 行认证；0x05 = SOCKS5（user/pass 携带 token）
	first := make([]byte, 1)
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.ReadFull(br, first); err != nil {
		_ = c.Close()
		return
	}
	c.SetReadDeadline(time.Time{})

	var token string
	var consumed []byte

	if first[0] == 0x05 {
		// ---- SOCKS5 透传模式：从 user/pass 里验 token，其余字节原样转发 ----
		nm := make([]byte, 1)
		if _, err := io.ReadFull(br, nm); err != nil {
			_ = c.Close()
			return
		}
		methods := make([]byte, nm[0])
		if _, err := io.ReadFull(br, methods); err != nil {
			_ = c.Close()
			return
		}
		if !bytes.Contains(methods, []byte{2}) {
			_ = c.Close() // 不支持用户名认证，无法携带 token
			return
		}
		// 服务端直接应答方法选择，让客户端把 user/pass 发过来
		if _, err := c.Write([]byte{5, 2}); err != nil {
			_ = c.Close()
			return
		}
		ver := make([]byte, 1)
		ulen := make([]byte, 1)
		if _, err := io.ReadFull(br, ver); err != nil {
			_ = c.Close()
			return
		}
		if _, err := io.ReadFull(br, ulen); err != nil {
			_ = c.Close()
			return
		}
		user := make([]byte, ulen[0])
		if _, err := io.ReadFull(br, user); err != nil {
			_ = c.Close()
			return
		}
		plen := make([]byte, 1)
		if _, err := io.ReadFull(br, plen); err != nil {
			_ = c.Close()
			return
		}
		pass := make([]byte, plen[0])
		if _, err := io.ReadFull(br, pass); err != nil {
			_ = c.Close()
			return
		}
		token = string(user)
		if hub.byToken(token) == nil {
			c.Write([]byte{1, 1}) // 认证失败
			_ = c.Close()
			return
		}
		if _, err := c.Write([]byte{1, 0}); err != nil {
			_ = c.Close()
			return
		}
		// 问候 + 认证字节都回放给模块（agent 会再验一次同值 token，
		// 其 05 02 / 01 00 应答由 socksEat 吞掉，不重复发给客户端）
		consumed = append(consumed, first[0], nm[0])
		consumed = append(consumed, methods...)
		consumed = append(consumed, ver[0], ulen[0])
		consumed = append(consumed, user...)
		consumed = append(consumed, plen[0])
		consumed = append(consumed, pass...)
	} else {
		rest, err := readLine(br)
		if err != nil {
			_ = c.Close()
			return
		}
		line := string(first) + rest
		f := strings.Fields(line)
		if len(f) != 2 || f[0] != "CLIENT" {
			fmt.Fprint(c, "ERR usage: CLIENT <token>\n")
			_ = c.Close()
			return
		}
		token = f[1]
	}

	d := hub.byToken(token)
	if d == nil {
		fmt.Fprint(c, "ERR device offline\n")
		_ = c.Close()
		return
	}

	d.smu.Lock()
	d.next++
	s := &Session{id: d.next, port: port, client: c}
	d.sess[s.id] = s
	d.smu.Unlock()

	if err := d.writeLine(fmt.Sprintf("OPEN %d %d\n", s.id, port)); err != nil {
		fmt.Fprint(c, "ERR device offline\n")
		d.dropSession(s.id)
		return
	}
	log.Printf("[client port=%d] 会话 %d -> 模块 %s", port, s.id, token)

	// SOCKS5 模式：不回 OK 行（握手字节由 agent 应答）；CLIENT 行模式必须回 OK
	if len(consumed) > 0 {
		s.socksEat = 4
		if err := d.writeData(s.id, consumed); err != nil {
			d.dropSession(s.id)
			return
		}
	} else {
		fmt.Fprint(c, "OK\n")
	}

	// 客户端 -> 模块（继续用 br，避免 bufio 缓冲区丢数据）
	go func() {
		buf := make([]byte, 16*1024)
		for {
			n, rerr := br.Read(buf)
			if n > 0 {
				if werr := d.writeData(s.id, buf[:n]); werr != nil {
					break
				}
			}
			if rerr != nil {
				break
			}
		}
		_ = d.writeClose(s.id)
		d.dropSession(s.id)
	}()
	// 模块 -> 客户端由 Device.serve 的 DATA 分支处理
}

func listenDevice(addr string, hub *Hub, store *TokenStore) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("设备隧道监听 %s 失败: %v", addr, err)
	}
	log.Printf("设备隧道监听 %s", addr)
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Printf("accept: %v", err)
			continue
		}
		go handleDeviceConn(hub, store, c)
	}
}

func listenClient(port int, hub *Hub) {
	addr := ":" + strconv.Itoa(port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("业务端口 %s 监听失败: %v", addr, err)
	}
	log.Printf("业务端口监听 %s", addr)
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Printf("accept: %v", err)
			continue
		}
		go hub.handleClientConn(port, c)
	}
}

// ---------------------------------------------------------------------------
// WebSocket 网关（浏览器客户端用）：/ws/<port>?token=...
//   控制面端口（非音频端口）：每条 WS text 消息 = 一行 JSON（网关补 \n）
//   音频端口：WS binary 消息 = 原样 PCM 字节
// ---------------------------------------------------------------------------

type lineWriter struct {
	ws  *ws.Conn
	buf []byte
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			break
		}
		line := l.buf[:i]
		l.buf = l.buf[i+1:]
		if err := l.ws.WriteMessage(ws.OpText, line); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (l *lineWriter) Close() error { return l.ws.Close() }

type rawWS struct{ ws *ws.Conn }

func (r *rawWS) Write(p []byte) (int, error) {
	if err := r.ws.WriteMessage(ws.OpBin, p); err != nil {
		return 0, err
	}
	return len(p), nil
}
func (r *rawWS) Close() error { return r.ws.Close() }

func (hub *Hub) handleWS(audioPort int, w http.ResponseWriter, r *http.Request) {
	// 路径：/ws/<port>
	port, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/ws/"))
	if err != nil || port <= 0 {
		http.Error(w, "bad port", http.StatusBadRequest)
		return
	}
	token := r.URL.Query().Get("token")
	d := hub.byToken(token)
	if d == nil {
		http.Error(w, "ERR invalid token or device offline", http.StatusUnauthorized)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	wsc, err := ws.Upgrade(conn, brw.Reader, r.Header)
	if err != nil {
		_ = conn.Close()
		return
	}
	wsc.SetUnderlying(conn)

	var cc clientConn
	if port == audioPort {
		cc = &rawWS{ws: wsc}
	} else {
		cc = &lineWriter{ws: wsc}
	}

	d.smu.Lock()
	d.next++
	s := &Session{id: d.next, port: port, client: cc}
	d.sess[s.id] = s
	d.smu.Unlock()

	if err := d.writeLine(fmt.Sprintf("OPEN %d %d\n", s.id, port)); err != nil {
		d.dropSession(s.id)
		return
	}
	log.Printf("[ws port=%d] 会话 %d -> 模块", port, s.id)

	// WS → 模块
	go func() {
		defer d.dropSession(s.id)
		for {
			msg, err := wsc.ReadMessage()
			if err != nil {
				return
			}
			payload := msg.Data
			if port != audioPort {
				payload = bytes.TrimRight(payload, "\r\n")
				payload = append(payload, '\n')
			}
			if len(payload) > 0 {
				if werr := d.writeData(s.id, payload); werr != nil {
					return
				}
			}
		}
	}()
	// 模块 → WS 由 Device.serve 的 DATA 分支经 cc 写出
}

// ---------------------------------------------------------------------------
// HTTP：Token API + 静态托管
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	listen := flag.String("listen", ":19000", "模块反向隧道监听地址")
	portsFlag := flag.String("ports", "7575,7580,7590", "对外业务端口（逗号分隔，对应模块本地端口）")
	httpAddr := flag.String("http", ":8443", "API/网页监听地址")
	certFile := flag.String("cert", "", "TLS 证书（可选，启用 HTTPS）")
	keyFile := flag.String("key", "", "TLS 私钥")
	tokenFile := flag.String("tokens", "tokens.json", "Token 存储文件")
	payloadDir := flag.String("payload-dir", "payload", "载荷静态目录（/payload/）")
	webDir := flag.String("web-dir", "web", "网页直刷静态目录（/flash/）")
	consoleDir := flag.String("console-dir", "web/console", "Web 客户端静态目录（/app/）")
	audioPort := flag.Int("audio-port", 7580, "音频业务端口（WS 网关按它切换二进制透传）")
	flag.Parse()

	store := NewTokenStore(*tokenFile)
	hub := &Hub{devices: map[string]*Device{}}

	go listenDevice(*listen, hub, store)
	for _, ps := range strings.Split(*portsFlag, ",") {
		port, err := strconv.Atoi(strings.TrimSpace(ps))
		if err != nil {
			log.Fatalf("非法端口 %q", ps)
		}
		go listenClient(port, hub)
	}

	mux := http.NewServeMux()

	// 预注册 / 回查 token：POST {"deviceId": "..."}
	mux.HandleFunc("/api/token", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			DeviceID string `json:"deviceId"`
		}
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.DeviceID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "需要 deviceId"})
			return
		}
		token := store.getOrCreate(body.DeviceID)
		writeJSON(w, http.StatusOK, map[string]any{
			"deviceId": body.DeviceID,
			"token":    token,
			"online":   hub.byToken(token) != nil,
		})
	})

	// 回查：GET /api/device/<id>
	mux.HandleFunc("/api/device/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/device/")
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "需要 deviceId"})
			return
		}
		token, ok := store.lookup(id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "未注册的设备"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deviceId": id, "token": token, "online": hub.byToken(token) != nil})
	})

	// 在线设备列表
	mux.HandleFunc("/api/devices", func(w http.ResponseWriter, r *http.Request) {
		store.mu.Lock()
		all := make([]map[string]any, 0, len(store.tokens))
		for id, t := range store.tokens {
			all = append(all, map[string]any{"deviceId": id, "token": t, "online": hub.byToken(t) != nil})
		}
		store.mu.Unlock()
		writeJSON(w, http.StatusOK, all)
	})

	// 刷机上报（日志用途，方便运营侧核对）
	mux.HandleFunc("/api/flash/report", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		log.Printf("[flash] %v", body)
		writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
	})

	mux.Handle("/payload/", http.StripPrefix("/payload/", http.FileServer(http.Dir(*payloadDir))))
	mux.Handle("/flash/", http.StripPrefix("/flash/", http.FileServer(http.Dir(*webDir))))
	mux.Handle("/app/", http.StripPrefix("/app/", http.FileServer(http.Dir(*consoleDir))))
	mux.HandleFunc("/ws/", func(w http.ResponseWriter, r *http.Request) {
		hub.handleWS(*audioPort, w, r)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/flash/", http.StatusFound)
	})

	srv := &http.Server{Addr: *httpAddr, Handler: mux}
	log.Printf("HTTP/API 监听 %s（payload=%s web=%s）", *httpAddr, *payloadDir, *webDir)
	var err error
	if *certFile != "" && *keyFile != "" {
		err = srv.ListenAndServeTLS(*certFile, *keyFile)
	} else {
		err = srv.ListenAndServe()
	}
	if err != nil {
		log.Fatal(err)
	}
}
