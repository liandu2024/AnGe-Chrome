package web

import (
	"bytes"
	"embed"
	"net/http"
	"path"
	"strconv"
	"strings"
)

//go:embed templates/*.html admin/* admin/views/*
var embeddedFS embed.FS

func mustRead(name string) []byte {
	b, err := embeddedFS.ReadFile("templates/" + name)
	if err != nil {
		panic("missing embedded template: " + name)
	}
	return b
}

var (
	wakingPageBytes = mustRead("waking.html")
	errorPageBytes  = mustRead("error.html")
	loginPageBytes  = mustRead("login.html")
	shellPageBytes  = mustRead("shell.html")
)

func injectHTMLTheme(body []byte, theme string) []byte {
	norm := strings.ToLower(strings.TrimSpace(theme))
	if norm != "light" && norm != "dark" {
		return body
	}
	return bytes.Replace(body, []byte("<html "), []byte(`<html data-theme="`+norm+`" `), 1)
}

func injectHTMLImmersiveMethod(body []byte, method string) []byte {
	norm := strings.ToLower(strings.TrimSpace(method))
	switch norm {
	case "fullscreen", "kiosk", "crop", "app":
		return bytes.Replace(body, []byte("<html "), []byte(`<html data-immersive-method="`+norm+`" `), 1)
	default:
		return body
	}
}

func normalizeInjectedUILang(raw string) string {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "_", "-"))
	switch {
	case s == "zh-cn" || s == "zh-hans" || s == "zh-sg" || s == "zh":
		return "zh-CN"
	case s == "zh-tw" || s == "zh-hk" || s == "zh-mo" || s == "zh-hant":
		return "zh-TW"
	case s == "en" || strings.HasPrefix(s, "en-"):
		return "en"
	default:
		return "auto"
	}
}

func clampInjectedUIRadius(v int) int {
	if v < 0 {
		return 0
	}
	if v > 28 {
		return 28
	}
	return v
}

func injectHTMLUIAttrs(body []byte, uiLang string, uiRadius int) []byte {
	lang := normalizeInjectedUILang(uiLang)
	rad := clampInjectedUIRadius(uiRadius)
	radStr := strconv.Itoa(rad)
	out := body
	if lang != "auto" {
		out = bytes.Replace(out, []byte(`<html lang="zh-CN"`), []byte(`<html lang="`+lang+`"`), 1)
	}
	attr := `<html data-ui-lang="` + lang + `" data-ui-radius="` + radStr + `" style="--ui-radius:` + radStr + `px" `
	return bytes.Replace(out, []byte("<html "), []byte(attr), 1)
}

// ServeShell writes the embedded same-origin immersive browser shell (/@<targetUrl>).
func ServeShell(w http.ResponseWriter) {
	ServeShellWithUI(w, "", "", "auto", 16)
}

// ServeShellWithTheme writes the immersive browser shell with an optional explicit "light" or "dark" theme.
func ServeShellWithTheme(w http.ResponseWriter, theme string) {
	ServeShellWithUI(w, theme, "", "auto", 16)
}

// ServeShellWithOptions writes the immersive browser shell with optional explicit theme ("light"|"dark")
// and immersiveMethod ("fullscreen"|"kiosk"|"crop"|"app") attributes on <html>.
func ServeShellWithOptions(w http.ResponseWriter, theme, immersiveMethod string) {
	ServeShellWithUI(w, theme, immersiveMethod, "auto", 16)
}

// ServeShellWithUI writes the immersive browser shell with theme, immersiveMethod, uiLang, and uiRadius injected on <html>.
func ServeShellWithUI(w http.ResponseWriter, theme, immersiveMethod, uiLang string, uiRadius int) {
	body := injectHTMLTheme(shellPageBytes, theme)
	body = injectHTMLImmersiveMethod(body, immersiveMethod)
	body = injectHTMLUIAttrs(body, uiLang, uiRadius)
	writeHTML(w, http.StatusOK, body)
}

// ServeWaking writes the embedded Swiss Editorial Studio /waking progress page.
func ServeWaking(w http.ResponseWriter) {
	ServeWakingWithUI(w, "", "auto", 16)
}

// ServeWakingWithTheme writes the /waking progress page with an optional explicit "light" or "dark" theme.
func ServeWakingWithTheme(w http.ResponseWriter, theme string) {
	ServeWakingWithUI(w, theme, "auto", 16)
}

