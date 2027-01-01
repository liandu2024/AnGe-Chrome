package cdp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Opt in with the same Chromium executable as the admin browser test.
// No existing browser profile or external website is used.
func TestLocalChromeWorkspace(t *testing.T) {
	browser := os.Getenv("ANGE_CHROME_WEB_TEST_BROWSER")
	if browser == "" {
		t.Skip("set ANGE_CHROME_WEB_TEST_BROWSER to test a real Chromium process")
	}
	var visits atomic.Int64
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/check", http.StatusFound)
		case "/seed":
			http.SetCookie(w, &http.Cookie{Name: "sample", Value: "present", Path: "/"})
			fmt.Fprintf(w, "<script>localStorage.setItem('test','present');document.title='visit-%d'</script>", visits.Add(1))
		case "/check":
			fmt.Fprint(w, `<script>document.title = (document.cookie || localStorage.getItem('test')) ? 'retained' : 'empty'</script><p>local test</p>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer site.Close()
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, browser, "--headless", "--no-first-run", "--user-data-dir="+dir,
		"--disable-background-networking", "--disable-extensions", "--disable-sync", "--disable-component-update",
		"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1", "--no-proxy-server",
		"--remote-debugging-port=0", "about:blank")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	var client *Client
	for client == nil {
		data, err := os.ReadFile(filepath.Join(dir, "DevToolsActivePort"))
		if err == nil {
			port, _, ok := strings.Cut(string(data), "\n")
			if n, err := strconv.Atoi(port); ok && err == nil && n > 0 && n <= 65535 {
				client = NewClient("127.0.0.1:"+port, true)
				break
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("Chrome did not publish a debug port")
		case <-time.After(50 * time.Millisecond):
		}
	}
	defer client.CloseBrowser(context.Background())
	// DevToolsActivePort can appear before the initial renderer is ready.
	// Wait for it using only reads. Retrying a timed-out CreateTab could
	// create two tabs and invalidate the reload and cookie assertions.
	for {
		tabs, err := client.ListTabs(ctx)
		if err == nil && len(tabs) == 1 && tabs[0].URL == "about:blank" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("Chrome startup: tabs=%+v err=%v", tabs, err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	waitForTitle := func(id, title string) {
		t.Helper()
		until := time.Now().Add(10 * time.Second)
		for {
			tabs, err := client.ListTabs(ctx)
			for _, tab := range tabs {
				if tab.ID == id && tab.Title == title {
					return
				}
			}
			if ctx.Err() != nil || time.Now().After(until) {
				t.Fatalf("waiting for %q, tabs=%+v err=%v", title, tabs, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	seed, err := client.CreateTab(ctx, site.URL+"/seed")
	if err != nil {
		t.Fatal(err)
	}
	waitForTitle(seed.ID, "visit-1")
	if err := client.ReloadWorkspace(ctx, ReloadOptions{Action: "reload", IgnoreCache: true, TargetID: seed.ID}); err != nil {
		t.Fatal(err)
	}
	waitForTitle(seed.ID, "visit-2")
	report, err := client.Probe(ctx, ProbeOptions{URL: site.URL + "/start", WaitMs: 300, Screenshot: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != 200 || report.Title != "empty" || report.FinalURL != site.URL+"/check" || !strings.HasPrefix(report.ScreenshotBase64, "iVBOR") {
		t.Fatalf("isolated probe: status=%d title=%q final=%q PNG length=%d", report.Status, report.Title, report.FinalURL, len(report.ScreenshotBase64))
	}
	other, err := client.CreateTab(ctx, site.URL+"/check")
	if err != nil {
		t.Fatal(err)
	}
	waitForTitle(other.ID, "retained")
	if err := client.ResetWorkspaceSession(ctx); err != nil {
		t.Fatal(err)
	}
	// Chrome may acknowledge target closure before /json/list updates.
	until := time.Now().Add(10 * time.Second)
	for {
		tabs, err := client.ListTabs(ctx)
		if err == nil && len(tabs) == 1 && tabs[0].URL == "about:blank" {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("workspace reset: tabs=%+v err=%v", tabs, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	after, err := client.CreateTab(ctx, site.URL+"/check")
	if err != nil {
		t.Fatal(err)
	}
	waitForTitle(after.ID, "empty")
}
