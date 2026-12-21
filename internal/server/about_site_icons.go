package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	aboutSiteIconTotalTimeout = 10 * time.Second
	aboutSiteIconReqTimeout   = 5 * time.Second
	aboutSiteIconMaxHTMLBytes = 128 * 1024
	aboutSiteIconMaxImgBytes  = 512 * 1024
	aboutSiteIconMaxRedirects = 5
	aboutSiteIconSuccessTTL   = 6 * time.Hour
	aboutSiteIconFailureTTL   = 15 * time.Second

	aboutSiteIconSVGCSP = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; sandbox"
	aboutSiteIconUA     = "AnGe-Chrome-Gateway/0.3 (+site-icon)"
)

var aboutEcosystemSiteTargets = map[string]string{
	"openbox":  "https://open-box.sbs",
	"opendoor": "https://ai.opendoor.sbs",
	"downman":  "https://downman.sbs",
	"topip":    "https://topip.sbs",
	"market":   "https://blog.angeworld.cc/market",
}

type cachedAboutSiteIcon struct {
	contentType string
	body        []byte
	failed      bool
	expiresAt   time.Time
}

type aboutIconCandidate struct {
	rawURL string
	score  int
}

type aboutSiteIconResolver struct {
	targetsMu sync.RWMutex
	targets   map[string]string

	clientMu     sync.RWMutex
	customClient *http.Client
	transport    http.RoundTripper

	keyLocks sync.Map // map[string]*sync.Mutex

	cacheMu sync.RWMutex
	cache   map[string]cachedAboutSiteIcon
	nowFn   func() time.Time
}

func newAboutSiteIconResolver() *aboutSiteIconResolver {
	cp := make(map[string]string, len(aboutEcosystemSiteTargets))
	for k, v := range aboutEcosystemSiteTargets {
		cp[k] = v
	}
	return &aboutSiteIconResolver{
		targets:   cp,
		transport: newAboutSiteIconTransport(),
		cache:     make(map[string]cachedAboutSiteIcon),
		nowFn:     time.Now,
	}
}

func newAboutSiteIconTransport() *http.Transport {
	dialer := &net.Dialer{
		Timeout:   4 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %s", host)
			}
			for _, ipAddr := range ips {
				if !isAllowedAboutIconRemoteIP(ipAddr.IP) {
					return nil, fmt.Errorf("blocked non-public IP %s for %s", ipAddr.IP.String(), host)
				}
			}
			var lastErr error
			for _, ipAddr := range ips {
				conn, dErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if dErr == nil {
					return conn, nil
				}
				lastErr = dErr
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("unable to dial %s", addr)
		},
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   4 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
	}
}

// isAllowedAboutIconRemoteIP allows public unicast IPs and Fake-IP benchmark range (198.18.0.0/15)
// used by Clash / sing-box / Open-Box transparent gateways while blocking loopback, RFC1918, and link-local/metadata IPs.
func isAllowedAboutIconRemoteIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		// Explicitly allow Fake-IP / RFC 2544 range 198.18.0.0/15 (198.18.0.0 - 198.19.255.255)
		if ip4[0] == 198 && (ip4[1]&0xfe) == 18 {
			return true
		}
		// Block 0.0.0.0/8 and CGNAT 100.64.0.0/10
		if ip4[0] == 0 || (ip4[0] == 100 && (ip4[1]&0xc0) == 64) {
			return false
		}
		if ip4.IsLoopback() || ip4.IsPrivate() || ip4.IsLinkLocalUnicast() || ip4.IsLinkLocalMulticast() || ip4.IsMulticast() || ip4.IsUnspecified() {
			return false
		}
		return ip4.IsGlobalUnicast()
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	return ip.IsGlobalUnicast()
}

func isAllowedAboutTargetHost(candidateHost, targetHost string) bool {
	ch := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(candidateHost), "."))
	th := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(targetHost), "."))
	if ch == "" || th == "" {
		return false
	}
	return ch == th || strings.HasSuffix(ch, "."+th)
}

func (r *aboutSiteIconResolver) setTargetsForTest(targets map[string]string) {
	cp := make(map[string]string, len(targets))
	for k, v := range targets {
		cp[strings.ToLower(strings.TrimSpace(k))] = v
	}
	r.targetsMu.Lock()
	r.targets = cp
	r.targetsMu.Unlock()

	r.cacheMu.Lock()
	r.cache = make(map[string]cachedAboutSiteIcon)
	r.cacheMu.Unlock()
}

