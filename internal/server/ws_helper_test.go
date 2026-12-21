package server

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

func mustURL(raw string) *url.URL {
	u, _ := url.Parse(raw)
	return u
}

func serveMockCDPWS(w http.ResponseWriter, r *http.Request, onRPC func(method string, params map[string]any)) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	h := sha1.New()
	_, _ = io.WriteString(h, r.Header.Get("Sec-WebSocket-Key")+"258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
	accept := base64.StdEncoding.EncodeToString(h.Sum(nil))
	_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	_ = rw.Flush()

	for {
		var hdr [2]byte
		if _, err := io.ReadFull(rw.Reader, hdr[:]); err != nil {
			return
		}
		opcode := hdr[0] & 0x0F
		if opcode == 0x8 {
			return
		}
		masked := (hdr[1] & 0x80) != 0
		length := uint64(hdr[1] & 0x7F)
		if length == 126 {
			var ext [2]byte
			if _, err := io.ReadFull(rw.Reader, ext[:]); err != nil {
				return
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(rw.Reader, mask[:]); err != nil {
				return
			}
		}
		payload := make([]byte, int(length))
		if _, err := io.ReadFull(rw.Reader, payload); err != nil {
			return
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}

		var rpc struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(payload, &rpc); err != nil {
			continue
		}
		onRPC(rpc.Method, rpc.Params)
		if rpc.Method == "Browser.close" {
			return
		}
		reply := []byte(fmt.Sprintf(`{"id":%d,"result":{}}`, rpc.ID))
		_, _ = conn.Write([]byte{0x81, byte(len(reply))})
		_, _ = conn.Write(reply)
	}
}
