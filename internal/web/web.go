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

func injectHTMLSingleTabAttr(body []byte, singleTabMode bool) []byte {
	if !singleTabMode {
		return body
	}
	return bytes.Replace(body, []byte("<html "), []byte(`<html data-single-tab="1" `), 1)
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

// BuildEmbedHeadSnippet generates the <base href="<prefix>/"> tag and lightweight same-origin
// subpath rewrite JS micro-shim (intercepting window.fetch, XMLHttpRequest, window.WebSocket,
// window.EventSource, navigator.sendBeacon, and history.pushState/replaceState) for reverse-proxy embedding.
func BuildEmbedHeadSnippet(embedPrefix string) string {
	pref := strings.TrimSpace(embedPrefix)
	if pref == "" || !strings.HasPrefix(pref, "/") || strings.HasSuffix(pref, "/") {
		return ""
	}
	for i := 0; i < len(pref); i++ {
		c := pref[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '/' {
			continue
		}
		return ""
	}
	quotedPref := strconv.Quote(pref)
	return `<base href="` + pref + `/">` +
		`<script data-ange-embed-shim="1">(function(){` +
		`var P=` + quotedPref + `;` +
		`window.__ANGE_EMBED_PREFIX__=P;` +
		`function rw(u){` +
		`if(typeof u!=='string'||!u)return u;` +
		`if(u.charAt(0)==='/'&&u.charAt(1)!=='/'){` +
		`if(u===P||u.indexOf(P+'/')===0)return u;` +
		`return u==='/'?(P+'/'):(P+u);` +
		`}` +
		`if(/^(https?|wss?):/i.test(u)){` +
		`try{var p=new URL(u,window.location.href);` +
		`if(p.host===window.location.host&&p.pathname!==P&&p.pathname.indexOf(P+'/')!==0){` +
		`p.pathname=(p.pathname==='/'?(P+'/'):(P+p.pathname));` +
		`return p.toString();` +
		`}}catch(e){}` +
		`}` +
		`return u;` +
		`}` +
		`window.__angeEmbedPath=rw;` +
		`if(typeof window.fetch==='function'){` +
		`var of=window.fetch.bind(window);` +
		`window.fetch=function(input,init){` +
		`try{` +
		`if(typeof input==='string'){input=rw(input);}` +
		`else if(typeof URL!=='undefined'&&input instanceof URL){input=new URL(rw(input.toString()));}` +
		`else if(typeof Request!=='undefined'&&input instanceof Request){` +
		`var nu=rw(input.url);if(nu!==input.url){input=new Request(nu,input);}` +
		`}` +
		`}catch(e){}` +
		`return of(input,init);` +
		`};` +
		`}` +
		`if(typeof XMLHttpRequest!=='undefined'&&XMLHttpRequest.prototype&&typeof XMLHttpRequest.prototype.open==='function'){` +
		`var xo=XMLHttpRequest.prototype.open;` +
		`XMLHttpRequest.prototype.open=function(m,u){` +
		`var args=Array.prototype.slice.call(arguments);` +
		`if(typeof u==='string'){args[1]=rw(u);}` +
		`else if(u&&typeof u.toString==='function'){args[1]=rw(u.toString());}` +
		`return xo.apply(this,args);` +
		`};` +
		`}` +
		`if(typeof window.WebSocket==='function'){` +
		`var OWS=window.WebSocket;` +
		`var WSW=function(url,protocols){` +
		`var target=typeof url==='string'?rw(url):(url&&url.toString?rw(url.toString()):url);` +
		`return arguments.length>1?new OWS(target,protocols):new OWS(target);` +
		`};` +
		`WSW.prototype=OWS.prototype;` +
		`WSW.CONNECTING=OWS.CONNECTING;WSW.OPEN=OWS.OPEN;WSW.CLOSING=OWS.CLOSING;WSW.CLOSED=OWS.CLOSED;` +
		`try{Object.setPrototypeOf(WSW,OWS);}catch(e){}` +
		`window.WebSocket=WSW;` +
		`}` +
		`if(typeof window.EventSource==='function'){` +
		`var OES=window.EventSource;` +
		`var ESW=function(url,init){` +
		`var target=typeof url==='string'?rw(url):(url&&url.toString?rw(url.toString()):url);` +
		`return arguments.length>1?new OES(target,init):new OES(target);` +
		`};` +
		`ESW.prototype=OES.prototype;` +
		`ESW.CONNECTING=OES.CONNECTING;ESW.OPEN=OES.OPEN;ESW.CLOSED=OES.CLOSED;` +
		`try{Object.setPrototypeOf(ESW,OES);}catch(e){}` +
		`window.EventSource=ESW;` +
		`}` +
		`if(typeof navigator!=='undefined'&&typeof navigator.sendBeacon==='function'){` +
		`var ob=navigator.sendBeacon.bind(navigator);` +
		`navigator.sendBeacon=function(url,data){return ob(typeof url==='string'?rw(url):url,data);};` +
		`}` +
		`if(typeof history!=='undefined'&&history){` +
		`if(typeof history.pushState==='function'){` +
		`var hp=history.pushState.bind(history);` +
		`history.pushState=function(s,t,u){return arguments.length>2&&typeof u==='string'?hp(s,t,rw(u)):hp.apply(history,arguments);};` +
		`}` +
		`if(typeof history.replaceState==='function'){` +
		`var hr=history.replaceState.bind(history);` +
		`history.replaceState=function(s,t,u){return arguments.length>2&&typeof u==='string'?hr(s,t,rw(u)):hr.apply(history,arguments);};` +
		`}` +
		`}` +
		`})();</script>`
}

func injectEmbedHeadAndAssets(body []byte, embedPrefix string) []byte {
	snippet := BuildEmbedHeadSnippet(embedPrefix)
	if snippet == "" {
		return body
	}
	pref := strings.TrimSpace(embedPrefix)
	out := bytes.ReplaceAll(body, []byte(`"/brand/logo.svg"`), []byte(`"`+pref+`/brand/logo.svg"`))
	out = bytes.ReplaceAll(out, []byte(`href="/admin"`), []byte(`href="`+pref+`/admin"`))
	idx := bytes.Index(bytes.ToLower(out), []byte("<head>"))
	if idx >= 0 {
		insertAt := idx + len("<head>")
		buf := make([]byte, 0, len(out)+len(snippet))
		buf = append(buf, out[:insertAt]...)
		buf = append(buf, snippet...)
		buf = append(buf, out[insertAt:]...)
		return buf
	}
	return out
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
	ServeShellWithEmbed(w, theme, immersiveMethod, uiLang, uiRadius, "")
}

// ServeShellWithEmbed writes the immersive browser shell with optional reverse-proxy embedPrefix shim injection.
func ServeShellWithEmbed(w http.ResponseWriter, theme, immersiveMethod, uiLang string, uiRadius int, embedPrefix string) {
	ServeShellWithSingleTab(w, theme, immersiveMethod, uiLang, uiRadius, embedPrefix, false)
}

// ServeShellWithSingleTab writes the immersive browser shell with optional singleTabMode and embedPrefix injection.
func ServeShellWithSingleTab(w http.ResponseWriter, theme, immersiveMethod, uiLang string, uiRadius int, embedPrefix string, singleTabMode bool) {
	body := injectHTMLTheme(shellPageBytes, theme)
	body = injectHTMLImmersiveMethod(body, immersiveMethod)
	body = injectHTMLSingleTabAttr(body, singleTabMode)
	body = injectHTMLUIAttrs(body, uiLang, uiRadius)
	body = injectEmbedHeadAndAssets(body, embedPrefix)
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
	ServeWakingWithEmbed(w, theme, uiLang, uiRadius, "")
}

// ServeWakingWithEmbed writes the /waking progress page with optional reverse-proxy embedPrefix shim injection.
func ServeWakingWithEmbed(w http.ResponseWriter, theme, uiLang string, uiRadius int, embedPrefix string) {
	body := injectHTMLTheme(wakingPageBytes, theme)
	body = injectHTMLUIAttrs(body, uiLang, uiRadius)
	body = injectEmbedHeadAndAssets(body, embedPrefix)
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
	ServeErrorWithEmbed(w, status, theme, uiLang, uiRadius, "")
}

// ServeErrorWithEmbed writes the /error page with optional reverse-proxy embedPrefix shim injection.
func ServeErrorWithEmbed(w http.ResponseWriter, status int, theme, uiLang string, uiRadius int, embedPrefix string) {
	if status < 400 {
		status = http.StatusOK
	}
	body := injectHTMLTheme(errorPageBytes, theme)
	body = injectHTMLUIAttrs(body, uiLang, uiRadius)
	body = injectEmbedHeadAndAssets(body, embedPrefix)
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