func (r *aboutSiteIconResolver) setHTTPClientForTest(cli *http.Client) {
	r.clientMu.Lock()
	r.customClient = cli
	r.clientMu.Unlock()

	r.cacheMu.Lock()
	r.cache = make(map[string]cachedAboutSiteIcon)
	r.cacheMu.Unlock()
}

func (r *aboutSiteIconResolver) lookupTarget(key string) (string, bool) {
	r.targetsMu.RLock()
	defer r.targetsMu.RUnlock()
	u, ok := r.targets[key]
	return u, ok
}

func (r *aboutSiteIconResolver) clientForHost(targetHost string) *http.Client {
	r.clientMu.RLock()
	custom := r.customClient
	tr := r.transport
	r.clientMu.RUnlock()

	if custom != nil && custom.Transport != nil {
		tr = custom.Transport
	}
	timeout := aboutSiteIconReqTimeout
	if custom != nil && custom.Timeout > 0 {
		timeout = custom.Timeout
	}

	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= aboutSiteIconMaxRedirects {
				return errors.New("too many redirects")
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("disallowed redirect scheme %q", req.URL.Scheme)
			}
			if !isAllowedAboutTargetHost(req.URL.Hostname(), targetHost) {
				return fmt.Errorf("disallowed cross-host redirect to %q", req.URL.Hostname())
			}
			return nil
		},
	}
}

func (r *aboutSiteIconResolver) lockForKey(key string) *sync.Mutex {
	if v, ok := r.keyLocks.Load(key); ok {
		return v.(*sync.Mutex)
	}
	actual, _ := r.keyLocks.LoadOrStore(key, &sync.Mutex{})
	return actual.(*sync.Mutex)
}

func (r *aboutSiteIconResolver) now() time.Time {
	if r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

var errSiteIconNotAllowlisted = errors.New("site icon key not in allowlist")

func (r *aboutSiteIconResolver) resolve(key string) (string, []byte, error) {
	siteURL, ok := r.lookupTarget(key)
	if !ok {
		return "", nil, errSiteIconNotAllowlisted
	}

	now := r.now()
	r.cacheMu.RLock()
	if entry, hit := r.cache[key]; hit && now.Before(entry.expiresAt) {
		r.cacheMu.RUnlock()
		if entry.failed {
			return "", nil, errors.New("cached site icon probe failure")
		}
		return entry.contentType, entry.body, nil
	}
	r.cacheMu.RUnlock()

	keyMu := r.lockForKey(key)
	keyMu.Lock()
	defer keyMu.Unlock()

	now = r.now()
	r.cacheMu.RLock()
	if entry, hit := r.cache[key]; hit && now.Before(entry.expiresAt) {
		r.cacheMu.RUnlock()
		if entry.failed {
			return "", nil, errors.New("cached site icon probe failure")
		}
		return entry.contentType, entry.body, nil
	}
	r.cacheMu.RUnlock()

	ct, body, err := r.probeSiteIcon(siteURL)
	storeNow := r.now()
	r.cacheMu.Lock()
	if err != nil {
		r.cache[key] = cachedAboutSiteIcon{
			failed:    true,
			expiresAt: storeNow.Add(aboutSiteIconFailureTTL),
		}
	} else {
		r.cache[key] = cachedAboutSiteIcon{
			contentType: ct,
			body:        body,
			expiresAt:   storeNow.Add(aboutSiteIconSuccessTTL),
		}
	}
	r.cacheMu.Unlock()

	if err != nil {
		return "", nil, err
	}
	return ct, body, nil
}

func (r *aboutSiteIconResolver) probeSiteIcon(rawSiteURL string) (string, []byte, error) {
	parsedSite, err := url.Parse(strings.TrimSpace(rawSiteURL))
	if err != nil || (parsedSite.Scheme != "http" && parsedSite.Scheme != "https") || parsedSite.Hostname() == "" {
		return "", nil, errors.New("invalid allowlist target URL")
	}
	targetHost := parsedSite.Hostname()
	cli := r.clientForHost(targetHost)

	totalCtx, totalCancel := context.WithTimeout(context.Background(), aboutSiteIconTotalTimeout)
	defer totalCancel()

	pageBase, htmlBytes := fetchAboutSiteHomepageHTML(totalCtx, cli, parsedSite, targetHost)

	candidates := collectRankedAboutIconCandidates(htmlBytes, pageBase, parsedSite, targetHost)
	for _, cand := range candidates {
		if totalCtx.Err() != nil {
			break
		}
		ct, imgBytes, dlErr := downloadAndValidateAboutIcon(totalCtx, cli, cand.rawURL)
		if dlErr == nil {
			return ct, imgBytes, nil
		}
	}
	return "", nil, errors.New("no valid site icon found across candidates")
}

func fetchAboutSiteHomepageHTML(parentCtx context.Context, cli *http.Client, parsedSite *url.URL, targetHost string) (*url.URL, []byte) {
	reqCtx, cancel := context.WithTimeout(parentCtx, aboutSiteIconReqTimeout)
	defer cancel()

	pageBase := parsedSite
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, parsedSite.String(), nil)
	if err != nil {
		return pageBase, nil
	}
	req.Header.Set("User-Agent", aboutSiteIconUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5")

	resp, err := cli.Do(req)
	if err != nil {
		return pageBase, nil
	}
	defer resp.Body.Close()

	if resp.Request != nil && resp.Request.URL != nil && isAllowedAboutTargetHost(resp.Request.URL.Hostname(), targetHost) {
		pageBase = resp.Request.URL
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return pageBase, nil
	}
	htmlBytes, _ := io.ReadAll(io.LimitReader(resp.Body, aboutSiteIconMaxHTMLBytes))
	return pageBase, htmlBytes
}

func downloadAndValidateAboutIcon(parentCtx context.Context, cli *http.Client, rawIconURL string) (string, []byte, error) {
	reqCtx, cancel := context.WithTimeout(parentCtx, aboutSiteIconReqTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawIconURL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", aboutSiteIconUA)
	req.Header.Set("Accept", "image/svg+xml,image/png,image/webp,image/x-icon,image/*;q=0.9,*/*;q=0.1")

	resp, err := cli.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, aboutSiteIconMaxImgBytes+1))
	if err != nil {
		return "", nil, err
	}
	if len(body) == 0 || len(body) > aboutSiteIconMaxImgBytes {
		return "", nil, errors.New("empty or oversized icon payload")
	}

	ct, ok := validateAboutSiteIconBytes(body)
	if !ok {
		return "", nil, errors.New("invalid or unsafe icon format")
	}
	return ct, body, nil
}

