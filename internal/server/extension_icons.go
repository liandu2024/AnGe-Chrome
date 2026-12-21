package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/store"
)

const (
	extensionIconReqTimeout   = 5 * time.Second
	extensionIconMaxHTMLBytes = 2 * 1024 * 1024
	extensionIconMaxImgBytes  = 512 * 1024
	extensionIconMaxRedirects = 5
	extensionIconSuccessTTL   = 24 * time.Hour
	extensionIconFailureTTL   = 20 * time.Second
	extensionIconUA           = "AnGe-Chrome-Gateway/0.3 (+extension-icon)"
)

var (
	errExtensionIconUnavailable = errors.New("extension icon unavailable")

	extStorePrimaryHost   = strings.Join([]string{"chromewebstore", "google", "com"}, ".")
	extStoreLegacyHost    = strings.Join([]string{"chrome", "google", "com"}, ".")
	extStoreCDNSuffixMain = "." + strings.Join([]string{"googleusercontent", "com"}, ".")
	extStoreCDNSuffixAlt  = "." + strings.Join([]string{"ggpht", "com"}, ".")
)

type cachedExtensionIcon struct {
	contentType string
	body        []byte
	failed      bool
	expiresAt   time.Time
}

type extensionIconDiskMeta struct {
	ContentType   string `json:"contentType"`
	UpdatedAtUnix int64  `json:"updatedAtUnix"`
}

type localExtensionIconFetchFunc func(ctx context.Context, extID string) (string, []byte, error)

type extensionIconResolver struct {
	cacheDir  string
	stateless bool

	fetchMu      sync.RWMutex
	localFetcher localExtensionIconFetchFunc
	customClient *http.Client
	transport    http.RoundTripper

	keyLocks sync.Map // map[string]*sync.Mutex

	cacheMu sync.RWMutex
	cache   map[string]cachedExtensionIcon
	nowFn   func() time.Time
}

func newExtensionIconResolver(dataDir string, stateless bool, localFetcher localExtensionIconFetchFunc) *extensionIconResolver {
	var cacheDir string
	if !stateless && strings.TrimSpace(dataDir) != "" {
		cacheDir = filepath.Join(strings.TrimSpace(dataDir), "extension-icons")
	}
	return &extensionIconResolver{
		cacheDir:     cacheDir,
		stateless:    stateless,
		localFetcher: localFetcher,
		transport:    newAboutSiteIconTransport(),
		cache:        make(map[string]cachedExtensionIcon),
		nowFn:        time.Now,
	}
}

func (r *extensionIconResolver) setHTTPClientForTest(cli *http.Client) {
	r.fetchMu.Lock()
	r.customClient = cli
	r.fetchMu.Unlock()
}

func (r *extensionIconResolver) setLocalFetcherForTest(fn localExtensionIconFetchFunc) {
	r.fetchMu.Lock()
	r.localFetcher = fn
	r.fetchMu.Unlock()
}

