package cdp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/testpipe"
)

func writeRawServerFrame(w io.Writer, fin bool, opcode byte, payload []byte) error {
	b0 := opcode & 0x0F
	if fin {
		b0 |= 0x80
	}
	header := []byte{b0, 0}
	n := len(payload)
	switch {
	case n < 126:
		header[1] = byte(n)
	case n <= 65535:
		header[1] = 126
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		header = append(header, ext[:]...)
	default:
		header[1] = 127
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		header = append(header, ext[:]...)
	}
	if _, err := w.Write(header); err != nil {
		return err
	}
	if n > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

func readRawClientFrame(r io.Reader) (opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode = hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload = make([]byte, int(length))
	if length > 0 {
		if _, err = io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
	}
	return opcode, payload, nil
}

func TestWS16Bit64BitFragmentationAndPingPong(t *testing.T) {
	payload16Bit := bytes.Repeat([]byte("A"), 32*1024)  // 32 KiB -> 16-bit extended length
	payload64Bit := bytes.Repeat([]byte("B"), 128*1024) // 128 KiB (>65535) -> 64-bit extended length
	fragPart1 := bytes.Repeat([]byte("1"), 20*1024)
	fragPart2 := bytes.Repeat([]byte("2"), 70*1024) // 64-bit continuation chunk
	fragPart3 := []byte("-end-of-fragmented-message")

	var pongMu sync.Mutex
	var gotPongs [][]byte
	var gotClientLarge []byte
	doneServer := make(chan struct{})

	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(doneServer)
		hj := w.(http.Hijacker)
		conn, rw, err := hj.Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		defer conn.Close()

		accept := computeWSAccept(r.Header.Get("Sec-WebSocket-Key"))
		_, _ = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_ = rw.Flush()

		// Concurrently read two auto-Pongs and one 64-bit client message (testpipe uses unbuffered net.Pipe)
		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			for i := 0; i < 3; i++ {
				op, data, err := readRawClientFrame(rw.Reader)
				if err != nil {
					t.Errorf("readRawClientFrame %d: %v", i, err)
					return
				}
				switch op {
				case 0xA:
					pongMu.Lock()
					gotPongs = append(gotPongs, data)
					pongMu.Unlock()
				case 0x1:
					pongMu.Lock()
					gotClientLarge = data
					pongMu.Unlock()
				}
			}
		}()

		// 1. Send 16-bit frame
		if err := writeRawServerFrame(conn, true, 0x1, payload16Bit); err != nil {
			t.Errorf("write 16-bit: %v", err)
			return
		}

		// 2. Send 64-bit frame
		if err := writeRawServerFrame(conn, true, 0x1, payload64Bit); err != nil {
			t.Errorf("write 64-bit: %v", err)
			return
		}

		// 3. Send fragmented message with an interleaved Ping frame in the middle!
		if err := writeRawServerFrame(conn, false, 0x1, fragPart1); err != nil {
			t.Errorf("write frag1: %v", err)
			return
		}
		if err := writeRawServerFrame(conn, true, 0x9, []byte("ping-mid-frag")); err != nil {
			t.Errorf("write ping1: %v", err)
			return
		}
		if err := writeRawServerFrame(conn, false, 0x0, fragPart2); err != nil {
			t.Errorf("write frag2: %v", err)
			return
		}
		if err := writeRawServerFrame(conn, true, 0x9, []byte("ping-2")); err != nil {
			t.Errorf("write ping2: %v", err)
			return
		}
		if err := writeRawServerFrame(conn, true, 0x0, fragPart3); err != nil {
			t.Errorf("write frag3: %v", err)
			return
		}

		<-readerDone
	}))
	defer srv.Close()

	ws, err := dialWS(context.Background(), "ws://"+srv.HostPort+"/devtools/page/test", srv.Listener.DialContext)
	if err != nil {
		t.Fatalf("dialWS: %v", err)
	}
	defer ws.Close()

	got16, err := ws.readTextMessage()
	if err != nil || !bytes.Equal(got16, payload16Bit) {
		t.Fatalf("16-bit read mismatch: len=%d err=%v", len(got16), err)
	}

	got64, err := ws.readTextMessage()
	if err != nil || !bytes.Equal(got64, payload64Bit) {
		t.Fatalf("64-bit read mismatch: len=%d err=%v", len(got64), err)
	}

	gotFrag, err := ws.readTextMessage()
	if err != nil {
		t.Fatalf("fragmented read error: %v", err)
	}
	wantFrag := append(append(append([]byte(nil), fragPart1...), fragPart2...), fragPart3...)
	if !bytes.Equal(gotFrag, wantFrag) {
		t.Fatalf("fragmented message mismatch: got len=%d, want len=%d", len(gotFrag), len(wantFrag))
	}

	// Verify client 64-bit masked writeFrame works too
	clientLarge := []byte(strings.Repeat("C", 75*1024))
	if err := ws.writeFrame(0x1, clientLarge); err != nil {
		t.Fatalf("client 64-bit writeFrame: %v", err)
	}

	<-doneServer

	pongMu.Lock()
	defer pongMu.Unlock()
	if len(gotPongs) != 2 || string(gotPongs[0]) != "ping-mid-frag" || string(gotPongs[1]) != "ping-2" {
		t.Fatalf("unexpected Pongs received by server: %q", gotPongs)
	}
	if !bytes.Equal(gotClientLarge, clientLarge) {
		t.Fatalf("client 64-bit payload mismatch: got %d bytes, want %d", len(gotClientLarge), len(clientLarge))
	}
}