// collectRankedAboutIconCandidates extracts <link rel="...icon..."> hrefs from HTML, appends root
// /favicon.svg and /favicon.ico fallbacks, deduplicates, and ranks SVG highest -> PNG/WebP -> GIF/JPEG -> ICO.
func collectRankedAboutIconCandidates(htmlBytes []byte, pageBase, originSite *url.URL, targetHost string) []aboutIconCandidate {
	scoreByURL := make(map[string]int, 8)
	order := make([]string, 0, 8)

	record := func(raw string, score int) {
		if raw == "" {
			return
		}
		if prev, exists := scoreByURL[raw]; exists {
			if score > prev {
				scoreByURL[raw] = score
			}
			return
		}
		scoreByURL[raw] = score
		order = append(order, raw)
	}

	if len(htmlBytes) > 0 && pageBase != nil {
		for _, tag := range extractHTMLLinkTags(string(htmlBytes)) {
			relAttr := strings.ToLower(strings.TrimSpace(tag["rel"]))
			hrefAttr := strings.TrimSpace(html.UnescapeString(tag["href"]))
			if relAttr == "" || hrefAttr == "" {
				continue
			}
			isIconRel := false
			isAppleTouch := false
			for _, tok := range strings.Fields(relAttr) {
				switch tok {
				case "icon":
					isIconRel = true
				case "apple-touch-icon", "apple-touch-icon-precomposed":
					isIconRel = true
					isAppleTouch = true
				}
			}
			if !isIconRel {
				continue
			}

			ref, err := url.Parse(hrefAttr)
			if err != nil {
				continue
			}
			resolved := pageBase.ResolveReference(ref)
			scheme := strings.ToLower(resolved.Scheme)
			if (scheme != "http" && scheme != "https") || !isAllowedAboutTargetHost(resolved.Hostname(), targetHost) {
				continue
			}
			resolved.Fragment = ""
			score := scoreAboutIconCandidate(resolved.Path, tag["type"], isAppleTouch, true)
			record(resolved.String(), score)
		}
	}

	appendOriginFallbacks := func(u *url.URL) {
		if u == nil || u.Host == "" || !isAllowedAboutTargetHost(u.Hostname(), targetHost) {
			return
		}
		rootSVG := u.Scheme + "://" + u.Host + "/favicon.svg"
		rootICO := u.Scheme + "://" + u.Host + "/favicon.ico"
		record(rootSVG, scoreAboutIconCandidate("/favicon.svg", "image/svg+xml", false, false))
		record(rootICO, scoreAboutIconCandidate("/favicon.ico", "image/x-icon", false, false))
	}
	appendOriginFallbacks(pageBase)
	appendOriginFallbacks(originSite)

	out := make([]aboutIconCandidate, 0, len(order))
	for _, u := range order {
		out = append(out, aboutIconCandidate{rawURL: u, score: scoreByURL[u]})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].score > out[j].score
	})
	return out
}