func (r *extensionIconResolver) now() time.Time {
	r.cacheMu.RLock()
	fn := r.nowFn
	r.cacheMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (r *extensionIconResolver) lockForID(extID string) *sync.Mutex {
	if v, ok := r.keyLocks.Load(extID); ok {
		return v.(*sync.Mutex)
	}
	m := &sync.Mutex{}
	actual, _ := r.keyLocks.LoadOrStore(extID, m)
	return actual.(*sync.Mutex)
}

// isAllowedExtensionStoreHost strictly enforces the SSRF hostname allowlist for Chrome Web Store
// fallback icon fetching (only the official store domains and image CDN subdomains).
func isAllowedExtensionStoreHost(rawHost string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
	if h == "" {
		return false
	}
	if hostOnly, _, err := net.SplitHostPort(h); err == nil {
		h = strings.TrimSuffix(hostOnly, ".")
	}
	if net.ParseIP(h) != nil {
		return false
	}
	if h == extStorePrimaryHost || h == extStoreLegacyHost {
		return true
	}
	if strings.HasSuffix(h, extStoreCDNSuffixMain) && len(h) > len(extStoreCDNSuffixMain) {
		return true
	}
	if strings.HasSuffix(h, extStoreCDNSuffixAlt) && len(h) > len(extStoreCDNSuffixAlt) {
		return true
	}
	return false
}

func (r *extensionIconResolver) storeHTTPClient() *http.Client {
	r.fetchMu.RLock()
	base := r.customClient
	tr := r.transport
	r.fetchMu.RUnlock()

	timeout := extensionIconReqTimeout
	if base != nil {
		if base.Transport != nil {
			tr = base.Transport
		}
		if base.Timeout > 0 {
			timeout = base.Timeout
		}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= extensionIconMaxRedirects {
				return errors.New("too many redirects")
			}
			if !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("redirect to non-https scheme %q blocked", req.URL.Scheme)
			}
			if !isAllowedExtensionStoreHost(req.URL.Hostname()) {
				return fmt.Errorf("redirect to non-allowlisted host %q blocked", req.URL.Hostname())
			}
			return nil
		},
	}
}

func (r *extensionIconResolver) readDiskCache(extID string, now time.Time) (string, []byte, bool) {
	if r.stateless || r.cacheDir == "" {
		return "", nil, false
	}
	metaPath := filepath.Join(r.cacheDir, extID+".meta.json")
	binPath := filepath.Join(r.cacheDir, extID+".bin")

	metaRaw, err := os.ReadFile(metaPath)
	if err != nil {
		return "", nil, false
	}
	var meta extensionIconDiskMeta
	if err := json.Unmarshal(metaRaw, &meta); err != nil || meta.UpdatedAtUnix <= 0 {
		return "", nil, false
	}
	age := now.Sub(time.Unix(meta.UpdatedAtUnix, 0))
	if age >= extensionIconSuccessTTL {
		return "", nil, false
	}

	f, err := os.Open(binPath)
	if err != nil {
		return "", nil, false
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, extensionIconMaxImgBytes+1))
	_ = f.Close()
	if readErr != nil || len(raw) == 0 || len(raw) > extensionIconMaxImgBytes {
		return "", nil, false
	}
	ct, ok := validateAboutSiteIconBytes(raw)
	if !ok {
		return "", nil, false
	}
	return ct, raw, true
}

func (r *extensionIconResolver) writeDiskCache(extID, contentType string, body []byte, now time.Time) {
	if r.stateless || r.cacheDir == "" || len(body) == 0 || len(body) > extensionIconMaxImgBytes {
		return
	}
	if err := os.MkdirAll(r.cacheDir, 0o700); err != nil {
		return
	}
	binPath := filepath.Join(r.cacheDir, extID+".bin")
	metaPath := filepath.Join(r.cacheDir, extID+".meta.json")

	tmpBin := fmt.Sprintf("%s.tmp-%d", binPath, now.UnixNano())
	if err := os.WriteFile(tmpBin, body, 0o600); err != nil {
		_ = os.Remove(tmpBin)
		return
	}
	if err := os.Rename(tmpBin, binPath); err != nil {
		_ = os.Remove(tmpBin)
		return
	}

	metaBytes, err := json.Marshal(extensionIconDiskMeta{
		ContentType:   contentType,
		UpdatedAtUnix: now.Unix(),
	})
	if err != nil {
		return
	}
	tmpMeta := fmt.Sprintf("%s.tmp-%d", metaPath, now.UnixNano())
	if err := os.WriteFile(tmpMeta, metaBytes, 0o600); err != nil {
		_ = os.Remove(tmpMeta)
		return
	}
	if err := os.Rename(tmpMeta, metaPath); err != nil {
		_ = os.Remove(tmpMeta)
	}
}

