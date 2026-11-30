// Package ws —— 极简 RFC6455 WebSocket 服务端实现（零第三方依赖）。
//
// 只覆盖 serverd 网关需要的能力：服务端 Upgrade、收发 text/binary 帧、
// Ping/Pong、Close。不做压缩扩展；单帧最大 1MiB。
package ws

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"time"
)

const GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

var ErrClosed = errors.New("ws: closed")

const (
	OpCont  = 0x0
	OpText  = 0x1
	OpBin   = 0x2
	OpClose = 0x8
	OpPing  = 0x9
	OpPong  = 0xA
)

type Conn struct {
	c   net.Conn
	br  *bufio.Reader
	wmu chan struct{}
}

// Upgrade 校验 Upgrade 头并完成握手。
func Upgrade(w io.Writer, r *bufio.Reader, header map[string][]string) (*Conn, error) {
	key := ""
	for k, vs := range header {
		if strings.EqualFold(k, "Sec-WebSocket-Key") && len(vs) > 0 {
			key = vs[0]
		}
	}
	if key == "" {
		// 也可能头部已被上游解析为规范形式
		if vs, ok := header["Sec-Websocket-Key"]; ok && len(vs) > 0 {
			key = vs[0]
		}
	}
	if key == "" {
		return nil, errors.New("ws: 缺少 Sec-WebSocket-Key")
	}
	h := sha1.Sum([]byte(key + GUID))
	accept := base64.StdEncoding.EncodeToString(h[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := w.Write([]byte(resp)); err != nil {
		return nil, err
	}
	// 从 r 读剩余（Upgrade 后通常无残留 body）
	return &Conn{br: r, wmu: make(chan struct{}, 1)}, nil
}

// Wrap 用于握手已在别处完成的场景（自建 net.Conn）。
func Wrap(c net.Conn) *Conn {
	return &Conn{c: c, br: bufio.NewReaderSize(c, 8192), wmu: make(chan struct{}, 1)}
}

func (c *Conn) SetUnderlying(nc net.Conn) { c.c = nc }

func (c *Conn) writeFrame(op byte, payload []byte) error {
	c.wmu <- struct{}{}
	defer func() { <-c.wmu }()
	h := make([]byte, 0, 10)
	h = append(h, 0x80|op) // FIN + op
	n := len(payload)
	switch {
	case n < 126:
		h = append(h, byte(n))
	case n < 65536:
		h = append(h, 126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		h = append(h, 127)
		h = append(h, ext[:]...)
	}
	if _, err := c.c.Write(h); err != nil {
		return err
	}
	_, err := c.c.Write(payload)
	return err
}

// WriteMessage 发送 text/binary 帧。
func (c *Conn) WriteMessage(op byte, payload []byte) error {
	return c.writeFrame(op, payload)
}

type Message struct {
	Op    byte
	Data  []byte
}

// ReadMessage 读下一条数据消息；自动处理 Ping（回 Pong）与 Close。
func (c *Conn) ReadMessage() (Message, error) {
	for {
		op, payload, err := c.readFrame()
		if err != nil {
			return Message{}, err
		}
		switch op {
		case OpPing:
			_ = c.writeFrame(OpPong, payload)
		case OpPong, OpCont:
			// 忽略（我们不用分片）
		case OpClose:
			_ = c.writeFrame(OpClose, payload)
			return Message{}, ErrClosed
		case OpText, OpBin:
			return Message{Op: op, Data: payload}, nil
		}
	}
}

func (c *Conn) readFrame() (byte, []byte, error) {
	h := make([]byte, 2)
	if _, err := io.ReadFull(c.br, h); err != nil {
		return 0, nil, err
	}
	op := h[0] & 0x0f
	masked := h[1]&0x80 != 0
	n := uint64(h[1] & 0x7f)
	switch n {
	case 126:
		ext := make([]byte, 2)
		if _, err := io.ReadFull(c.br, ext); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(ext))
	case 127:
		ext := make([]byte, 8)
		if _, err := io.ReadFull(c.br, ext); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(ext)
	}
	if n > 1<<20 {
		return 0, nil, errors.New("ws: 帧过大")
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return op, payload, nil
}

func (c *Conn) Close() error {
	_ = c.writeFrame(OpClose, []byte{})
	return c.c.Close()
}

func (c *Conn) SetReadDeadline(t time.Time) error { return c.c.SetReadDeadline(t) }