func scoreAboutIconCandidate(urlPath, mimeType string, isAppleTouch, fromLinkTag bool) int {
	lp := strings.ToLower(strings.TrimSpace(urlPath))
	lt := strings.ToLower(strings.TrimSpace(mimeType))

	linkBonus := 0
	if fromLinkTag {
		linkBonus = 10
	}

	switch {
	case strings.Contains(lt, "svg") || strings.HasSuffix(lp, ".svg"):
		return 400 + linkBonus
	case strings.Contains(lt, "png") || strings.HasSuffix(lp, ".png") ||
		strings.Contains(lt, "webp") || strings.HasSuffix(lp, ".webp"):
		if isAppleTouch {
			return 290 + linkBonus
		}
		return 310 + linkBonus
	case strings.Contains(lt, "gif") || strings.HasSuffix(lp, ".gif") ||
		strings.Contains(lt, "jpeg") || strings.Contains(lt, "jpg") ||
		strings.HasSuffix(lp, ".jpg") || strings.HasSuffix(lp, ".jpeg"):
		return 210 + linkBonus
	case strings.Contains(lt, "icon") || strings.HasSuffix(lp, ".ico"):
		return 100 + linkBonus
	default:
		return 160 + linkBonus
	}
}

// extractHTMLLinkTags scans HTML up to </head> (or full snippet) and extracts attribute maps for all <link ...> elements.
func extractHTMLLinkTags(src string) []map[string]string {
	var out []map[string]string
	lower := strings.ToLower(src)
	idx := 0
	n := len(src)

	for idx < n {
		pos := strings.Index(lower[idx:], "<link")
		if pos < 0 {
			break
		}
		start := idx + pos + len("<link")
		if start >= n {
			break
		}
		nextCh := lower[start]
		if nextCh != ' ' && nextCh != '\t' && nextCh != '\r' && nextCh != '\n' && nextCh != '/' && nextCh != '>' {
			idx = start
			continue
		}

		end := findHTMLTagClose(src, start)
		if end < 0 {
			break
		}
		attrChunk := src[start:end]
		attrs := parseHTMLTagAttributes(attrChunk)
		if len(attrs) > 0 {
			out = append(out, attrs)
		}
		idx = end + 1
	}
	return out
}

func findHTMLTagClose(src string, from int) int {
	var quote byte
	for i := from; i < len(src); i++ {
		c := src[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			return i
		}
	}
	return -1
}

func parseHTMLTagAttributes(chunk string) map[string]string {
	attrs := make(map[string]string, 4)
	i := 0
	n := len(chunk)

	skipSpace := func() {
		for i < n && (chunk[i] == ' ' || chunk[i] == '\t' || chunk[i] == '\r' || chunk[i] == '\n' || chunk[i] == '/') {
			i++
		}
	}

	for {
		skipSpace()
		if i >= n {
			break
		}
		nameStart := i
		for i < n && chunk[i] != '=' && chunk[i] != ' ' && chunk[i] != '\t' && chunk[i] != '\r' && chunk[i] != '\n' && chunk[i] != '/' {
			i++
		}
		name := strings.ToLower(strings.TrimSpace(chunk[nameStart:i]))
		for i < n && (chunk[i] == ' ' || chunk[i] == '\t' || chunk[i] == '\r' || chunk[i] == '\n') {
			i++
		}
		if name == "" {
			i++
			continue
		}
		if i >= n || chunk[i] != '=' {
			attrs[name] = ""
			continue
		}
		i++ // skip '='
		for i < n && (chunk[i] == ' ' || chunk[i] == '\t' || chunk[i] == '\r' || chunk[i] == '\n') {
			i++
		}
		if i >= n {
			attrs[name] = ""
			break
		}
		if chunk[i] == '"' || chunk[i] == '\'' {
			q := chunk[i]
			i++
			valStart := i
			for i < n && chunk[i] != q {
				i++
			}
			attrs[name] = chunk[valStart:i]
			if i < n && chunk[i] == q {
				i++
			}
		} else {
			valStart := i
			for i < n && chunk[i] != ' ' && chunk[i] != '\t' && chunk[i] != '\r' && chunk[i] != '\n' {
				i++
			}
			val := strings.TrimSuffix(chunk[valStart:i], "/")
			attrs[name] = val
		}
	}
	return attrs
}