func (r *extensionIconResolver) resolve(ctx context.Context, extID string) (string, []byte, error) {
	cleanID := strings.ToLower(strings.TrimSpace(extID))
	if !store.IsValidChromeExtensionID(cleanID) {
		return "", nil, errors.New("invalid extension id")
	}

	now := r.now()
	r.cacheMu.RLock()
	if hit, ok := r.cache[cleanID]; ok && now.Before(hit.expiresAt) {
		r.cacheMu.RUnlock()
		if hit.failed {
			return "", nil, errExtensionIconUnavailable
		}
		return hit.contentType, hit.body, nil
	}
	r.cacheMu.RUnlock()

	mu := r.lockForID(cleanID)
	mu.Lock()
	defer mu.Unlock()

	now = r.now()
	r.cacheMu.RLock()
	if hit, ok := r.cache[cleanID]; ok && now.Before(hit.expiresAt) {
		r.cacheMu.RUnlock()
		if hit.failed {
			return "", nil, errExtensionIconUnavailable
		}
		return hit.contentType, hit.body, nil
	}
	r.cacheMu.RUnlock()

	// 1. Check persistent disk cache (24h TTL)
	if ct, body, ok := r.readDiskCache(cleanID, now); ok {
		r.cacheMu.Lock()
		r.cache[cleanID] = cachedExtensionIcon{
			contentType: ct,
			body:        body,
			expiresAt:   now.Add(extensionIconSuccessTTL),
		}
		r.cacheMu.Unlock()
		return ct, body, nil
	}

	// 2. Try extracting directly from standalone/admin container extension bundle when awake
	r.fetchMu.RLock()
	localFn := r.localFetcher
	r.fetchMu.RUnlock()
	if localFn != nil {
		if _, rawBody, lErr := localFn(ctx, cleanID); lErr == nil && len(rawBody) > 0 && len(rawBody) <= extensionIconMaxImgBytes {
			if validCT, ok := validateAboutSiteIconBytes(rawBody); ok {
				storeNow := r.now()
				r.writeDiskCache(cleanID, validCT, rawBody, storeNow)
				r.cacheMu.Lock()
				r.cache[cleanID] = cachedExtensionIcon{
					contentType: validCT,
					body:        rawBody,
					expiresAt:   storeNow.Add(extensionIconSuccessTTL),
				}
				r.cacheMu.Unlock()
				return validCT, rawBody, nil
			}
		}
	}

	// 3. Fallback: fetch Chrome Web Store detail page og:image / CDN icon under strict SSRF allowlist
	if validCT, rawBody, sErr := r.fetchFromChromeWebStore(ctx, cleanID); sErr == nil {
		storeNow := r.now()
		r.writeDiskCache(cleanID, validCT, rawBody, storeNow)
		r.cacheMu.Lock()
		r.cache[cleanID] = cachedExtensionIcon{
			contentType: validCT,
			body:        rawBody,
			expiresAt:   storeNow.Add(extensionIconSuccessTTL),
		}
		r.cacheMu.Unlock()
		return validCT, rawBody, nil
	}

	// 4. Negative cache for 20s so newly installing extensions quickly pick up their real logo once ready
	failNow := r.now()
	r.cacheMu.Lock()
	r.cache[cleanID] = cachedExtensionIcon{
		failed:    true,
		expiresAt: failNow.Add(extensionIconFailureTTL),
	}
	r.cacheMu.Unlock()
	return "", nil, errExtensionIconUnavailable
}

