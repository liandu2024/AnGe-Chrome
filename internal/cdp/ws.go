package cdp

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	// CDPLoopbackHost satisfies Chrome 136+/159 DevTools Host-header anti-rebinding check across container TCP forwarding.
	CDPLoopbackHost = "127.0.0.1:9222"

	// MaxWSMessageBytes bounds single and fragmented CDP WebSocket messages (e.g. PNG screenshots) to 16 MiB.
	MaxWSMessageBytes = 16 * 1024 * 1024
)

var ErrWSMessageTooLarge = errors.New("cdp ws message exceeds 16 MiB limit")

// DialContextFunc matches net.Dialer.DialContext.
type DialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// wsConn is a pure-stdlib RFC 6455 WebSocket client supporting 16-bit/64-bit frames,
// fragmented continuation reassembly, automatic Ping/Pong replies, and 16 MiB OOM protection.
type wsConn struct {
	conn      net.Conn
	br        *bufio.Reader
	writeGate chan struct{}
	maxMsg    uint64
}

func dialWS(ctx context.Context, rawWSURL string, dialFn DialContextFunc) (*wsConn, error) {
	return dialWSWithTarget(ctx, rawWSURL, "", CDPLoopbackHost, dialFn)
}

func dialWSWithTarget(ctx context.Context, rawWSURL, dialAddrOverride, hostHeaderOverride string, dialFn DialContextFunc) (*wsConn, error) {
	u, err := url.Parse(rawWSURL)
	if err != nil {
		return nil, fmt.Errorf("invalid cdp ws url: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "ws") {
		return nil, fmt.Errorf("unsupported cdp ws scheme %q", u.Scheme)
	}

	dialHost := strings.TrimSpace(dialAddrOverride)
	if dialHost == "" {
		dialHost = u.Host
		if u.Port() == "" {
			dialHost = net.JoinHostPort(u.Hostname(), "80")
		}
	} else if _, _, splitErr := net.SplitHostPort(dialHost); splitErr != nil && !strings.HasSuffix(dialHost, "]") {
		dialHost = net.JoinHostPort(dialHost, "80")
	}

	hostHdr := strings.TrimSpace(hostHeaderOverride)
	if hostHdr == "" {
		hostHdr = CDPLoopbackHost
	}

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}

	if dialFn == nil {
		dialer := &net.Dialer{Timeout: 3 * time.Second}
		dialFn = dialer.DialContext
	}
	conn, err := dialFn(ctx, "tcp", dialHost)
	if err != nil {
		return nil, fmt.Errorf("cdp ws dial failed: %w", err)
	}

	// The dialer only observes ctx until it returns the TCP connection.
	// Stop watching before handing the socket to a persistent controller.
	cancelHandshake := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer cancelHandshake()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	secKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	reqLines := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, hostHdr, secKey,
	)
	if _, err := io.WriteString(conn, reqLines); err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("cdp ws write handshake: %w", err)
	}

	br := bufio.NewReaderSize(conn, 32*1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("cdp ws read handshake: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		_ = resp.Body.Close()
		return nil, fmt.Errorf("cdp ws handshake status %d", resp.StatusCode)
	}
	expectedAccept := computeWSAccept(secKey)
	if resp.Header.Get("Sec-WebSocket-Accept") != expectedAccept {
		_ = conn.Close()
		return nil, errors.New("cdp ws invalid Sec-WebSocket-Accept")
	}

	if !cancelHandshake() {
		_ = conn.Close()
		return nil, ctx.Err()
	}
	return &wsConn{
		writeGate: make(chan struct{}, 1),
		conn:      conn,
		br:        br,
		maxMsg:    MaxWSMessageBytes,
	}, nil
}