// validateAboutSiteIconBytes verifies image magic bytes and safe root-<svg> documents,
// strictly rejecting HTML pages, scripts, event handlers, or corrupt payloads.
func validateAboutSiteIconBytes(body []byte) (string, bool) {
	if len(body) == 0 {
		return "", false
	}
	// PNG: 89 50 4E 47 0D 0A 1A 0A
	if len(body) >= 8 && bytes.Equal(body[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) {
		return "image/png", true
	}
	// JPEG: FF D8 FF
	if len(body) >= 3 && body[0] == 0xff && body[1] == 0xd8 && body[2] == 0xff {
		return "image/jpeg", true
	}
	// GIF: GIF87a or GIF89a
	if len(body) >= 6 && (bytes.Equal(body[:6], []byte("GIF87a")) || bytes.Equal(body[:6], []byte("GIF89a"))) {
		return "image/gif", true
	}
	// WebP: RIFF....WEBP
	if len(body) >= 12 && bytes.Equal(body[:4], []byte("RIFF")) && bytes.Equal(body[8:12], []byte("WEBP")) {
		return "image/webp", true
	}
	// ICO: 00 00 01 00 (or 00 00 02 00) with >= 1 icon directory entry
	if len(body) >= 6 && body[0] == 0x00 && body[1] == 0x00 && (body[2] == 0x01 || body[2] == 0x02) && body[3] == 0x00 && (body[4]|body[5]) != 0 {
		return "image/x-icon", true
	}
	// Safe standalone SVG
	if validateSafeSVGIcon(body) {
		return "image/svg+xml; charset=utf-8", true
	}
	return "", false
}

func validateSafeSVGIcon(body []byte) bool {
	trimmed := bytes.TrimPrefix(body, []byte{0xef, 0xbb, 0xbf})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) < 12 {
		return false
	}

	lower := strings.ToLower(string(trimmed))
	// Reject HTML fallback pages or dangerous script/handler constructs
	for _, forbidden := range []string{
		"<!doctype html",
		"<html",
		"<script",
		"javascript:",
		"vbscript:",
		"<foreignobject",
		"onload=",
		"onerror=",
		"onclick=",
		"onmouseover=",
	} {
		if strings.Contains(lower, forbidden) {
			return false
		}
	}

	// Advance past XML prolog, comments, and optional <!DOCTYPE svg ...> to confirm root element is <svg
	cur := lower
	for {
		cur = strings.TrimSpace(cur)
		if strings.HasPrefix(cur, "<?xml") {
			end := strings.Index(cur, "?>")
			if end < 0 {
				return false
			}
			cur = cur[end+2:]
			continue
		}
		if strings.HasPrefix(cur, "<!--") {
			end := strings.Index(cur, "-->")
			if end < 0 {
				return false
			}
			cur = cur[end+3:]
			continue
		}
		if strings.HasPrefix(cur, "<!doctype svg") {
			end := strings.IndexByte(cur, '>')
			if end < 0 {
				return false
			}
			cur = cur[end+1:]
			continue
		}
		break
	}

	if !strings.HasPrefix(cur, "<svg") {
		return false
	}
	if len(cur) > 4 {
		ch := cur[4]
		if ch != ' ' && ch != '\t' && ch != '\r' && ch != '\n' && ch != '>' && ch != '/' {
			return false
		}
	}
	return strings.Contains(cur, "</svg>") || strings.Contains(cur, "/>")
}

func (s *Server) handleAdminAboutSiteIcon(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}

	key := strings.ToLower(strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/about/site-icon/"), "/"))
	if key == "" || strings.Contains(key, "/") || s.aboutIcons == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "site_icon_not_found"})
		return
	}

	ct, body, err := s.aboutIcons.resolve(key)
	if err != nil {
		if errors.Is(err, errSiteIconNotAllowlisted) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "site_icon_not_found"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "site_icon_unavailable",
			"message": err.Error(),
		})
		return
	}

	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, max-age=3600")
	if strings.HasPrefix(ct, "image/svg+xml") {
		h.Set("Content-Security-Policy", aboutSiteIconSVGCSP)
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}
