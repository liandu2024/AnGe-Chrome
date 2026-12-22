package server

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/store"
)

type delayedSweepController struct {
	fakeTabController
	n         atomic.Int32
	sweep     chan struct{}
	proceed   chan struct{}
	closedTab chan string
}

func (c *delayedSweepController) ListTabs(ctx context.Context) ([]cdp.TabInfo, error) {
	if c.n.Add(1) == 2 {
		close(c.sweep)
		select {
		case <-c.proceed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.fakeTabController.ListTabs(ctx)
}

func (c *delayedSweepController) CloseTab(ctx context.Context, id string) error {
	err := c.fakeTabController.CloseTab(ctx, id)
	c.closedTab <- id
	return err
}

func TestOpeningSweepPreservesNewPopup(t *testing.T) {
	ctrl := &delayedSweepController{sweep: make(chan struct{}), proceed: make(chan struct{}), closedTab: make(chan string, 3)}
	ctrl.tabs = []cdp.TabInfo{{ID: "parent", URL: "about:blank"}}
	r := newTabRegistry(ctrl, nil)
	r.immersiveMethod = func() string { return store.ImmersiveMethodCrop }
	ctx := context.Background()
	tab, err := r.OpenOrAttach(ctx, "", "https://portal.example.com")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctrl.sweep:
	case <-time.After(time.Second):
		t.Fatal("sweep not started")
	}
	_, ch, cancel := r.Subscribe(tab.ID)
	defer cancel()
	ctrl.injectPopup("new_popup", "https://portal.example.com/detail", "Detail")
	close(ctrl.proceed)
	deadline := time.After(2 * time.Second)
	for {
		select {
		case closed := <-ctrl.closedTab:
			t.Fatalf("new popup %s closed by initial sweep before poll", closed)
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("subscription closed")
			}
			if ev.Type == "popup" && ev.TabID == "new_popup" {
				return
			}
		case <-deadline:
			t.Fatal("no popup event")
		}
	}
}

// Capture a normal list result, then simulate an external close before
// the caller receives the result. The list describes a past instant.
type vanishingParentController struct {
	fakeTabController
	stale             bool
	failListAndCreate bool
}

func (c *vanishingParentController) ListTabs(ctx context.Context) ([]cdp.TabInfo, error) {
	if c.failListAndCreate {
		return nil, fmt.Errorf("transient list failure")
	}
	pages, err := c.fakeTabController.ListTabs(ctx)
	if c.stale {
		c.stale = false
		_ = c.fakeTabController.CloseTab(ctx, "parent")
	}
	return pages, err
}

func (c *vanishingParentController) CreateTab(ctx context.Context, target string) (cdp.TabInfo, error) {
	if c.failListAndCreate {
		return cdp.TabInfo{}, fmt.Errorf("transient create failure")
	}
	return c.fakeTabController.CreateTab(ctx, target)
}

func TestSwitchBackRequiresSurvivingTab(t *testing.T) {
	for _, scenario := range []string{"parent_closed_after_snapshot", "list_and_placeholder_failed"} {
		t.Run(scenario, func(t *testing.T) {
			ctrl := &vanishingParentController{}
			ctrl.tabs = []cdp.TabInfo{{ID: "child", URL: "https://example.com/child"}}
			if scenario == "parent_closed_after_snapshot" {
				ctrl.stale = true
				ctrl.tabs = append(ctrl.tabs, cdp.TabInfo{ID: "parent", URL: "https://example.com/parent"})
			} else {
				ctrl.failListAndCreate = true
			}
			reg := newTabRegistry(ctrl, nil)
			reg.immersiveMethod = func() string { return store.ImmersiveMethodFullscreen }
			_, _ = reg.SwitchBackFromPopup(context.Background(), "parent", "child")
			ctrl.mu.Lock()
			defer ctrl.mu.Unlock()
			if len(ctrl.tabs) == 0 {
				t.Errorf("zero tabs after SwitchBackFromPopup, closed=%v", ctrl.closed)
			}
		})
	}
}
