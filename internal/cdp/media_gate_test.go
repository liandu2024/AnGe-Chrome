package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"ange-chrome/internal/testpipe"
)

func TestArmTabMediaGateSlowSubframeNeverDropsPersistentWSOrRevokesNewDocumentScript(t *testing.T) {
	var (
		mu             sync.Mutex
		addedMainID    string
		removedMainIDs []string
		wsClosedCh     = make(chan struct{}, 1)
		emitBindingCh  = make(chan struct{}, 1)
	)

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{
					ID:                   "tab_slow_sub",
					Type:                 "page",
					Title:                "Slow Subframe Page",
					URL:                  joinURL("https", "://", "media.local", "/watch"),
					WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/tab_slow_sub",
				},
			})
		case "/devtools/page/tab_slow_sub":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				var writeMu sync.Mutex
				safeWrite := func(b []byte) error {
					writeMu.Lock()
					defer writeMu.Unlock()
					return writeMsg(b)
				}
				done := make(chan struct{})
				defer func() {
					close(done)
					select {
					case wsClosedCh <- struct{}{}:
					default:
					}
				}()

				go func() {
					select {
					case <-done:
						return
					case <-emitBindingCh:
						_ = safeWrite([]byte(`{"method":"Runtime.bindingCalled","params":{"name":"__angeMediaGateRelease","payload":"mg_1"}}`))
					}
				}()

				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int             `json:"id"`
						Method string          `json:"method"`
						Params json.RawMessage `json:"params"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return
					}

					switch req.Method {
					case "Runtime.addBinding":
						// A delayed release from a previous session cannot disarm this gate.
						_ = safeWrite([]byte(`{"method":"Runtime.bindingCalled","params":{"name":"__angeMediaGateRelease","payload":"mg_old"}}`))
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					case "Page.addScriptToEvaluateOnNewDocument":
						mu.Lock()
						addedMainID = "script_slow_main_1"
						mu.Unlock()
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{"identifier":"script_slow_main_1"}}`, req.ID)))
					case "Page.removeScriptToEvaluateOnNewDocument":
						var p struct {
							Identifier string `json:"identifier"`
						}
						_ = json.Unmarshal(req.Params, &p)
						mu.Lock()
						removedMainIDs = append(removedMainIDs, p.Identifier)
						mu.Unlock()
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					case "Page.getFrameTree":
						// Deliberately stall beyond defaultMediaGateSubframeLimit (450ms) in a goroutine so read loop keeps running!
						go func(id int) {
							select {
							case <-done:
								return
							case <-time.After(750 * time.Millisecond):
								_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{"frameTree":{"frame":{"id":"root_f"}}}}`, id)))
							}
						}(req.ID)
					case "Runtime.evaluate":
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"boolean","value":true}}}`, req.ID)))
					default:
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					}
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	defer cli.Close()

	releasedCh := make(chan string, 1)
	start := time.Now()
	if err := cli.ArmTabMediaGate(context.Background(), "tab_slow_sub", func(tabID string) {
		releasedCh <- tabID
	}); err != nil {
		t.Fatalf("ArmTabMediaGate with slow Page.getFrameTree failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1200*time.Millisecond {
		t.Fatalf("ArmTabMediaGate should bound subframe scan within ~450ms, took %v", elapsed)
	}

	// Wait past the 450ms subframe deadline (e.g. +200ms) and verify the persistent WS was NOT dropped!
	select {
	case <-wsClosedCh:
		t.Fatal("persistent media gate WebSocket must NOT close when subframe scan times out!")
	case <-time.After(200 * time.Millisecond):
	}

	mu.Lock()
	gotAdded := addedMainID
	gotRemovedBeforeClick := len(removedMainIDs)
	mu.Unlock()
	if gotAdded != "script_slow_main_1" || gotRemovedBeforeClick != 0 {
		t.Fatalf("expected script_slow_main_1 active with 0 removals before click, added=%q removed=%d", gotAdded, gotRemovedBeforeClick)
	}

	// Now user clicks inside the tab -> Runtime.bindingCalled must still fire onReleased and remove newDocument script!
	emitBindingCh <- struct{}{}
	select {
	case gotID := <-releasedCh:
		if gotID != "tab_slow_sub" {
			t.Fatalf("released tabID = %q, want tab_slow_sub", gotID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for onReleased after slow subframe scan")
	}

	mu.Lock()
	gotRemovedAfterClick := append([]string(nil), removedMainIDs...)
	mu.Unlock()
	if len(gotRemovedAfterClick) != 1 || gotRemovedAfterClick[0] != "script_slow_main_1" {
		t.Fatalf("expected script_slow_main_1 removed on release, got %v", gotRemovedAfterClick)
	}
}

func TestArmTabMediaGateToleratesTransientMainFrameEvaluateErrorOnBlankRenderer(t *testing.T) {
	var (
		mu             sync.Mutex
		addedMainID    string
		removedMainIDs []string
		evalCalls      int
		wsClosedCh     = make(chan struct{}, 1)
		emitBindingCh  = make(chan struct{}, 1)
	)

	var srv *testpipe.Server
	srv = testpipe.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]cdpTarget{
				{
					ID:                   "tab_blank_transient",
					Type:                 "page",
					Title:                "about:blank",
					URL:                  joinURL("http", "://", "127.0.0.1:9224", "/blank?n=abc&theme=dark"),
					WebSocketDebuggerURL: "ws://" + srv.HostPort + "/devtools/page/tab_blank_transient",
				},
			})
		case "/devtools/page/tab_blank_transient":
			upgradeTestWS(t, w, r, func(readMsg func() ([]byte, error), writeMsg func([]byte) error) {
				var writeMu sync.Mutex
				safeWrite := func(b []byte) error {
					writeMu.Lock()
					defer writeMu.Unlock()
					return writeMsg(b)
				}
				done := make(chan struct{})
				defer func() {
					close(done)
					select {
					case wsClosedCh <- struct{}{}:
					default:
					}
				}()

				go func() {
					select {
					case <-done:
						return
					case <-emitBindingCh:
						_ = safeWrite([]byte(`{"method":"Runtime.bindingCalled","params":{"name":"__angeMediaGateRelease","payload":"mg_1"}}`))
					}
				}()

				for {
					raw, err := readMsg()
					if err != nil {
						return
					}
					var req struct {
						ID     int             `json:"id"`
						Method string          `json:"method"`
						Params json.RawMessage `json:"params"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return
					}

					switch req.Method {
					case "Page.addScriptToEvaluateOnNewDocument":
						mu.Lock()
						addedMainID = "script_blank_1"
						mu.Unlock()
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{"identifier":"script_blank_1"}}`, req.ID)))
					case "Runtime.evaluate":
						mu.Lock()
						evalCalls++
						curEval := evalCalls
						mu.Unlock()
						if curEval == 1 {
							// Simulate freshly spawned /blank renderer before default execution context exists!
							_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"error":{"code":-32000,"message":"Cannot find default execution context"}}`, req.ID)))
						} else {
							_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"boolean","value":true}}}`, req.ID)))
						}
					case "Page.getFrameTree":
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{"frameTree":{"frame":{"id":"root_blank"}}}}`, req.ID)))
					case "Page.removeScriptToEvaluateOnNewDocument":
						var p struct {
							Identifier string `json:"identifier"`
						}
						_ = json.Unmarshal(req.Params, &p)
						mu.Lock()
						removedMainIDs = append(removedMainIDs, p.Identifier)
						mu.Unlock()
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					default:
						_ = safeWrite([]byte(fmt.Sprintf(`{"id":%d,"result":{}}`, req.ID)))
					}
				}
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClientWithDialer(srv.HostPort, true, srv.Listener.DialContext)
	defer cli.Close()

	releasedCh := make(chan string, 1)
	if err := cli.ArmTabMediaGate(context.Background(), "tab_blank_transient", func(tabID string) {
		releasedCh <- tabID
	}); err != nil {
		t.Fatalf("ArmTabMediaGate must tolerate transient Runtime.evaluate CDP error once newDocument script is registered: %v", err)
	}

	// Verify WS stays open so Page.addScriptToEvaluateOnNewDocument remains active across upcoming NavigateTab!
	select {
	case <-wsClosedCh:
		t.Fatal("persistent WS must stay open after transient blank-renderer Runtime.evaluate error!")
	case <-time.After(60 * time.Millisecond):
	}

	emitBindingCh <- struct{}{}
	select {
	case gotID := <-releasedCh:
		if gotID != "tab_blank_transient" {
			t.Fatalf("released tabID = %q, want tab_blank_transient", gotID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for onReleased on blank-renderer gate session")
	}

	mu.Lock()
	gotAdded := addedMainID
	gotRemoved := append([]string(nil), removedMainIDs...)
	mu.Unlock()
	if gotAdded != "script_blank_1" || len(gotRemoved) != 1 || gotRemoved[0] != "script_blank_1" {
		t.Fatalf("expected script_blank_1 retained until release, added=%q removed=%v", gotAdded, gotRemoved)
	}
}
