// Package ws provides a zero-dependency RFC 6455 WebSocket client and server over Go stdlib networking.
package ws

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	wsMagicGUID      = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	handshakeTimeout = 15 * time.Second
	writeTimeout     = 15 * time.Second
	readChunkBytes   = 32 * 1024

	// MaxMessageBytes caps a single reassembled WebSocket message (16 MiB).
	MaxMessageBytes = 16 << 20

	// OpcodeText is RFC 6455 text data frame opcode.
	OpcodeText byte = 0x1
	// OpcodeBinary is RFC 6455 binary data frame opcode.
	OpcodeBinary byte = 0x2
)

// Conn is an RFC 6455 WebSocket connection supporting text, binary, ping/pong, and subprotocols.
type Conn struct {
	conn         net.Conn
	br           *bufio.Reader
	serverMode   bool
	subprotocol  string
	writeMu      sync.Mutex
	closeMu      sync.Mutex
	closed       bool
	dlMu         sync.Mutex
	pongTimeout  time.Duration
	pongDeadline time.Time
}

// Subprotocol returns the negotiated Sec-WebSocket-Protocol, if any.
func (c *Conn) Subprotocol() string {
	return c.subprotocol
}

// SetPongTimeout sets the maximum idle duration waiting for peer pong frames.
func (c *Conn) SetPongTimeout(d time.Duration) {
	c.dlMu.Lock()
	defer c.dlMu.Unlock()
	c.pongTimeout = d
	if d > 0 {
		c.pongDeadline = time.Now().Add(d)
		return
	}
	c.pongDeadline = time.Time{}
}

// AcceptHash computes RFC 6455 Sec-WebSocket-Accept for a client key.
func AcceptHash(key string) string {
	h := sha1.Sum([]byte(key + wsMagicGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

func headerContainsToken(values []string, token string) bool {
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func selectSubprotocol(requested, supported []string) string {
	if len(requested) == 0 || len(supported) == 0 {
		return ""
	}
	for _, sup := range supported {
		if headerContainsToken(requested, sup) {
			return sup
		}
	}
	return ""
}

// Upgrade performs a server-side RFC 6455 handshake via http.Hijacker.
// If supportedSubprotocols is non-empty and matches a client-requested protocol, it is echoed back.
func Upgrade(w http.ResponseWriter, r *http.Request, supportedSubprotocols ...string) (*Conn, error) {
	if r.Method != http.MethodGet {
		return nil, errors.New("websocket upgrade requires GET")
	}
	if !headerContainsToken(r.Header.Values("Connection"), "upgrade") ||
		!headerContainsToken(r.Header.Values("Upgrade"), "websocket") {
		return nil, errors.New("missing websocket upgrade headers")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		return nil, errors.New("unsupported Sec-WebSocket-Version")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("response writer does not support hijacking")
	}
	sub := selectSubprotocol(r.Header.Values("Sec-WebSocket-Protocol"), supportedSubprotocols)
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	var resp strings.Builder
	resp.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	resp.WriteString("Upgrade: websocket\r\n")
	resp.WriteString("Connection: Upgrade\r\n")
	resp.WriteString("Sec-WebSocket-Accept: ")
	resp.WriteString(AcceptHash(key))
	resp.WriteString("\r\n")
	if sub != "" {
		resp.WriteString("Sec-WebSocket-Protocol: ")
		resp.WriteString(sub)
		resp.WriteString("\r\n")
	}
	resp.WriteString("\r\n")

	_ = conn.SetWriteDeadline(time.Now().Add(handshakeTimeout))
	if _, err := io.WriteString(conn, resp.String()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})
	return &Conn{conn: conn, br: rw.Reader, serverMode: true, subprotocol: sub}, nil
}

// Dial connects to a ws:// or wss:// endpoint with optional TLS config and HTTP headers.
func Dial(ctx context.Context, rawURL string, tlsCfg *tls.Config, headers map[string]string) (*Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	hostname := u.Hostname()
	if hostname == "" {
		return nil, fmt.Errorf("missing host in websocket URL %q", rawURL)
	}
	port := u.Port()
	switch u.Scheme {
	case "ws":
		if port == "" {
			port = "80"
		}
	case "wss":
		if port == "" {
			port = "443"
		}
	default:
		return nil, fmt.Errorf("unsupported websocket scheme %q", u.Scheme)
	}

	hostPort := net.JoinHostPort(hostname, port)
	dialer := &net.Dialer{Timeout: handshakeTimeout}
	var conn net.Conn
	if u.Scheme == "wss" {
		cfg := &tls.Config{ServerName: hostname, MinVersion: tls.VersionTLS12}
		if tlsCfg != nil {
			cfg = tlsCfg.Clone()
			if cfg.ServerName == "" {
				cfg.ServerName = hostname
			}
		}
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: cfg}).DialContext(ctx, "tcp", hostPort)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", hostPort)
	}
	if err != nil {
		return nil, err
	}

	br, sub, err := performClientHandshake(ctx, conn, u, headers)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &Conn{conn: conn, br: br, subprotocol: sub}, nil
}

func performClientHandshake(ctx context.Context, conn net.Conn, u *url.URL, headers map[string]string) (*bufio.Reader, string, error) {
	var keyRaw [16]byte
	if _, err := rand.Read(keyRaw[:]); err != nil {
		return nil, "", err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyRaw[:])
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}

	var hdrBuf strings.Builder
	for k, v := range headers {
		ck := strings.TrimSpace(k)
		if ck == "" || strings.ContainsAny(ck, "\r\n:") || strings.ContainsAny(v, "\r\n") {
			continue
		}
		fmt.Fprintf(&hdrBuf, "%s: %s\r\n", ck, v)
	}
	reqStr := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n%s\r\n",
		path, u.Host, wsKey, hdrBuf.String(),
	)

	dl := time.Now().Add(handshakeTimeout)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer func() {
		stopCancel()
		_ = conn.SetDeadline(time.Time{})
	}()

	if _, err := io.WriteString(conn, reqStr); err != nil {
		return nil, "", err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return nil, "", err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, "", fmt.Errorf("websocket handshake failed with HTTP %d", resp.StatusCode)
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != AcceptHash(wsKey) {
		return nil, "", errors.New("websocket handshake invalid Sec-WebSocket-Accept")
	}
	return br, strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Protocol")), nil
}

