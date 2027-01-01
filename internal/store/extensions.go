package store

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

const (
	DefaultChromeExtensionUpdateURL = "https://" + "clients2.google.com/service/update2/crx"
	AdGuardExtensionID              = "bgnkhhnnamicmpeenaelnjfhikgbkllg"
	MaxCommonChromeExtensions       = 32
	maxChromeExtensionNameRunes     = 80
	maxChromeExtensionNoteRunes     = 160
)

var (
	ErrInvalidChromeExtensionID        = errors.New("invalid Chrome extension ID: must be 32 lowercase characters a-p")
	ErrTooManyChromeExtensions         = errors.New("too many Chrome extensions: maximum is 32")
	ErrInvalidChromeExtensionUpdateURL = errors.New("invalid Chrome extension updateUrl: must be a valid https URL without semicolons or whitespace")

	chromeExtensionIDPattern = regexp.MustCompile(`^[a-p]{32}$`)
)

// ChromeExtensionItem describes a globally managed Chrome extension distributed via ExtensionInstallForcelist.
type ChromeExtensionItem struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	Note      string `json:"note,omitempty"`
	Enabled   bool   `json:"enabled"`
	Builtin   bool   `json:"builtin,omitempty"`
	UpdateURL string `json:"updateUrl,omitempty"`
}

// ChromeExtensionsSettings persists the global common-extensions list in state.json.
type ChromeExtensionsSettings struct {
	Configured bool                  `json:"configured,omitempty"`
	Items      []ChromeExtensionItem `json:"items"`
}

// Clone returns a deep copy of ChromeExtensionsSettings.
func (c ChromeExtensionsSettings) Clone() ChromeExtensionsSettings {
	items := make([]ChromeExtensionItem, len(c.Items))
	copy(items, c.Items)
	return ChromeExtensionsSettings{
		Configured: c.Configured,
		Items:      items,
	}
}

// ChromeExtensionsEqual reports whether two ChromeExtensionsSettings carry identical configuration and extension items.
func ChromeExtensionsEqual(a, b ChromeExtensionsSettings) bool {
	if a.Configured != b.Configured || len(a.Items) != len(b.Items) {
		return false
	}
	for i := range a.Items {
		if a.Items[i] != b.Items[i] {
			return false
		}
	}
	return true
}

// DefaultChromeExtensionsSettings returns the out-of-the-box common extensions baseline with AdGuard enabled.
func DefaultChromeExtensionsSettings() ChromeExtensionsSettings {
	return ChromeExtensionsSettings{
		Configured: true,
		Items: []ChromeExtensionItem{
			{
				ID:      AdGuardExtensionID,
				Name:    "AdGuard 广告拦截器",
				Note:    "自动启用基础与中文广告过滤规则",
				Enabled: true,
				Builtin: true,
			},
		},
	}
}

// IsValidChromeExtensionID reports whether raw (after lowercase trimming) matches Chrome's 32-char a-p ID alphabet.
func IsValidChromeExtensionID(raw string) bool {
	return chromeExtensionIDPattern.MatchString(strings.ToLower(strings.TrimSpace(raw)))
}

// ParseChromeExtensionInput extracts a 32-character Chrome extension ID (and optional inferred human-readable name)
// from either a bare extension ID or a Chrome Web Store detail URL.
func ParseChromeExtensionInput(raw string) (id string, inferredName string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", false
	}
	for _, r := range s {
		if r == ';' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", "", false
		}
	}

	lower := strings.ToLower(s)
	if chromeExtensionIDPattern.MatchString(lower) {
		return lower, "", true
	}

	candidate := s
	if strings.HasPrefix(lower, "chromewebstore.google.com/") || strings.HasPrefix(lower, "chrome.google.com/") {
		candidate = "https://" + s
	} else if strings.HasPrefix(s, "/detail/") || strings.HasPrefix(s, "/webstore/detail/") {
		candidate = "https://" + "chromewebstore.google.com" + s
	}

	u, err := url.Parse(candidate)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", "", false
	}
	host := strings.ToLower(u.Hostname())
	if host != "chromewebstore.google.com" && host != "chrome.google.com" {
		return "", "", false
	}

	rawParts := strings.Split(strings.Trim(u.Path, "/"), "/")
	detailIdx := -1
	for i, part := range rawParts {
		if strings.EqualFold(part, "detail") {
			detailIdx = i
			break
		}
	}
	if detailIdx < 0 || detailIdx+1 >= len(rawParts) {
		return "", "", false
	}
	if host == "chrome.google.com" && (detailIdx == 0 || !strings.EqualFold(rawParts[detailIdx-1], "webstore")) {
		return "", "", false
	}

	after := rawParts[detailIdx+1:]
	firstLower := strings.ToLower(strings.TrimSpace(after[0]))
	if chromeExtensionIDPattern.MatchString(firstLower) {
		return firstLower, "", true
	}
	if len(after) >= 2 {
		secondLower := strings.ToLower(strings.TrimSpace(after[1]))
		if chromeExtensionIDPattern.MatchString(secondLower) {
			return secondLower, humanizeExtensionSlug(after[0]), true
		}
	}
	return "", "", false
}