func TestWSMaxMessageLimitGuard(t *testing.T) {
	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj := w.(http.Hijacker)
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		accept := computeWSAccept(r.Header.Get("Sec-WebSocket-Key"))
		_, _ = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+accept+"\r\n\r\n")
		_ = rw.Flush()

		// Send two continuation fragments whose sum exceeds custom 8 KiB maxMsg
		_ = writeRawServerFrame(conn, false, 0x1, bytes.Repeat([]byte("X"), 5*1024))
		_ = writeRawServerFrame(conn, true, 0x0, bytes.Repeat([]byte("Y"), 5*1024))
	}))
	defer srv.Close()

	ws, err := dialWS(context.Background(), "ws://"+srv.HostPort+"/devtools/browser", srv.Listener.DialContext)
	if err != nil {
		t.Fatalf("dialWS: %v", err)
	}
	defer ws.Close()
	ws.maxMsg = 8 * 1024

	if _, err := ws.readTextMessage(); !errors.Is(err, ErrWSMessageTooLarge) {
		t.Fatalf("expected ErrWSMessageTooLarge, got %v", err)
	}
}

func TestWSHandshakeCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	}))
	defer srv.Close()
	defer close(release)
	done := make(chan error, 1)
	go func() {
		ws, err := dialWS(ctx, "ws://mock", srv.Listener.DialContext)
		if ws != nil {
			_ = ws.Close()
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handshake was not started")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("handshake error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("handshake ignored cancellation")
	}
}

type observedWriteConn struct {
	net.Conn
	once    sync.Once
	started chan struct{}
}

func (c *observedWriteConn) Write(b []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	return c.Conn.Write(b)
}

func TestWSPersistentSessionWriteAndCloseAreBounded(t *testing.T) {
	for _, test := range []string{"close", "cancel-blocked-write", "cancel-queued-write"} {
		t.Run(test, func(t *testing.T) {
			release := make(chan struct{})
			srv := testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := upgradeMockCDPWS(w, r)
				if err != nil {
					return
				}
				defer ws.Close()
				<-release
			}))
			defer srv.Close()
			defer close(release)
			ws, err := dialWS(context.Background(), "ws://mock", srv.Listener.DialContext)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			_ = ws.setDeadline(time.Time{})
			first := make(chan struct{})
			ws.conn = &observedWriteConn{Conn: ws.conn, started: first}
			ec := newEmulConn(nil, ws, "136", "")
			done := make(chan error, 1)
			if test == "close" {
				go func() { ec.closeWithError(nil, false); done <- nil }()
			} else {
				if test == "cancel-queued-write" {
					go func() {
						_ = ec.callRPC(context.Background(), "", "Runtime.enable", nil, nil)
					}()
					select {
					case <-first:
					case <-time.After(time.Second):
						t.Fatal("first write did not start")
					}
				}
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				go func() { done <- ec.callRPC(ctx, "", "Page.enable", nil, nil) }()
			}
			select {
			case err := <-done:
				if test != "close" && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("write err = %v", err)
				}
				if test == "cancel-queued-write" && ec.isClosed() {
					t.Fatal("queued timeout dropped a healthy connection")
				}
			case <-time.After(time.Second):
				t.Fatalf("%s blocked on unresponsive peer", test)
			}
		})
	}
}