// WriteText sends an RFC 6455 text frame.
func (c *Conn) WriteText(data []byte) error {
	return c.writeFrame(OpcodeText, data)
}

// WriteBinary sends an RFC 6455 binary frame.
func (c *Conn) WriteBinary(data []byte) error {
	return c.writeFrame(OpcodeBinary, data)
}

// WritePing sends an RFC 6455 ping control frame.
func (c *Conn) WritePing(data []byte) error {
	return c.writeFrame(0x9, data)
}

func (c *Conn) writeFrame(opcode byte, payload []byte) error {
	if (opcode&0x08) != 0 && len(payload) > 125 {
		return fmt.Errorf("control frame too large: %d", len(payload))
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	maskBit := byte(0x80)
	if c.serverMode {
		maskBit = 0
	}
	n := len(payload)
	hdrLen := 2
	switch {
	case n < 126:
		hdr[1] = maskBit | byte(n)
	case n <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}
	var mask [4]byte
	if !c.serverMode {
		if _, err := rand.Read(mask[:]); err != nil {
			return err
		}
		copy(hdr[hdrLen:hdrLen+4], mask[:])
		hdrLen += 4
	}
	frame := make([]byte, hdrLen+n)
	copy(frame[:hdrLen], hdr[:hdrLen])
	if n > 0 {
		dst := frame[hdrLen:]
		copy(dst, payload)
		if !c.serverMode {
			for i := range dst {
				dst[i] ^= mask[i%4]
			}
		}
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := c.conn.Write(frame)
	return err
}

func (c *Conn) effectiveReadDeadlineLocked(ctx context.Context) time.Time {
	dl, hasCtxDL := ctx.Deadline()
	if c.pongTimeout > 0 && !c.pongDeadline.IsZero() {
		if !hasCtxDL || c.pongDeadline.Before(dl) {
			return c.pongDeadline
		}
	}
	if hasCtxDL {
		return dl
	}
	return time.Time{}
}

// ReadMessage reads the next complete text or binary message, answering pings transparently.
func (c *Conn) ReadMessage(ctx context.Context) (byte, []byte, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	readDone := false
	c.dlMu.Lock()
	_ = c.conn.SetReadDeadline(c.effectiveReadDeadlineLocked(ctx))
	c.dlMu.Unlock()
	stop := context.AfterFunc(ctx, func() {
		c.dlMu.Lock()
		defer c.dlMu.Unlock()
		if !readDone {
			_ = c.conn.SetReadDeadline(time.Now())
		}
	})
	defer func() {
		c.dlMu.Lock()
		readDone = true
		stop()
		_ = c.conn.SetReadDeadline(time.Time{})
		c.dlMu.Unlock()
	}()

	var (
		msgBuf     []byte
		msgOpcode  byte
		inFragment bool
	)
	for {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		fin, opcode, payload, err := c.readFrame()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, nil, ctxErr
			}
			return 0, nil, err
		}
		switch opcode {
		case 0x8:
			_ = c.writeFrame(0x8, payload)
			return 0, nil, io.EOF
		case 0x9:
			_ = c.writeFrame(0xA, payload)
		case 0xA:
			c.dlMu.Lock()
			if c.pongTimeout > 0 {
				c.pongDeadline = time.Now().Add(c.pongTimeout)
			}
			if !readDone {
				_ = c.conn.SetReadDeadline(c.effectiveReadDeadlineLocked(ctx))
			}
			c.dlMu.Unlock()
		case OpcodeText, OpcodeBinary:
			if inFragment {
				return 0, nil, errors.New("unexpected data frame inside fragmented websocket message")
			}
			if len(msgBuf)+len(payload) > MaxMessageBytes {
				return 0, nil, errors.New("websocket message too large")
			}
			msgOpcode = opcode
			msgBuf = append(msgBuf, payload...)
			if fin {
				return msgOpcode, msgBuf, nil
			}
			inFragment = true
		case 0x0:
			if !inFragment {
				return 0, nil, errors.New("unexpected websocket continuation frame")
			}
			if len(msgBuf)+len(payload) > MaxMessageBytes {
				return 0, nil, errors.New("websocket message too large")
			}
			msgBuf = append(msgBuf, payload...)
			if fin {
				return msgOpcode, msgBuf, nil
			}
		}
	}
}