func humanizeExtensionSlug(rawSlug string) string {
	unescaped, err := url.PathUnescape(rawSlug)
	if err != nil {
		unescaped = rawSlug
	}
	replacer := strings.NewReplacer("-", " ", "_", " ")
	fields := strings.Fields(replacer.Replace(unescaped))
	if len(fields) == 0 {
		return ""
	}
	return sanitizeExtensionText(strings.Join(fields, " "), maxChromeExtensionNameRunes)
}

func sanitizeExtensionText(raw string, maxRunes int) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	cleaned := strings.Join(strings.Fields(strings.TrimSpace(b.String())), " ")
	runes := []rune(cleaned)
	if len(runes) > maxRunes {
		return strings.TrimSpace(string(runes[:maxRunes]))
	}
	return cleaned
}

func validateChromeExtensionUpdateURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	for _, r := range trimmed {
		if r == ';' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", ErrInvalidChromeExtensionUpdateURL
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return "", ErrInvalidChromeExtensionUpdateURL
	}
	return trimmed, nil
}

// ValidateChromeExtensionsSettings validates, sanitizes, and deduplicates ChromeExtensionsSettings.
func ValidateChromeExtensionsSettings(in ChromeExtensionsSettings) (ChromeExtensionsSettings, error) {
	out := ChromeExtensionsSettings{
		Configured: true,
		Items:      make([]ChromeExtensionItem, 0, len(in.Items)),
	}
	seen := make(map[string]bool, len(in.Items))
	for _, item := range in.Items {
		rawID := strings.ToLower(strings.TrimSpace(item.ID))
		if !chromeExtensionIDPattern.MatchString(rawID) {
			// Also allow ParseChromeExtensionInput in case a client submitted a full Web Store URL in id.
			parsedID, inferred, ok := ParseChromeExtensionInput(item.ID)
			if !ok {
				return ChromeExtensionsSettings{}, fmt.Errorf("%w: %q", ErrInvalidChromeExtensionID, item.ID)
			}
			rawID = parsedID
			if strings.TrimSpace(item.Name) == "" && inferred != "" {
				item.Name = inferred
			}
		}
		if seen[rawID] {
			continue
		}
		if len(out.Items) >= MaxCommonChromeExtensions {
			return ChromeExtensionsSettings{}, ErrTooManyChromeExtensions
		}
		cleanUpdateURL, err := validateChromeExtensionUpdateURL(item.UpdateURL)
		if err != nil {
			return ChromeExtensionsSettings{}, err
		}
		seen[rawID] = true

		cleanName := sanitizeExtensionText(item.Name, maxChromeExtensionNameRunes)
		cleanNote := sanitizeExtensionText(item.Note, maxChromeExtensionNoteRunes)
		isBuiltin := item.Builtin || rawID == AdGuardExtensionID
		if rawID == AdGuardExtensionID && cleanName == "" {
			cleanName = "AdGuard 广告拦截器"
		}

		out.Items = append(out.Items, ChromeExtensionItem{
			ID:        rawID,
			Name:      cleanName,
			Note:      cleanNote,
			Enabled:   item.Enabled,
			Builtin:   isBuiltin,
			UpdateURL: cleanUpdateURL,
		})
	}
	return out, nil
}

func formatChromeExtensionsAuditSummary(cfg ChromeExtensionsSettings) string {
	enabled := 0
	for _, item := range cfg.Items {
		if item.Enabled {
			enabled++
		}
	}
	return fmt.Sprintf("通用插件=%d/%d启用", enabled, len(cfg.Items))
}

// BuildChromeManagedPolicyWithExtensions builds Chrome's official Linux managed policy JSON object,
// combining BrowserSignin / SyncDisabled / SyncTypesListDisabled with ExtensionInstallForcelist
// and defaulting web desktop notifications to blocked (allowNotifications=false).
func BuildChromeManagedPolicyWithExtensions(syncCfg ChromeSyncSettings, extCfg ChromeExtensionsSettings) map[string]any {
	return BuildChromeManagedPolicyWithOptions(syncCfg, extCfg, false)
}

// BuildChromeManagedPolicyWithOptions builds Chrome's official Linux managed policy JSON object,
// combining Chrome Sync, ExtensionInstallForcelist, and DefaultNotificationsSetting / NotificationsBlockedForUrls.
func BuildChromeManagedPolicyWithOptions(syncCfg ChromeSyncSettings, extCfg ChromeExtensionsSettings, allowNotifications bool) map[string]any {
	return BuildChromeManagedPolicyWithProxy(syncCfg, extCfg, allowNotifications, "")
}

