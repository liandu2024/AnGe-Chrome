package testpipe

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestListenerCloseDrainsQueuedConnections(t *testing.T) {
	ln := Listen()
	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("queued connection read after listener close: %v, want EOF", err)
	}
	if conn, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
		if conn != nil {
			_ = conn.Close()
		}
		t.Errorf("accept after close: %v", err)
	}
}

func TestListenerRejectsAlreadyCanceledDial(t *testing.T) {
	ln := Listen()
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 32; i++ {
		if c, err := ln.DialContext(ctx, "tcp", ""); !errors.Is(err, context.Canceled) {
			if c != nil {
				_ = c.Close()
			}
			t.Fatalf("dial with canceled context: %v", err)
		}
	}
}