func (c *Conn) readFrame() (bool, byte, []byte, error) {
	var b2 [2]byte
	if _, err := io.ReadFull(c.br, b2[:]); err != nil {
		return false, 0, nil, err
	}
	fin := (b2[0] & 0x80) != 0
	rsv := b2[0] & 0x70
	opcode := b2[0] & 0x0f
	masked := (b2[1] & 0x80) != 0
	length := uint64(b2[1] & 0x7f)

	if rsv != 0 {
		return false, 0, nil, fmt.Errorf("unexpected websocket RSV bits: 0x%02x", rsv)
	}
	switch opcode {
	case 0x0, 0x1, 0x2, 0x8, 0x9, 0xA:
	default:
		return false, 0, nil, fmt.Errorf("unsupported websocket opcode: 0x%x", opcode)
	}
	if c.serverMode && !masked {
		return false, 0, nil, errors.New("unmasked client frame")
	}
	if (opcode & 0x08) != 0 {
		if !fin {
			return false, 0, nil, errors.New("fragmented control frame")
		}
		if length > 125 {
			return false, 0, nil, fmt.Errorf("control frame too large: %d", length)
		}
	}

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > MaxMessageBytes {
		return false, 0, nil, fmt.Errorf("websocket frame too large: %d", length)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload, err := readPayload(c.br, length)
	if err != nil {
		return false, 0, nil, err
	}
	if masked && len(payload) > 0 {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return fin, opcode, payload, nil
}

func readPayload(r io.Reader, length uint64) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	capSize := length
	if capSize > readChunkBytes {
		capSize = readChunkBytes
	}
	payload := make([]byte, 0, capSize)
	var chunk [readChunkBytes]byte
	remaining := length
	for remaining > 0 {
		toRead := remaining
		if toRead > uint64(len(chunk)) {
			toRead = uint64(len(chunk))
		}
		n, err := io.ReadFull(r, chunk[:toRead])
		if n > 0 {
			payload = append(payload, chunk[:n]...)
			remaining -= uint64(n)
		}
		if err != nil {
			return nil, err
		}
	}
	return payload, nil
}

// Close closes the underlying WebSocket connection.
func (c *Conn) Close() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return c.conn.Close()
}