func (r *extensionIconResolver) fetchFromChromeWebStore(ctx context.Context, extID string) (string, []byte, error) {
	detailURL := (&url.URL{
		Scheme: "https",
		Host:   extStorePrimaryHost,
		Path:   "/detail/" + extID,
	}).String()

	cli := r.storeHTTPClient()

	pageCtx, pageCancel := context.WithTimeout(ctx, extensionIconReqTimeout)
	defer pageCancel()

	req, err := http.NewRequestWithContext(pageCtx, http.MethodGet, detailURL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", extensionIconUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5")

	resp, err := cli.Do(req)
	if err != nil {
		return "", nil, err
	}
	htmlBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, extensionIconMaxHTMLBytes))
	_ = resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK || len(htmlBytes) == 0 {
		return "", nil, errExtensionIconUnavailable
	}
	if resp.Request != nil && resp.Request.URL != nil {
		if !strings.EqualFold(resp.Request.URL.Scheme, "https") || !isAllowedExtensionStoreHost(resp.Request.URL.Hostname()) {
			return "", nil, errExtensionIconUnavailable
		}
	}

	candidates := extractWebStoreIconURLs(string(htmlBytes))
	for _, iconURL := range candidates {
		u, pErr := url.Parse(iconURL)
		if pErr != nil || !strings.EqualFold(u.Scheme, "https") || !isAllowedExtensionStoreHost(u.Hostname()) {
			continue
		}
		imgCtx, imgCancel := context.WithTimeout(ctx, extensionIconReqTimeout)
		imgReq, reqErr := http.NewRequestWithContext(imgCtx, http.MethodGet, u.String(), nil)
		if reqErr != nil {
			imgCancel()
			continue
		}
		imgReq.Header.Set("User-Agent", extensionIconUA)
		imgReq.Header.Set("Accept", "image/webp,image/png,image/svg+xml,image/*,*/*;q=0.5")

		imgResp, doErr := cli.Do(imgReq)
		if doErr != nil {
			imgCancel()
			continue
		}
		rawImg, imgReadErr := io.ReadAll(io.LimitReader(imgResp.Body, extensionIconMaxImgBytes+1))
		_ = imgResp.Body.Close()
		imgCancel()

		if imgReadErr != nil || imgResp.StatusCode != http.StatusOK || len(rawImg) == 0 || len(rawImg) > extensionIconMaxImgBytes {
			continue
		}
		if imgResp.Request != nil && imgResp.Request.URL != nil {
			if !strings.EqualFold(imgResp.Request.URL.Scheme, "https") || !isAllowedExtensionStoreHost(imgResp.Request.URL.Hostname()) {
				continue
			}
		}
		if validCT, ok := validateAboutSiteIconBytes(rawImg); ok {
			return validCT, rawImg, nil
		}
	}
	return "", nil, errExtensionIconUnavailable
}

// isIgnoredWebStoreAvatarURL filters out generic Google account / One-Bar default avatar URLs
// (such as /ogw/default-user=s83 or /ogw/...) that appear early in Chrome Web Store HTML.
func isIgnoredWebStoreAvatarURL(u *url.URL) bool {
	if u == nil {
		return true
	}
	lp := strings.ToLower(u.EscapedPath())
	if lp == "" {
		lp = strings.ToLower(u.Path)
	}
	if strings.Contains(lp, "/ogw/") || strings.HasPrefix(lp, "/ogw") || strings.Contains(lp, "default-user") {
		return true
	}
	if lq := strings.ToLower(u.RawQuery); strings.Contains(lq, "default-user") {
		return true
	}
	return false
}