// ServeWakingWithUI writes the /waking progress page with theme, uiLang, and uiRadius injected on <html>.
func ServeWakingWithUI(w http.ResponseWriter, theme, uiLang string, uiRadius int) {
	body := injectHTMLTheme(wakingPageBytes, theme)
	body = injectHTMLUIAttrs(body, uiLang, uiRadius)
	writeHTML(w, http.StatusOK, body)
}

// ServeError writes the embedded Swiss Editorial Studio /error page.
func ServeError(w http.ResponseWriter, status int) {
	ServeErrorWithUI(w, status, "", "auto", 16)
}

// ServeErrorWithTheme writes the /error page with an optional explicit "light" or "dark" theme.
func ServeErrorWithTheme(w http.ResponseWriter, status int, theme string) {
	ServeErrorWithUI(w, status, theme, "auto", 16)
}

// ServeErrorWithUI writes the /error page with theme, uiLang, and uiRadius injected on <html>.
func ServeErrorWithUI(w http.ResponseWriter, status int, theme, uiLang string, uiRadius int) {
	if status < 400 {
		status = http.StatusOK
	}
	body := injectHTMLTheme(errorPageBytes, theme)
	body = injectHTMLUIAttrs(body, uiLang, uiRadius)
	writeHTML(w, status, body)
}

// ServeLogin writes the embedded Swiss Editorial Studio standalone /login page.
func ServeLogin(w http.ResponseWriter) {
	ServeLoginWithUI(w, "", "auto", 16)
}

// ServeLoginWithTheme writes the standalone /login page with an optional explicit "light" or "dark" theme.
func ServeLoginWithTheme(w http.ResponseWriter, theme string) {
	ServeLoginWithUI(w, theme, "auto", 16)
}

// ServeLoginWithUI writes the standalone /login page with theme, uiLang, and uiRadius injected on <html>.
func ServeLoginWithUI(w http.ResponseWriter, theme, uiLang string, uiRadius int) {
	body := injectHTMLTheme(loginPageBytes, theme)
	body = injectHTMLUIAttrs(body, uiLang, uiRadius)
	writeHTML(w, http.StatusOK, body)
}

// ServeAdmin serves the embedded /admin single-page console and its native ESM/CSS assets.
func ServeAdmin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rel := strings.TrimPrefix(r.URL.Path, "/admin")
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || rel == "index.html" {
		body, err := embeddedFS.ReadFile("admin/index.html")
		if err != nil {
			http.Error(w, "admin index missing", http.StatusInternalServerError)
			return
		}
		writeAsset(w, "text/html; charset=utf-8", body, r.Method == http.MethodHead)
		return
	}

	cleaned := path.Clean(rel)
	if strings.HasPrefix(cleaned, "..") || strings.Contains(cleaned, "//") {
		http.NotFound(w, r)
		return
	}

	body, err := embeddedFS.ReadFile("admin/" + cleaned)
	if err != nil && strings.HasPrefix(cleaned, "assets/") {
		trimmed := strings.TrimPrefix(cleaned, "assets/")
		if trimmed != "" {
			body, err = embeddedFS.ReadFile("admin/" + trimmed)
			if err == nil {
				cleaned = trimmed
			}
		}
	}
	if err != nil {
		// Fallback unknown SPA sub-routes without extension to index.html
		if !strings.Contains(path.Base(cleaned), ".") {
			indexBody, idxErr := embeddedFS.ReadFile("admin/index.html")
			if idxErr == nil {
				writeAsset(w, "text/html; charset=utf-8", indexBody, r.Method == http.MethodHead)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
		return
	}

	contentType := "application/octet-stream"
	switch strings.ToLower(path.Ext(cleaned)) {
	case ".html":
		contentType = "text/html; charset=utf-8"
	case ".css":
		contentType = "text/css; charset=utf-8"
	case ".js", ".mjs":
		contentType = "text/javascript; charset=utf-8"
	case ".svg":
		contentType = "image/svg+xml"
	case ".json":
		contentType = "application/json; charset=utf-8"
	}
	writeAsset(w, contentType, body, r.Method == http.MethodHead)
}

func writeAsset(w http.ResponseWriter, contentType string, body []byte, headOnly bool) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if !headOnly {
		_, _ = w.Write(body)
	}
}

func writeHTML(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
