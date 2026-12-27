package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	wsOpText   byte = 0x1
	wsOpBinary byte = 0x2
	wsOpClose  byte = 0x8
	wsOpPing   byte = 0x9
	wsOpPong   byte = 0xA

	maxIncomingPayload = 4096
	wsWriteTimeout     = 5 * time.Second
)

type wsConn struct {
	conn    net.Conn
	r       *bufio.Reader
	writeMu sync.Mutex
	closed  sync.Once
}

func upgradeWebSocket(w http.ResponseWriter, r *http.Request, allowedOrigins map[string]struct{}) (*wsConn, error) {
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if _, ok := allowedOrigins[origin]; !ok {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return nil, errors.New("origin not allowed")
		}
	}
	if !headerContainsToken(r.Header, "Connection", "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") ||
		strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		http.Error(w, "invalid websocket upgrade request", http.StatusBadRequest)
		return nil, errors.New("invalid websocket headers")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	rawKey, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(rawKey) != 16 {
		http.Error(w, "invalid Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("invalid websocket key")
	}

	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, err
	}

	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	_, err = fmt.Fprintf(brw,
		"HTTP/1.1 101 Switching Protocols\r\n"+
			"Upgrade: websocket\r\n"+
			"Connection: Upgrade\r\n"+
			"Sec-WebSocket-Accept: %s\r\n\r\n",
		accept,
	)
	if err == nil {
		err = brw.Flush()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &wsConn{conn: conn, r: brw.Reader}, nil
}

func headerContainsToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var hdr [10]byte
	hdr[0] = 0x80 | opcode
	n := len(payload)
	hdrLen := 2
	switch {
	case n < 126:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}

	if err := c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout)); err != nil {
		return err
	}
	if _, err := c.conn.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.conn.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func (c *wsConn) writeText(p []byte) error   { return c.writeFrame(wsOpText, p) }
func (c *wsConn) writeBinary(p []byte) error { return c.writeFrame(wsOpBinary, p) }

func (c *wsConn) writeClose(code uint16) {
	var payload [2]byte
	binary.BigEndian.PutUint16(payload[:], code)
	_ = c.writeFrame(wsOpClose, payload[:])
}

func (c *wsConn) close() {
	c.closed.Do(func() {
		_ = c.conn.Close()
	})
}

// proto.Splice waits for both half-closes; actively reading the client socket ensures a
// disconnect during silence triggers immediate teardown instead of leaking a tunnel.
func (c *wsConn) readUntilClose() {
	defer c.close()
	var hdr [2]byte
	var maskKey [4]byte

	for {
		if _, err := io.ReadFull(c.r, hdr[:]); err != nil {
			return
		}
		fin := hdr[0]&0x80 != 0
		rsv := hdr[0] & 0x70
		opcode := hdr[0] & 0x0F
		masked := hdr[1]&0x80 != 0
		payloadLen := uint64(hdr[1] & 0x7F)
		switch payloadLen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.r, ext[:]); err != nil {
				return
			}
			payloadLen = uint64(binary.BigEndian.Uint16(ext[:]))
			if payloadLen < 126 {
				c.writeClose(1002)
				return
			}
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.r, ext[:]); err != nil {
				return
			}
			payloadLen = binary.BigEndian.Uint64(ext[:])
			if payloadLen <= 65535 {
				c.writeClose(1002)
				return
			}
		}
		isControl := opcode >= 0x8
		if rsv != 0 || !masked || payloadLen > maxIncomingPayload || (isControl && (!fin || payloadLen > 125)) {
			c.writeClose(1002)
			return
		}
		if _, err := io.ReadFull(c.r, maskKey[:]); err != nil {
			return
		}
		payload := make([]byte, payloadLen)
		if payloadLen > 0 {
			if _, err := io.ReadFull(c.r, payload); err != nil {
				return
			}
			for i := range payload {
				payload[i] ^= maskKey[i&3]
			}
		}
		switch opcode {
		case wsOpClose:
			if len(payload) == 1 {
				c.writeClose(1002)
				return
			}
			if len(payload) >= 2 {
				code := binary.BigEndian.Uint16(payload[:2])
				if !validCloseCode(code) {
					c.writeClose(1002)
					return
				}
			}
			c.writeClose(1000)
			return
		case wsOpPing:
			if err := c.writeFrame(wsOpPong, payload); err != nil {
				return
			}
		case wsOpPong, 0x0, wsOpText, wsOpBinary:
		default:
			c.writeClose(1002)
			return
		}
	}
}

func validCloseCode(code uint16) bool {
	if code >= 3000 && code <= 4999 {
		return true
	}
	switch code {
	case 1000, 1001, 1002, 1003, 1007, 1008, 1009, 1010, 1011, 1012, 1013, 1014:
		return true
	default:
		return false
	}
}