// extractWebStoreIconURLs parses <meta property="og:image" content="..."> (and twitter:image / itemprop="image")
// from Chrome Web Store HTML, falling back to inline allowlisted CDN image URLs.
func extractWebStoreIconURLs(pageHTML string) []string {
	var out []string
	seen := make(map[string]struct{}, 4)
	httpsPrefix := "https:" + "//"
	addCandidate := func(raw string) {
		s := strings.TrimSpace(html.UnescapeString(raw))
		if strings.HasPrefix(s, "//") {
			s = "https:" + s
		}
		u, err := url.Parse(s)
		if err != nil || !strings.EqualFold(u.Scheme, "https") || !isAllowedExtensionStoreHost(u.Hostname()) || isIgnoredWebStoreAvatarURL(u) {
			return
		}
		u.Fragment = ""
		clean := u.String()
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}

	// 1. Scan <meta ...> tags for og:image / twitter:image / itemprop=image
	lower := strings.ToLower(pageHTML)
	idx := 0
	for idx < len(lower) {
		relStart := strings.Index(lower[idx:], "<meta")
		if relStart < 0 {
			break
		}
		tagStart := idx + relStart
		after := tagStart + len("<meta")
		if after < len(lower) {
			ch := lower[after]
			if ch != ' ' && ch != '\t' && ch != '\r' && ch != '\n' && ch != '/' && ch != '>' {
				idx = after
				continue
			}
		}
		relEnd := strings.IndexByte(lower[tagStart:], '>')
		if relEnd < 0 {
			break
		}
		chunk := pageHTML[tagStart : tagStart+relEnd+1]
		attrs := parseHTMLTagAttributes(chunk[len("<meta") : len(chunk)-1])
		prop := strings.ToLower(strings.TrimSpace(attrs["property"]))
		name := strings.ToLower(strings.TrimSpace(attrs["name"]))
		itemprop := strings.ToLower(strings.TrimSpace(attrs["itemprop"]))
		content := strings.TrimSpace(attrs["content"])
		if content != "" && (prop == "og:image" || prop == "og:image:secure_url" || name == "og:image" || name == "twitter:image" || itemprop == "image") {
			addCandidate(content)
		}
		idx = tagStart + relEnd + 1
	}

	// 2. Scan inline allowlisted CDN URLs if needed
	for _, needle := range []string{extStoreCDNSuffixMain + "/", extStoreCDNSuffixAlt + "/"} {
		pos := 0
		for pos < len(lower) {
			hit := strings.Index(lower[pos:], needle)
			if hit < 0 {
				break
			}
			absHit := pos + hit
			start := strings.LastIndex(lower[:absHit], httpsPrefix)
			if start >= 0 && absHit-start <= 64 {
				end := absHit + len(needle)
				for end < len(pageHTML) {
					c := pageHTML[end]
					if c == '"' || c == '\'' || c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '<' || c == '>' || c == ')' || c == '\\' {
						break
					}
					end++
				}
				addCandidate(pageHTML[start:end])
			}
			pos = absHit + len(needle)
		}
	}

	return out
}

// fetchStandaloneExtensionIcon queries the awake standalone/admin container's ExtensionLauncherBridge
// without waking a sleeping container.
func (s *Server) fetchStandaloneExtensionIcon(ctx context.Context, extID string) (string, []byte, error) {
	if s.pool != nil {
		inst, ok := s.pool.Get(store.StandaloneWorkspaceKey)
		if !ok || inst == nil || inst.Manager == nil || inst.Manager.State() != lifecycle.StateReady || inst.CDP == nil {
			return "", nil, errExtensionIconUnavailable
		}
		bridge, ok := inst.CDP.(cdp.ExtensionLauncherBridge)
		if !ok || !bridge.HasAppLauncher() {
			return "", nil, errExtensionIconUnavailable
		}
		return bridge.FetchExtensionIcon(ctx, extID)
	}
	if s.mgr == nil || s.mgr.State() != lifecycle.StateReady || s.cdp == nil {
		return "", nil, errExtensionIconUnavailable
	}
	bridge, ok := s.cdp.(cdp.ExtensionLauncherBridge)
	if !ok || !bridge.HasAppLauncher() {
		return "", nil, errExtensionIconUnavailable
	}
	return bridge.FetchExtensionIcon(ctx, extID)
}

func (s *Server) handleAdminExtensionIcon(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	rel := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/extensions/"), "/")
	parts := strings.Split(rel, "/")
	if len(parts) != 2 || parts[1] != "icon" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	extID := strings.ToLower(strings.TrimSpace(parts[0]))
	if !store.IsValidChromeExtensionID(extID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_extension_id"})
		return
	}
	if s.extIcons == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "extension_icon_not_found"})
		return
	}

	ct, body, err := s.extIcons.resolve(r.Context(), extID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "extension_icon_not_found"})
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
