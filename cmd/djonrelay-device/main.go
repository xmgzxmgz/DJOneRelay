// djonrelay-device —— DJOneRelay 模块端隧道客户端
//
// 运行在 4G 模块的嵌入式 Linux 上（busybox 环境，ARM32，内存极小）。
// 主动外连云端服务端，把本机 127.0.0.1 上的业务端口（如 7575 控制面 /
// 7580 音频）经隧道接出去，供手机客户端经云端中转访问。
//
// 配置（均为纯文本文件，一行内容）：
//   $DJONRELAY_HOME/server   服务端地址 host:port
//   $DJONRELAY_HOME/token    本机 Token
//   $DJONRELAY_HOME/ports    要暴露的本地端口，逗号分隔（默认 7575,7580,7590，7590=SOCKS5 蜂窝代理）
package main

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const logMaxBytes = 512 * 1024

// loadPortmap 读 $DJONRELAY_HOME/portmap（可选）。
// 每行格式：云端端口=本地端口，例如 "7575=7575"。
// 用于把云端业务端口映射到模块上不同的本地端口（本地测试也用它避让端口）。
func loadPortmap(p string) map[string]string {
	m := map[string]string{}
	b, err := os.ReadFile(p)
	if err != nil {
		return m
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if kv := strings.SplitN(line, "=", 2); len(kv) == 2 {
			m[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
		}
	}
	return m
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func readTrim(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func capLog(p string) {
	if st, err := os.Stat(p); err == nil && st.Size() > logMaxBytes {
		// 就地截断，保持 inode，正在追加的 fd 继续有效
		_ = os.Truncate(p, 0)
	}
}

func readLine(br *bufio.Reader) (string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func main() {
	base := envOr("DJONRELAY_HOME", "/data/djonrelay")
	_ = os.MkdirAll(base+"/log", 0o755)
	logPath := base + "/log/device.log"
	if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(f)
	}
	capLog(logPath)
	log.Printf("==== djonrelay-device 启动，home=%s pid=%d ====", base, os.Getpid())
	// 单实例锁
	lockPath := base + "/.device.pid"
	if old := readTrim(lockPath); old != "" {
		if pid, err := strconv.Atoi(old); err == nil {
			// kill -0 探活
			if p, err := os.FindProcess(pid); err == nil {
				if err := p.Signal(syscall.Signal(0)); err == nil {
					log.Printf("已有实例 pid=%d 在跑，退出", pid)
					return
				}
			}
		}
	}
	_ = os.WriteFile(lockPath, []byte(strconv.Itoa(os.Getpid())), 0o644)
	defer os.Remove(lockPath)

	// 优雅退出
	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigc
		os.Remove(lockPath)
		os.Exit(0)
	}()

	server := readTrim(base + "/server")
	token := readTrim(base + "/token")
	ports := readTrim(base + "/ports")
	if ports == "" {
		ports = "7575,7580,7590"
	}

	for {
		capLog(logPath)
		if server == "" || token == "" {
			log.Printf("缺少 server/token 配置，10 秒后重试")
			time.Sleep(10 * time.Second)
			// 允许运行期改配置
			server = readTrim(base + "/server")
			token = readTrim(base + "/token")
			continue
		}
		runOnce(server, token, ports, base)
		log.Printf("隧道退出，5 秒后重连")
		time.Sleep(5 * time.Second)
	}
}

func runOnce(server, token, ports, base string) {
	portmap := loadPortmap(base + "/portmap")
	var d net.Dialer
	d.Timeout = 10 * time.Second
	conn, err := d.Dial("tcp", server)
	if err != nil {
		log.Printf("连不上 %s: %v", server, err)
		return
	}
	defer conn.Close()

	br := bufio.NewReader(conn)
	fmt.Fprintf(conn, "DEVICE %s\n", token)
	line, err := readLine(br)
	if err != nil || !strings.HasPrefix(line, "OK") {
		log.Printf("认证失败: %q", line)
		return
	}
	log.Printf("已连接 %s", server)

	var wmu sync.Mutex
	writeLine := func(s string) error {
		wmu.Lock()
		defer wmu.Unlock()
		_, err := conn.Write([]byte(s))
		return err
	}
	writeData := func(id uint64, b []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		if _, err := fmt.Fprintf(conn, "DATA %d %d\n", id, len(b)); err != nil {
			return err
		}
		_, err = conn.Write(b)
		return err
	}
	writeClose := func(id uint64) error {
		return writeLine(fmt.Sprintf("CLOSE %d\n", id))
	}

	var smu sync.Mutex
	sess := map[uint64]net.Conn{}
	closeSess := func(id uint64) {
		smu.Lock()
		c := sess[id]
		delete(sess, id)
		smu.Unlock()
		if c != nil {
			_ = c.Close()
		}
	}
	closeAll := func() {
		smu.Lock()
		all := make([]net.Conn, 0, len(sess))
		for _, c := range sess {
			all = append(all, c)
		}
		sess = map[uint64]net.Conn{}
		smu.Unlock()
		for _, c := range all {
			_ = c.Close()
		}
	}
	defer closeAll()

	// 心跳保活
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if writeLine("PING\n") != nil {
					return
				}
			}
		}
	}()

	for {
		header, err := readLine(br)
		if err != nil {
			log.Printf("连接断开: %v", err)
			return
		}
		f := strings.Fields(header)
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "OPEN":
			if len(f) != 3 {
				continue
			}
			id, e1 := strconv.ParseUint(f[1], 10, 64)
			port, e2 := strconv.Atoi(f[2])
			if e1 != nil || e2 != nil {
				continue
			}
			if mapped, ok := portmap[f[2]]; ok {
				port, _ = strconv.Atoi(mapped)
			}
			local, derr := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 3*time.Second)
			if derr != nil {
				log.Printf("连本地端口 %d 失败: %v", port, derr)
				_ = writeClose(id)
				continue
			}
			log.Printf("OPEN %d -> 本地 %d", id, port)
			smu.Lock()
			sess[id] = local
			smu.Unlock()
			go func(id uint64, local net.Conn) {
				buf := make([]byte, 16*1024)
				for {
					n, rerr := local.Read(buf)
					if n > 0 {
						if werr := writeData(id, buf[:n]); werr != nil {
							log.Printf("会话 %d 上行写入失败: %v", id, werr)
							break
						}
					}
					if rerr != nil {
						break
					}
				}
				_ = writeClose(id)
				closeSess(id)
			}(id, local)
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
			if _, err := io.ReadFull(br, buf); err != nil {
				log.Printf("读 DATA 体失败: %v", err)
				return
			}
			smu.Lock()
			c := sess[id]
			smu.Unlock()
			if c == nil {
				_ = writeClose(id)
				continue
			}
			if _, err := c.Write(buf); err != nil {
				_ = writeClose(id)
				closeSess(id)
			}
		case "CLOSE":
			if len(f) != 2 {
				continue
			}
			id, err := strconv.ParseUint(f[1], 10, 64)
			if err != nil {
				continue
			}
			closeSess(id)
		case "PONG":
			// 心跳回应
		default:
			// 未知帧忽略
		}
	}
}
