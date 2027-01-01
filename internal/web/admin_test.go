package web

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestAdminStateTransitions(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	cmd := exec.Command(node, "testdata/admin-state.mjs")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("admin state tests: %v\n%s", err, out)
	}
}

// Run explicitly with ANGE_CHROME_WEB_TEST_BROWSER pointing at a Chromium executable.
// The test loads the embedded modules and replaces only the API transport.
func TestAdminBrowser(t *testing.T) {
	browser := os.Getenv("ANGE_CHROME_WEB_TEST_BROWSER")
	if browser == "" {
		t.Skip("set ANGE_CHROME_WEB_TEST_BROWSER to run the browser integration test")
	}
	html, err := embeddedFS.ReadFile("admin/index.html")
	if err != nil {
		t.Fatal(err)
	}
	html = bytes.Replace(html, []byte(`src="/admin/app.js"`), []byte(`src="/test.js"`), 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin":
			writeAsset(w, "text/html; charset=utf-8", html, false)
		case "/login":
			ServeLogin(w)
		case "/waking":
			ServeWaking(w)
		case "/test.js":
			http.ServeFile(w, r, "testdata/admin-browser.js")
		default:
			if strings.HasPrefix(r.URL.Path, "/admin/") && !strings.HasPrefix(r.URL.Path, "/admin/api/") {
				ServeAdmin(w, r)
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, browser, "--headless", "--user-data-dir="+t.TempDir(), "--no-first-run",
		"--disable-background-networking", "--disable-extensions", "--disable-sync", "--disable-component-update",
		"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1", "--no-proxy-server",
		"--virtual-time-budget=15000", "--dump-dom", server.URL+"/admin#/settings?fonts")
	out, err := cmd.Output()
	if err != nil || !bytes.Contains(out, []byte(`data-web-test="passed"`)) {
		if len(out) > 1600 {
			out = out[len(out)-1600:]
		}
		t.Fatalf("admin browser test: %v\n%s", err, out)
	}
}
