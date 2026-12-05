package controllers

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// wsConn is a minimal WebSocket connection (server side).
type wsConn struct {
	conn net.Conn
	bufr *bufio.Reader
}

func upgradeWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		!strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		return nil, fmt.Errorf("missing websocket upgrade headers")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		return nil, fmt.Errorf("missing Sec-WebSocket-Key")
	}
	h := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(h[:])

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return nil, fmt.Errorf("hijacking not supported")
	}
	conn, bufrw, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\n"+
		"Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept); err != nil {
		conn.Close()
		return nil, err
	}
	return &wsConn{conn: conn, bufr: bufrw.Reader}, nil
}

// WriteText sends an unmasked text frame.
func (c *wsConn) WriteText(text string) error {
	payload := []byte(text)
	header := []byte{0x81}
	switch {
	case len(payload) < 126:
		header = append(header, byte(len(payload)))
	case len(payload) < 65536:
		header = append(header, 126, byte(len(payload)>>8), byte(len(payload)))
	default:
		header = append(header, 127,
			0, 0, 0, 0,
			byte(len(payload)>>24), byte(len(payload)>>16), byte(len(payload)>>8), byte(len(payload)))
	}
	_, err := c.conn.Write(append(header, payload...))
	return err
}

// ReadLoop reads client frames, answers pings and stops on close.
func (c *wsConn) ReadLoop() {
	for {
		header := make([]byte, 2)
		if _, err := io.ReadFull(c.bufr, header); err != nil {
			return
		}
		opcode := header[0] & 0x0f
		masked := header[1]&0x80 != 0
		length := int64(header[1] & 0x7f)
		switch length {
		case 126:
			b := make([]byte, 2)
			if _, err := io.ReadFull(c.bufr, b); err != nil {
				return
			}
			length = int64(b[0])<<8 | int64(b[1])
		case 127:
			b := make([]byte, 8)
			if _, err := io.ReadFull(c.bufr, b); err != nil {
				return
			}
			for _, v := range b {
				length = length<<8 | int64(v)
			}
		}
		var mask []byte
		if masked {
			mask = make([]byte, 4)
			if _, err := io.ReadFull(c.bufr, mask); err != nil {
				return
			}
		}
		if length > 1<<24 {
			return
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(c.bufr, payload); err != nil {
			return
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch opcode {
		case 0x8: // close
			return
		case 0x9: // ping -> pong
			_ = c.WriteFrame(0xA, payload)
		}
		if header[0]&0x80 == 0 { // drop fragmented frames (no continuation support)
			continue
		}
	}
}

// WriteFrame sends an arbitrary control frame.
func (c *wsConn) WriteFrame(opcode byte, payload []byte) error {
	header := []byte{0x80 | opcode, byte(len(payload))}
	_, err := c.conn.Write(append(header, payload...))
	return err
}

func (c *wsConn) Close() error { return c.conn.Close() }