// BuildChromeManagedPolicyWithProxy builds Chrome's official Linux managed policy JSON object,
// optionally attaching zero-restart ProxySettings, QuicAllowed=false, and WebRtcIPHandling="disable_non_proxied_udp"
// when proxyServer is non-empty.
func BuildChromeManagedPolicyWithProxy(syncCfg ChromeSyncSettings, extCfg ChromeExtensionsSettings, allowNotifications bool, proxyServer string) map[string]any {
	policy := BuildChromeManagedPolicy(syncCfg)
	forcelist := make([]string, 0, len(extCfg.Items))
	seen := make(map[string]bool, len(extCfg.Items))
	for _, item := range extCfg.Items {
		if !item.Enabled {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(item.ID))
		if !chromeExtensionIDPattern.MatchString(id) || seen[id] {
			continue
		}
		upd, err := validateChromeExtensionUpdateURL(item.UpdateURL)
		if err != nil {
			continue
		}
		if upd == "" {
			upd = DefaultChromeExtensionUpdateURL
		}
		seen[id] = true
		forcelist = append(forcelist, id+";"+upd)
	}
	policy["ExtensionInstallForcelist"] = forcelist
	if allowNotifications {
		policy["DefaultNotificationsSetting"] = 3
		policy["NotificationsBlockedForUrls"] = []string{}
	} else {
		policy["DefaultNotificationsSetting"] = 2
		policy["NotificationsBlockedForUrls"] = []string{"*"}
	}
	if cleanProxy := strings.TrimSpace(proxyServer); cleanProxy != "" {
		policy["ProxySettings"] = map[string]any{
			"ProxyMode":   "fixed_servers",
			"ProxyServer": cleanProxy,
		}
		policy["QuicAllowed"] = false
		policy["WebRtcIPHandling"] = "disable_non_proxied_udp"
	}
	return policy
}

// WriteChromeManagedPolicyFileWithExtensions atomically writes Chrome's official Linux managed policy JSON
// (mode 0644, dir 0755) including ExtensionInstallForcelist (with notifications blocked by default) into targetDir/<filename>.
func WriteChromeManagedPolicyFileWithExtensions(targetDir, filename string, syncCfg ChromeSyncSettings, extCfg ChromeExtensionsSettings) error {
	return WriteChromeManagedPolicyFileWithOptions(targetDir, filename, syncCfg, extCfg, false)
}

// WriteChromeManagedPolicyFileWithOptions atomically writes Chrome's official Linux managed policy JSON
// (mode 0644, dir 0755) including Chrome Sync, ExtensionInstallForcelist, and web notification policies into targetDir/<filename>.
func WriteChromeManagedPolicyFileWithOptions(targetDir, filename string, syncCfg ChromeSyncSettings, extCfg ChromeExtensionsSettings, allowNotifications bool) error {
	return WriteChromeManagedPolicyFileWithProxy(targetDir, filename, syncCfg, extCfg, allowNotifications, "")
}

// WriteChromeManagedPolicyFileWithProxy atomically writes Chrome's official Linux managed policy JSON
// (mode 0644, dir 0755) including optional zero-restart ProxySettings into targetDir/<filename>.
func WriteChromeManagedPolicyFileWithProxy(targetDir, filename string, syncCfg ChromeSyncSettings, extCfg ChromeExtensionsSettings, allowNotifications bool, proxyServer string) error {
	policy := BuildChromeManagedPolicyWithProxy(syncCfg, extCfg, allowNotifications, proxyServer)
	return WriteChromeManagedPolicyMapAtomic(targetDir, filename, policy)
}

// WriteChromeManagedPolicyMapAtomic atomically writes policy as formatted JSON (mode 0644, dir 0755)
// into targetDir/<filename>, skipping the write when existing file contents are byte-identical.
func WriteChromeManagedPolicyMapAtomic(targetDir, filename string, policy map[string]any) error {
	dir := strings.TrimSpace(targetDir)
	if dir == "" {
		return nil
	}
	if strings.TrimSpace(filename) == "" {
		filename = ChromeManagedPolicyFileName
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir chrome policy dir: %w", err)
	}
	if info, err := os.Stat(dir); err != nil {
		return fmt.Errorf("stat chrome policy dir: %w", err)
	} else if info.Mode().Perm() != 0o755 {
		if err := os.Chmod(dir, 0o755); err != nil {
			return fmt.Errorf("chmod chrome policy dir: %w", err)
		}
	}

	payload, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal chrome managed policy: %w", err)
	}
	payload = append(payload, '\n')

	finalPath := filepath.Join(dir, filename)
	// The Chrome container may use a different UID. Repair stale permissions
	// even if no policy values changed, and never follow a stale symlink.
	if info, err := os.Lstat(finalPath); err == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0o644 {
		if existing, err := os.ReadFile(finalPath); err == nil && bytes.Equal(existing, payload) {
			return nil
		}
	}

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := filepath.Join(dir, "."+filename+".tmp."+hex.EncodeToString(rnd[:]))

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create temp chrome policy file: %w", err)
	}
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp chrome policy file: %w", err)
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp chrome policy file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("fsync temp chrome policy file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp chrome policy file: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("atomic rename chrome policy file: %w", err)
	}
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}