func computeWSAccept(secKey string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, secKey)
	_, _ = io.WriteString(h, wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func (w *wsConn) Close() error {
	return w.conn.Close()
}

func (w *wsConn) setDeadline(t time.Time) error {
	return w.conn.SetDeadline(t)
}

func (w *wsConn) setReadDeadline(t time.Time) error {
	return w.conn.SetReadDeadline(t)
}

// writeFrame writes a client-to-server masked WebSocket frame (RFC 6455 Section 5.2).
func (w *wsConn) writeFrame(opcode byte, payload []byte) error {
	ctx := context.Background()
	if opcode == 0x8 || opcode == 0xA {
		timeout := 100 * time.Millisecond
		if opcode == 0xA {
			timeout = 500 * time.Millisecond
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return w.writeFrameContext(ctx, opcode, payload)
}

func (w *wsConn) writeFrameContext(ctx context.Context, opcode byte, payload []byte) error {
	// A queued, canceled RPC must leave the writer and unrelated RPCs alone.
	select {
	case w.writeGate <- struct{}{}:
		defer func() { <-w.writeGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var header [14]byte
	header[0] = 0x80 | (opcode & 0x0F)

	hdrLen := 2
	n := len(payload)
	switch {
	case n < 126:
		header[1] = 0x80 | byte(n)
	case n <= 65535:
		header[1] = 0x80 | 126
		binary.BigEndian.PutUint16(header[2:4], uint16(n))
		hdrLen = 4
	default:
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(n))
		hdrLen = 10
	}

	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(header[hdrLen:hdrLen+4], mask[:])
	hdrLen += 4

	frame := make([]byte, hdrLen+n)
	copy(frame[:hdrLen], header[:hdrLen])
	for i := 0; i < n; i++ {
		frame[hdrLen+i] = payload[i] ^ mask[i%4]
	}
	// A canceled write may leave a partial frame. Close the socket to interrupt
	// Write and let the owning controller recover instead of reusing the stream.
	stop := context.AfterFunc(ctx, func() { _ = w.conn.Close() })
	_, err := w.conn.Write(frame)
	if !stop() {
		return ctx.Err()
	}
	return err
}

func (w *wsConn) maxLimit() uint64 {
	if w.maxMsg > 0 {
		return w.maxMsg
	}
	return MaxWSMessageBytes
}

// readTextMessage reads a complete WebSocket data message, reassembling continuation fragments
// and automatically replying Pong to interleaved server Ping frames.
func (w *wsConn) readTextMessage() ([]byte, error) {
	limit := w.maxLimit()
	var assembled []byte
	var fragmenting bool

	for {
		var hdr [2]byte
		if _, err := io.ReadFull(w.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := (hdr[0] & 0x80) != 0
		opcode := hdr[0] & 0x0F
		masked := (hdr[1] & 0x80) != 0
		length := uint64(hdr[1] & 0x7F)

		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
			if (length >> 63) != 0 {
				return nil, errors.New("cdp ws invalid 64-bit frame length with MSB set")
			}
		}

		isControl := (opcode & 0x08) != 0
		if isControl {
			if !fin || length > 125 {
				return nil, errors.New("cdp ws invalid fragmented or oversized control frame")
			}
		} else {
			if length > limit || uint64(len(assembled))+length > limit {
				return nil, ErrWSMessageTooLarge
			}
		}

		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(w.br, mask[:]); err != nil {
				return nil, err
			}
		}

		payload := make([]byte, int(length))
		if length > 0 {
			if _, err := io.ReadFull(w.br, payload); err != nil {
				return nil, err
			}
			if masked {
				for i := range payload {
					payload[i] ^= mask[i%4]
				}
			}
		}

		switch opcode {
		case 0x8: // Close
			return nil, io.EOF
		case 0x9: // Ping -> reply Pong preserving payload with bounded write deadline
			if err := w.writeFrame(0xA, payload); err != nil {
				return nil, err
			}
			continue
		case 0xA: // Pong
			continue
		case 0x1, 0x2: // Text or Binary initial frame
			if fragmenting {
				return nil, errors.New("cdp ws unexpected new data frame before continuation finished")
			}
			if fin {
				return payload, nil
			}
			fragmenting = true
			assembled = append(assembled[:0], payload...)
		case 0x0: // Continuation frame
			if !fragmenting {
				return nil, errors.New("cdp ws unexpected continuation frame without initial frame")
			}
			assembled = append(assembled, payload...)
			if fin {
				return assembled, nil
			}
		default:
			return nil, fmt.Errorf("unexpected ws opcode %d", opcode)
		}
	}
}

type rpcRequest struct {
	ID        int    `json:"id"`
	Method    string `json:"method"`
	Params    any    `json:"params,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
}

type rpcEnvelope struct {
	ID        int             `json:"id"`
	SessionID string          `json:"sessionId,omitempty"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
	Error     *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (w *wsConn) callRPC(id int, method string, params any) error {
	return w.callRPCWithEvents(id, method, params, nil, nil)
}

func (w *wsConn) callRPCWithEvents(
	id int,
	method string,
	params any,
	resultDst any,
	onEvent func(method string, params json.RawMessage),
) error {
	raw, err := json.Marshal(rpcRequest{ID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	if err := w.writeFrame(0x1, raw); err != nil {
		return err
	}
	for {
		msg, err := w.readTextMessage()
		if err != nil {
			return err
		}
		var env rpcEnvelope
		if err := json.Unmarshal(msg, &env); err != nil {
			continue
		}
		if env.ID == 0 && env.Method != "" {
			if onEvent != nil {
				onEvent(env.Method, env.Params)
			}
			continue
		}
		if env.ID != id {
			continue
		}
		if env.Error != nil {
			return fmt.Errorf("cdp %s error (%d): %s", method, env.Error.Code, env.Error.Message)
		}
		if resultDst != nil && len(env.Result) > 0 {
			if err := json.Unmarshal(env.Result, resultDst); err != nil {
				return fmt.Errorf("cdp %s decode result: %w", method, err)
			}
		}
		return nil
	}
}
