package store

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
)

const (
	stateFileName             = "state.json"
	stateSchemaVer            = 1
	MaxAPIKeys                = 50
	MaxAuditEntries           = 500
	MinPasswordLen            = 8
	MaxPasswordLen            = 128
	EnvMasterKeyID            = "__env__"
	DefaultAPIKeySecretLength = 47
	DefaultFlushEvery         = 30 * time.Second
)

// Fine-grained API key scopes for /api/v1/*.
const (
	ScopeBrowserRead    = "browser:read"
	ScopeBrowserLaunch  = "browser:launch"
	ScopeBrowserControl = "browser:control"
	ScopeBrowserProbe   = "browser:probe"
)

// AllScopes lists all valid scopes in canonical display order.
var AllScopes = []string{
	ScopeBrowserRead,
	ScopeBrowserLaunch,
	ScopeBrowserControl,
	ScopeBrowserProbe,
}

// Audit categories used by GET /admin/api/audit?category=...
const (
	AuditCategoryAll     = "all"
	AuditCategoryReveal  = "reveal"
	AuditCategoryAuth    = "auth"
	AuditCategoryControl = "control"
)

var (
	ErrAlreadyInitialized = errors.New("admin password is already initialized")
	ErrNotInitialized     = errors.New("admin password is not initialized yet")
	ErrInvalidPassword    = errors.New("invalid password")
	ErrWeakPassword       = errors.New("password must be between 8 and 128 characters")
	ErrInvalidKeyInput    = errors.New("invalid API key parameters")
	ErrTooManyKeys        = errors.New("maximum number of API keys reached")
	ErrKeyNotFound        = errors.New("API key not found")
	ErrAuditSaveFailed    = errors.New("failed to persist mandatory audit entry")
	ErrStatelessReadOnly  = errors.New("persistent mutations are disabled in stateless mode")
	ErrInvalidBearer      = errors.New("invalid, disabled, or expired bearer key")
	ErrInsufficientScope  = errors.New("API key lacks required scope")
)

// UI language, global corner radius, scrollbar style, and font fallback constants.
const (
	UILangAuto = "auto"
	UILangZhCN = "zh-CN"
	UILangZhTW = "zh-TW"
	UILangEN   = "en"

	DefaultUIRadius = 16
	MinUIRadius     = 0
	MaxUIRadius     = 28

	ScrollbarStyleOverlay = "overlay"
	ScrollbarStyleClassic = "classic"

	DefaultFontFallback      = "HarmonyOS Sans SC"
	DefaultFontLatinFallback = ""
	DefaultFontMonoFallback  = ""
	MaxFontFallbackRunes     = 80
)

var (
	ErrInvalidScrollbarStyle    = errors.New("invalid scrollbarStyle: must be \"overlay\" or \"classic\"")
	ErrInvalidFontFallback      = errors.New("invalid fontFallback: must be <= 80 chars and free of XML/control characters")
	ErrInvalidFontLatinFallback = errors.New("invalid fontLatinFallback: must be <= 80 chars and free of XML/control characters")
	ErrInvalidFontMonoFallback  = errors.New("invalid fontMonoFallback: must be <= 80 chars and free of XML/control characters")
)

// ValidateScrollbarStyle validates an explicitly supplied scrollbarStyle ("overlay" or "classic").
func ValidateScrollbarStyle(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case ScrollbarStyleOverlay, ScrollbarStyleClassic:
		return s, nil
	default:
		return "", ErrInvalidScrollbarStyle
	}
}

// NormalizeScrollbarStyle normalizes raw into "overlay" or "classic", defaulting to "overlay".
func NormalizeScrollbarStyle(raw string) string {
	if strings.ToLower(strings.TrimSpace(raw)) == ScrollbarStyleClassic {
		return ScrollbarStyleClassic
	}
	return ScrollbarStyleOverlay
}

func validateFontFamilyName(raw, defaultVal string, invalidErr error) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultVal, nil
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	lastSpace := false
	runeCount := 0
	for _, r := range trimmed {
		if r == 0 || r < 0x20 || r == 0x7f || unicode.IsControl(r) || strings.ContainsRune(`<>&"'`, r) {
			return "", invalidErr
		}
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
				runeCount++
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
		runeCount++
		if runeCount > MaxFontFallbackRunes {
			return "", invalidErr
		}
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return defaultVal, nil
	}
	return cleaned, nil
}

func normalizeFontFamilyName(raw, defaultVal string) string {
	if strings.TrimSpace(raw) == "" {
		return defaultVal
	}
	var b strings.Builder
	b.Grow(len(raw))
	lastSpace := true
	runeCount := 0
	for _, r := range raw {
		if r == 0 || r < 0x20 || r == 0x7f || unicode.IsControl(r) || strings.ContainsRune(`<>&"'`, r) {
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
				runeCount++
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
		runeCount++
		if runeCount > MaxFontFallbackRunes {
			return defaultVal
		}
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return defaultVal
	}
	return cleaned
}

// ValidateFontFallback validates and canonicalizes a configured fontFallback family name.
// Empty input resolves to DefaultFontFallback ("HarmonyOS Sans SC").
func ValidateFontFallback(raw string) (string, error) {
	return validateFontFamilyName(raw, DefaultFontFallback, ErrInvalidFontFallback)
}

// NormalizeFontFallback sanitizes raw into a safe font family name (<= 80 runes, no XML/control chars),
// falling back to DefaultFontFallback ("HarmonyOS Sans SC").
func NormalizeFontFallback(raw string) string {
	return normalizeFontFamilyName(raw, DefaultFontFallback)
}

// ValidateFontLatinFallback validates and canonicalizes an optional Western/digit fallback family name.
// Empty input resolves to DefaultFontLatinFallback ("", meaning follow the CJK fallback font).
func ValidateFontLatinFallback(raw string) (string, error) {
	return validateFontFamilyName(raw, DefaultFontLatinFallback, ErrInvalidFontLatinFallback)
}

// NormalizeFontLatinFallback sanitizes raw into a safe Western/digit fallback family name,
// falling back to DefaultFontLatinFallback ("").
func NormalizeFontLatinFallback(raw string) string {
	return normalizeFontFamilyName(raw, DefaultFontLatinFallback)
}

// ValidateFontMonoFallback validates and canonicalizes an optional monospace fallback family name.
// Empty input resolves to DefaultFontMonoFallback ("", meaning automatic SF Mono -> JetBrains Mono priority).
func ValidateFontMonoFallback(raw string) (string, error) {
	return validateFontFamilyName(raw, DefaultFontMonoFallback, ErrInvalidFontMonoFallback)
}

// NormalizeFontMonoFallback sanitizes raw into a safe monospace fallback family name,
// falling back to DefaultFontMonoFallback ("").
func NormalizeFontMonoFallback(raw string) string {
	return normalizeFontFamilyName(raw, DefaultFontMonoFallback)
}

// ValidateUILang validates and canonicalizes a configured UI language identifier.
func ValidateUILang(raw string) (string, error) {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "_", "-"))
	switch {
	case s == "" || s == "auto" || s == "system":
		return UILangAuto, nil
	case s == "zh-cn" || s == "zh-hans" || s == "zh-sg" || s == "zh" || strings.HasPrefix(s, "zh-hans-"):
		return UILangZhCN, nil
	case s == "zh-tw" || s == "zh-hk" || s == "zh-mo" || s == "zh-hant" || strings.HasPrefix(s, "zh-hant-"):
		return UILangZhTW, nil
	case s == "en" || strings.HasPrefix(s, "en-"):
		return UILangEN, nil
	default:
		return "", fmt.Errorf("uiLang must be one of auto, zh-CN, zh-TW, or en (got %q)", raw)
	}
}

// NormalizeUILang normalizes raw into one of "auto", "zh-CN", "zh-TW", or "en", defaulting to "auto".
func NormalizeUILang(raw string) string {
	if clean, err := ValidateUILang(raw); err == nil {
		return clean
	}
	return UILangAuto
}

// NormalizeUIRadius clamps v into [MinUIRadius, MaxUIRadius] (0..28).
func NormalizeUIRadius(v int) int {
	if v < MinUIRadius {
		return MinUIRadius
	}
	if v > MaxUIRadius {
		return MaxUIRadius
	}
	return v
}

// Stream quality preset identifiers.
const (
	StreamPresetLow    = "low"
	StreamPresetMedium = "medium"
	StreamPresetHigh   = "high"
	StreamPresetCustom = "custom"
)

// StreamSettings holds hot-reloadable Selkies stream quality and performance settings.
type StreamSettings struct {
	Preset           string `json:"preset"`    // "low" | "medium" | "high" | "custom"
	Framerate        int    `json:"framerate"` // 8..60
	VideoCRF         int    `json:"videoCrf"`  // 5..50
	UsePaintOver     bool   `json:"usePaintOver"`
	PaintOverCRF     int    `json:"paintOverCrf"` // 5..50
	VideoFullcolor   bool   `json:"videoFullcolor"`
	UseCSSScaling    bool   `json:"useCssScaling"`
	VideoBitrateMbps int    `json:"videoBitrateMbps"` // 1..100
	CPUCodeThreading bool   `json:"cpuEncodeThreading"`
	AudioBitrateKbps int    `json:"audioBitrateKbps"` // 32..320
	Revision         int64  `json:"revision"`
}

// StreamPresetSettings returns the canonical settings for low, medium, or high presets.
func StreamPresetSettings(preset string) StreamSettings {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case StreamPresetLow:
		return StreamSettings{
			Preset:           StreamPresetLow,
			Framerate:        24,
			VideoCRF:         28,
			UsePaintOver:     false,
			PaintOverCRF:     20,
			VideoFullcolor:   false,
			UseCSSScaling:    true,
			VideoBitrateMbps: 8,
			CPUCodeThreading: true,
			AudioBitrateKbps: 96,
			Revision:         1,
		}
	case StreamPresetHigh:
		return StreamSettings{
			Preset:           StreamPresetHigh,
			Framerate:        60,
			VideoCRF:         14,
			UsePaintOver:     true,
			PaintOverCRF:     8,
			VideoFullcolor:   true,
			UseCSSScaling:    false,
			VideoBitrateMbps: 25,
			CPUCodeThreading: true,
			AudioBitrateKbps: 192,
			Revision:         1,
		}
	default:
		return StreamSettings{
			Preset:           StreamPresetMedium,
			Framerate:        30,
			VideoCRF:         22,
			UsePaintOver:     true,
			PaintOverCRF:     14,
			VideoFullcolor:   false,
			UseCSSScaling:    false,
			VideoBitrateMbps: 15,
			CPUCodeThreading: true,
			AudioBitrateKbps: 128,
			Revision:         1,
		}
	}
}

// DefaultStreamSettings returns the default balanced medium stream configuration.
func DefaultStreamSettings() StreamSettings {
	return StreamPresetSettings(StreamPresetMedium)
}

func streamConfigEqual(a, b StreamSettings) bool {
	return a.Framerate == b.Framerate &&
		a.VideoCRF == b.VideoCRF &&
		a.UsePaintOver == b.UsePaintOver &&
		a.PaintOverCRF == b.PaintOverCRF &&
		a.VideoFullcolor == b.VideoFullcolor &&
		a.UseCSSScaling == b.UseCSSScaling &&
		a.VideoBitrateMbps == b.VideoBitrateMbps &&
		a.CPUCodeThreading == b.CPUCodeThreading &&
		a.AudioBitrateKbps == b.AudioBitrateKbps
}

// DetectStreamPreset returns "low", "medium", "high" if s matches a built-in preset, otherwise "custom".
func DetectStreamPreset(s StreamSettings) string {
	for _, name := range []string{StreamPresetLow, StreamPresetMedium, StreamPresetHigh} {
		if streamConfigEqual(s, StreamPresetSettings(name)) {
			return name
		}
	}
	return StreamPresetCustom
}

func streamPresetLabel(preset string) string {
	switch preset {
	case StreamPresetLow:
		return "低配"
	case StreamPresetMedium:
		return "中配"
	case StreamPresetHigh:
		return "高配"
	default:
		return "自定义"
	}
}

// ValidateStreamSettings checks bounds on StreamSettings and normalizes Preset.
func ValidateStreamSettings(in StreamSettings) (StreamSettings, error) {
	if in.Framerate < 8 || in.Framerate > 60 {
		return in, errors.New("画面帧率须在 8 至 60 FPS 之间")
	}
	if in.VideoCRF < 5 || in.VideoCRF > 50 {
		return in, errors.New("动态画质 CRF 须在 5 至 50 之间")
	}
	if in.PaintOverCRF < 5 || in.PaintOverCRF > 50 {
		return in, errors.New("精修目标画质 CRF 须在 5 至 50 之间")
	}
	if in.VideoBitrateMbps < 1 || in.VideoBitrateMbps > 100 {
		return in, errors.New("码率上限须在 1 至 100 Mbps 之间")
	}
	if in.AudioBitrateKbps < 32 || in.AudioBitrateKbps > 320 {
		return in, errors.New("音频码率须在 32 至 320 kbps 之间")
	}
	in.Preset = DetectStreamPreset(in)
	return in, nil
}

// ChromeSyncSettings controls Google Account sign-in and per-datatype Chrome Sync via official Managed Policy.
type ChromeSyncSettings struct {
	Configured      bool `json:"configured,omitempty"`
	AllowSignin     bool `json:"allowSignin"`     // true -> BrowserSignin=1, false -> BrowserSignin=0
	SyncEnabled     bool `json:"syncEnabled"`     // false -> SyncDisabled=true
	SyncExtensions  bool `json:"syncExtensions"`  // false -> "extensions", "apps"
	SyncBookmarks   bool `json:"syncBookmarks"`   // false -> "bookmarks", "readingList"
	SyncPasswords   bool `json:"syncPasswords"`   // false -> "passwords"
	SyncHistory     bool `json:"syncHistory"`     // false -> "typedUrls"
	SyncTabs        bool `json:"syncTabs"`        // false -> "tabs"
	SyncAutofill    bool `json:"syncAutofill"`    // false -> "autofill", "payments"
	SyncPreferences bool `json:"syncPreferences"` // false -> "preferences", "themes"
}

// DefaultChromeSyncSettings returns the default ChromeSyncSettings with sign-in, sync, passwords, and autofill enabled.
func DefaultChromeSyncSettings() ChromeSyncSettings {
	return ChromeSyncSettings{
		Configured:      true,
		AllowSignin:     true,
		SyncEnabled:     true,
		SyncExtensions:  false,
		SyncBookmarks:   false,
		SyncPasswords:   true,
		SyncHistory:     false,
		SyncTabs:        false,
		SyncAutofill:    true,
		SyncPreferences: false,
	}
}

// BuildChromeManagedPolicy translates ChromeSyncSettings into Chrome's official Linux managed policy map.
func BuildChromeManagedPolicy(s ChromeSyncSettings) map[string]any {
	signin := 0
	if s.AllowSignin {
		signin = 1
	}
	disabled := make([]string, 0)
	if !s.SyncExtensions {
		disabled = append(disabled, "extensions", "apps")
	}
	if !s.SyncBookmarks {
		disabled = append(disabled, "bookmarks", "readingList")
	}
	if !s.SyncPasswords {
		disabled = append(disabled, "passwords")
	}
	if !s.SyncHistory {
		disabled = append(disabled, "typedUrls")
	}
	if !s.SyncTabs {
		disabled = append(disabled, "tabs")
	}
	if !s.SyncAutofill {
		disabled = append(disabled, "autofill", "payments")
	}
	if !s.SyncPreferences {
		disabled = append(disabled, "preferences", "themes")
	}
	return map[string]any{
		"BrowserSignin":         signin,
		"SyncDisabled":          !s.SyncEnabled,
		"SyncTypesListDisabled": disabled,
	}
}

func formatChromeSyncAuditSummary(s ChromeSyncSettings) string {
	if !s.AllowSignin {
		return "Google登录=已禁用"
	}
	if !s.SyncEnabled {
		return "Google同步=已关闭"
	}
	var off []string
	if !s.SyncExtensions {
		off = append(off, "extensions")
	}
	if !s.SyncBookmarks {
		off = append(off, "bookmarks")
	}
	if !s.SyncPasswords {
		off = append(off, "passwords")
	}
	if !s.SyncHistory {
		off = append(off, "history")
	}
	if !s.SyncTabs {
		off = append(off, "tabs")
	}
	if !s.SyncAutofill {
		off = append(off, "autofill")
	}
	if !s.SyncPreferences {
		off = append(off, "preferences")
	}
	if len(off) == 0 {
		return "Google同步=已启用(全开)"
	}
	return fmt.Sprintf("Google同步=已启用(关闭: %s)", strings.Join(off, ","))
}

// RuntimeSettings holds hot-reloadable gateway settings persisted in state.json.
type RuntimeSettings struct {
	// Only present while decoding a JSON request. Persisted snapshots never retain request data.
	input                  *runtimeSettingsInput
	IdleTimeoutMin         int  `json:"idleTimeoutMin"`
	AutoSleepDisabled      bool `json:"autoSleepDisabled,omitempty"`
	DisconnectGraceSec     int  `json:"disconnectGraceSec"`
	KeepAliveMaxMin        int  `json:"keepAliveMaxMin"`
	AllowPrivateURLs       bool `json:"allowPrivateUrls"`
	AllowNotifications     bool `json:"allowNotifications"`
	SingleTabMode          bool `json:"singleTabMode"`
	singleTabModeSet       bool
	ProbeMaxConcurrency    int      `json:"probeMaxConcurrency"`
	AllowedProbeProxies    []string `json:"allowedProbeProxies"`
	StandaloneLoginEnabled bool     `json:"standaloneLoginEnabled"`
	ImmersiveShellDisabled bool     `json:"immersiveShellDisabled,omitempty"`
	HideSelkiesSidebar     bool     `json:"hideSelkiesSidebar"`
	hideSelkiesSidebarSet  bool
	DefaultUIMode          string `json:"defaultUiMode,omitempty"`
	ImmersiveMethod        string `json:"immersiveMethod"`
	NewTabMediaPolicy      string `json:"newTabMediaPolicy"`
	ScrollbarStyle         string `json:"scrollbarStyle"`
	FontFallback           string `json:"fontFallback"`
	FontLatinFallback      string `json:"fontLatinFallback"`
	fontLatinFallbackSet   bool
	FontMonoFallback       string `json:"fontMonoFallback"`
	fontMonoFallbackSet    bool
	FontRevision           int64 `json:"fontRevision,omitempty"`
	MobileAutoAdapt        bool  `json:"mobileAutoAdapt"`
	mobileAutoAdaptSet     bool
	UILang                 string `json:"uiLang"`
	UIRadius               int    `json:"uiRadius"`
	uiRadiusSet            bool
	MaxActiveBrowsers      int                      `json:"maxActiveBrowsers,omitempty"`
	Stream                 StreamSettings           `json:"stream"`
	ChromeSync             ChromeSyncSettings       `json:"chromeSync"`
	ChromeExtensions       ChromeExtensionsSettings `json:"chromeExtensions"`
	Updates                UpdateSettings           `json:"updates"`
}

// DefaultRuntimeSettings returns the baseline RuntimeSettings with immersive UI mode, hidden Selkies sidebar, and disabled notifications.
func DefaultRuntimeSettings() RuntimeSettings {
	return normalizeDefaultSettings(RuntimeSettings{
		AllowNotifications:    false,
		SingleTabMode:         false,
		singleTabModeSet:      true,
		HideSelkiesSidebar:    true,
		hideSelkiesSidebarSet: true,
		DefaultUIMode:         UIModeImmersive,
		ImmersiveMethod:       ImmersiveMethodApp,
		ScrollbarStyle:        ScrollbarStyleOverlay,
		FontFallback:          DefaultFontFallback,
		FontLatinFallback:     DefaultFontLatinFallback,
		fontLatinFallbackSet:  true,
		FontMonoFallback:      DefaultFontMonoFallback,
		fontMonoFallbackSet:   true,
		MobileAutoAdapt:       true,
		mobileAutoAdaptSet:    true,
		UILang:                UILangAuto,
		UIRadius:              DefaultUIRadius,
		uiRadiusSet:           true,
	}, false)
}

// WithHideSelkiesSidebar explicitly sets HideSelkiesSidebar (including false to show sidebar) on a Go struct literal.
func (r RuntimeSettings) WithHideSelkiesSidebar(v bool) RuntimeSettings {
	r.HideSelkiesSidebar = v
	r.hideSelkiesSidebarSet = true
	return r
}

// WithUIRadius explicitly sets UIRadius (including 0px sharp corners) on a Go struct literal.
func (r RuntimeSettings) WithUIRadius(v int) RuntimeSettings {
	r.UIRadius = v
	r.uiRadiusSet = true
	return r
}

// WithSingleTabMode explicitly sets SingleTabMode on a Go struct literal.
func (r RuntimeSettings) WithSingleTabMode(v bool) RuntimeSettings {
	r.SingleTabMode = v
	r.singleTabModeSet = true
	return r
}

// WithFontLatinFallback explicitly sets FontLatinFallback (including "" to follow CJK fallback) on a Go struct literal.
func (r RuntimeSettings) WithFontLatinFallback(v string) RuntimeSettings {
	r.FontLatinFallback = v
	r.fontLatinFallbackSet = true
	return r
}

// WithFontMonoFallback explicitly sets FontMonoFallback (including "" for automatic monospace priority) on a Go struct literal.
func (r RuntimeSettings) WithFontMonoFallback(v string) RuntimeSettings {
	r.FontMonoFallback = v
	r.fontMonoFallbackSet = true
	return r
}

// runtimeSettingsInput distinguishes omitted JSON fields from deliberate zero values.
// Existing Go callers continue to use the RuntimeSettings value and With* helpers.
type runtimeSettingsInput struct {
	IdleTimeoutMin         *int            `json:"idleTimeoutMin"`
	DisconnectGraceSec     *int            `json:"disconnectGraceSec"`
	AllowPrivateURLs       *bool           `json:"allowPrivateUrls"`
	AllowNotifications     *bool           `json:"allowNotifications"`
	StandaloneLoginEnabled *bool           `json:"standaloneLoginEnabled"`
	ImmersiveShellDisabled *bool           `json:"immersiveShellDisabled"`
	HideSelkiesSidebar     *bool           `json:"hideSelkiesSidebar"`
	MobileAutoAdapt        *bool           `json:"mobileAutoAdapt"`
	SingleTabMode          *bool           `json:"singleTabMode"`
	UIRadius               *int            `json:"uiRadius"`
	FontLatinFallback      *string         `json:"fontLatinFallback"`
	FontMonoFallback       *string         `json:"fontMonoFallback"`
	Updates                json.RawMessage `json:"updates"`
}

// UnmarshalJSON defaults HideSelkiesSidebar to true, MobileAutoAdapt to true, and UIRadius to 16 when omitted in legacy state.json
// or partial JSON payloads, while preserving explicit "hideSelkiesSidebar": false, "mobileAutoAdapt": false, "singleTabMode",
// "fontLatinFallback": "", "fontMonoFallback": "", and "uiRadius": 0 values.
func (r *RuntimeSettings) UnmarshalJSON(data []byte) error {
	type rawRuntimeSettings RuntimeSettings
	tmp := rawRuntimeSettings{
		HideSelkiesSidebar: true,
		MobileAutoAdapt:    true,
		UIRadius:           DefaultUIRadius,
	}
	if err := json.Unmarshal(data, &tmp); err != nil {
		return err
	}
	var fields runtimeSettingsInput
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*r = RuntimeSettings(tmp)
	r.input = &fields
	r.hideSelkiesSidebarSet = fields.HideSelkiesSidebar != nil
	r.mobileAutoAdaptSet = fields.MobileAutoAdapt != nil
	r.singleTabModeSet = fields.SingleTabMode != nil
	r.uiRadiusSet = fields.UIRadius != nil
	r.fontLatinFallbackSet = fields.FontLatinFallback != nil
	r.fontMonoFallbackSet = fields.FontMonoFallback != nil
	return nil
}

// APIKeyRecord represents a stored API key in state.json.
type APIKeyRecord struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Caller       string   `json:"caller,omitempty"`
	Namespace    string   `json:"namespace,omitempty"`
	Prefix       string   `json:"prefix"`
	Suffix       string   `json:"suffix"`
	KeyHash      string   `json:"keyHash"`
	SealedSecret string   `json:"sealedSecret"`
	Scopes       []string `json:"scopes"`
	Enabled      bool     `json:"enabled"`
	CreatedAt    int64    `json:"createdAt"`
	ExpiresAt    *int64   `json:"expiresAt,omitempty"`
	LastUsedAt   int64    `json:"lastUsedAt"`
	LastUsedIP   string   `json:"lastUsedIp,omitempty"`
	UseCount     int64    `json:"useCount"`
}

// APIKeyView is the sanitized DTO returned by GET /admin/api/keys (never exposes KeyHash or SealedSecret).
type APIKeyView struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	Caller             string   `json:"caller,omitempty"`
	Namespace          string   `json:"namespace,omitempty"`
	EffectiveNamespace string   `json:"effectiveNamespace,omitempty"`
	Prefix             string   `json:"prefix"`
	Suffix             string   `json:"suffix"`
	Masked             string   `json:"masked"`
	SecretLength       int      `json:"secretLength"`
	SealState          string   `json:"sealState"`
	Scopes             []string `json:"scopes"`
	Enabled            bool     `json:"enabled"`
	Expired            bool     `json:"expired"`
	HasCustomPolicy    bool     `json:"hasCustomPolicy"`
	PolicySummary      []string `json:"policySummary,omitempty"`
	CreatedAt          int64    `json:"createdAt"`
	ExpiresAt          *int64   `json:"expiresAt,omitempty"`
	LastUsedAt         int64    `json:"lastUsedAt"`
	LastUsedIP         string   `json:"lastUsedIp,omitempty"`
	UseCount           int64    `json:"useCount"`
}

// EnvKeyStatus describes the optional .env master key compatibility state.
type EnvKeyStatus struct {
	Configured         bool     `json:"configured"`
	Ignored            bool     `json:"ignored"`
	Prefix             string   `json:"prefix,omitempty"`
	Suffix             string   `json:"suffix,omitempty"`
	Masked             string   `json:"masked,omitempty"`
	SecretLength       int      `json:"secretLength,omitempty"`
	EffectiveNamespace string   `json:"effectiveNamespace,omitempty"`
	HasCustomPolicy    bool     `json:"hasCustomPolicy"`
	PolicySummary      []string `json:"policySummary,omitempty"`
	Scopes             []string `json:"scopes"`
	LastUsedAt         int64    `json:"lastUsedAt"`
	LastUsedIP         string   `json:"lastUsedIp,omitempty"`
	UseCount           int64    `json:"useCount"`
}

// AuditEntry represents one immutable security/control event in the 500-item ring buffer.
type AuditEntry struct {
	ID        string `json:"id"`
	Timestamp int64  `json:"timestamp"`
	Action    string `json:"action"`
	Category  string `json:"category"`
	Actor     string `json:"actor"`
	IP        string `json:"ip"`
	Detail    string `json:"detail"`
}

// VerifiedKey describes the authenticated caller after VerifyBearerKey succeeds.
type VerifiedKey struct {
	ID        string
	Name      string
	Caller    string
	Namespace string
	IsEnv     bool
	Scopes    []string
}

// EffectiveNamespace returns the isolation namespace for this API key ("key_" + ID when Namespace is empty).
func (v *VerifiedKey) EffectiveNamespace() string {
	if v == nil {
		return StandaloneNamespace
	}
	return EffectiveKeyNamespace(v.ID, v.Namespace)
}

// InsufficientScopeError carries the specific missing scope for HTTP 403 responses.
type InsufficientScopeError struct {
	RequiredScope string
}

func (e *InsufficientScopeError) Error() string {
	return fmt.Sprintf("%s: %s", ErrInsufficientScope.Error(), e.RequiredScope)
}

func (e *InsufficientScopeError) Unwrap() error {
	return ErrInsufficientScope
}

type persistedState struct {
	SchemaVersion           int                        `json:"schemaVersion"`
	UpdatedAt               int64                      `json:"updatedAt"`
	AdminPasswordHash       string                     `json:"adminPasswordHash"`
	PwdVer                  int64                      `json:"pwdVer"`
	StandaloneLoginEnabled  bool                       `json:"standaloneLoginEnabled"`
	IgnoreEnvAPISecret      bool                       `json:"ignoreEnvApiSecret"`
	Keys                    []APIKeyRecord             `json:"keys"`
	Workspaces              map[string]WorkspaceRecord `json:"workspaces,omitempty"`
	DeletedWorkspaceCutoffs map[string]int64           `json:"deletedWorkspaceCutoffs,omitempty"`
	AppPolicies             map[string]AppPolicy       `json:"appPolicies,omitempty"`
	PolicyRevisions         map[string]int64           `json:"policyRevisions,omitempty"`
	Settings                RuntimeSettings            `json:"settings"`
	Audit                   []AuditEntry               `json:"audit"`
}

// Options configures Store initialization.
type Options struct {
	DataDir              string
	Stateless            bool
	EnvAPISecret         string
	EnvStandalonePwdHash string
	DefaultSettings      RuntimeSettings
	FlushInterval        time.Duration
	Now                  func() time.Time
}

// Store manages persisted admin credentials, sealed API keys, hot-reloadable settings, workspaces, and the 500-entry audit log.
type Store struct {
	opts   Options
	sealer *Sealer

	mu          sync.RWMutex
	state       persistedState
	keyHashRaw  map[string][32]byte
	envLastUsed int64
	envLastIP   string
	envUseCount int64
	dirty       bool
	auditSeq    uint64

	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

// Open initializes Store in either persistent DataDir mode (OD-2 Fail-Fast if unwritable) or explicit Stateless mode.
func Open(opts Options) (*Store, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = DefaultFlushEvery
	}
	opts.DefaultSettings = normalizeDefaultSettings(opts.DefaultSettings, opts.EnvStandalonePwdHash != "")

	var (
		sealer *Sealer
		err    error
	)
	if opts.Stateless {
		sealer, err = NewEphemeralSealer()
		if err != nil {
			return nil, err
		}
	} else {
		sealer, err = LoadOrCreateSealer(opts.DataDir)
		if err != nil {
			return nil, err
		}
	}

	s := &Store{
		opts:       opts,
		sealer:     sealer,
		keyHashRaw: make(map[string][32]byte),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
	}

	if opts.Stateless {
		s.state = s.newInitialState()
	} else {
		if err := s.loadOrInitStateFile(); err != nil {
			return nil, err
		}
	}

	s.rebuildHashCacheLocked()
	go s.flushLoop()
	return s, nil
}

// NewFromConfig builds Store Options directly from *config.Config.
func NewFromConfig(cfg *config.Config) (*Store, error) {
	idleMin := 0
	autoSleepDisabled := false
	if cfg.IdleTimeout == 0 {
		autoSleepDisabled = true
	} else {
		idleMin = int(cfg.IdleTimeout.Minutes())
		if idleMin <= 0 {
			idleMin = 1
		}
	}
	proxies := make([]string, len(cfg.AllowedProbeProxies))
	copy(proxies, cfg.AllowedProbeProxies)

	return Open(Options{
		DataDir:              cfg.DataDir,
		Stateless:            cfg.Stateless,
		EnvAPISecret:         cfg.APISecret,
		EnvStandalonePwdHash: cfg.StandalonePasswordHash,
		DefaultSettings: RuntimeSettings{
			IdleTimeoutMin:         idleMin,
			AutoSleepDisabled:      autoSleepDisabled,
			DisconnectGraceSec:     int(cfg.DisconnectGrace.Seconds()),
			KeepAliveMaxMin:        cfg.KeepAliveMaxMin,
			AllowPrivateURLs:       cfg.AllowPrivateURLs,
			AllowNotifications:     false,
			SingleTabMode:          false,
			singleTabModeSet:       true,
			ProbeMaxConcurrency:    cfg.ProbeMaxConcurrency,
			AllowedProbeProxies:    proxies,
			StandaloneLoginEnabled: cfg.StandalonePasswordHash != "",
			HideSelkiesSidebar:     true,
			hideSelkiesSidebarSet:  true,
			DefaultUIMode:          cfg.DefaultUIMode,
			ImmersiveMethod:        ImmersiveMethodApp,
			MobileAutoAdapt:        true,
			mobileAutoAdaptSet:     true,
			UILang:                 UILangAuto,
			UIRadius:               DefaultUIRadius,
			uiRadiusSet:            true,
			MaxActiveBrowsers:      cfg.MaxActiveBrowsers,
			ChromeExtensions:       DefaultChromeExtensionsSettings(),
		},
	})
}

func normalizeDefaultSettings(in RuntimeSettings, envHasPwd bool) RuntimeSettings {
	in.input = nil
	if in.AutoSleepDisabled {
		in.IdleTimeoutMin = 0
	} else if in.IdleTimeoutMin <= 0 {
		in.IdleTimeoutMin = 15
	}
	if in.DisconnectGraceSec < 0 {
		in.DisconnectGraceSec = 120
	}
	if in.KeepAliveMaxMin <= 0 {
		in.KeepAliveMaxMin = 360
	}
	if in.ProbeMaxConcurrency <= 0 {
		in.ProbeMaxConcurrency = config.DefaultProbeMaxConcurrency
	}
	if in.AllowedProbeProxies == nil {
		in.AllowedProbeProxies = []string{}
	}
	if envHasPwd {
		in.StandaloneLoginEnabled = true
	}
	fallbackUIMode := UIModeImmersive
	if in.ImmersiveShellDisabled {
		fallbackUIMode = UIModeStandard
	}
	if mode, err := NormalizeUIMode(in.DefaultUIMode, fallbackUIMode); err == nil {
		in.DefaultUIMode = mode
	} else {
		in.DefaultUIMode = fallbackUIMode
	}
	if in.ImmersiveShellDisabled && in.DefaultUIMode == UIModeImmersive {
		in.DefaultUIMode = UIModeStandard
	}
	if !in.hideSelkiesSidebarSet && !in.HideSelkiesSidebar {
		in.HideSelkiesSidebar = true
	}
	in.hideSelkiesSidebarSet = true
	in.ImmersiveMethod = NormalizeImmersiveMethod(in.ImmersiveMethod)
	in.NewTabMediaPolicy = NormalizeNewTabMediaPolicy(in.NewTabMediaPolicy)
	in.ScrollbarStyle = NormalizeScrollbarStyle(in.ScrollbarStyle)
	in.FontFallback = NormalizeFontFallback(in.FontFallback)
	in.FontLatinFallback = NormalizeFontLatinFallback(in.FontLatinFallback)
	in.fontLatinFallbackSet = true
	in.FontMonoFallback = NormalizeFontMonoFallback(in.FontMonoFallback)
	in.fontMonoFallbackSet = true
	if !in.mobileAutoAdaptSet && !in.MobileAutoAdapt {
		in.MobileAutoAdapt = true
	}
	in.mobileAutoAdaptSet = true
	in.singleTabModeSet = true
	in.UILang = NormalizeUILang(in.UILang)
	if !in.uiRadiusSet && in.UIRadius == 0 {
		in.UIRadius = DefaultUIRadius
	} else {
		in.UIRadius = NormalizeUIRadius(in.UIRadius)
	}
	in.uiRadiusSet = true
	if in.MaxActiveBrowsers < MinMaxActiveBrowsers {
		in.MaxActiveBrowsers = DefaultMaxActiveBrowsers
	} else if in.MaxActiveBrowsers > MaxMaxActiveBrowsers {
		in.MaxActiveBrowsers = MaxMaxActiveBrowsers
	}
	if in.Stream.Framerate == 0 {
		in.Stream = DefaultStreamSettings()
	} else {
		in.Stream.Preset = DetectStreamPreset(in.Stream)
		if in.Stream.Revision <= 0 {
			in.Stream.Revision = 1
		}
	}
	if !in.ChromeSync.Configured {
		in.ChromeSync = DefaultChromeSyncSettings()
	}
	if !in.ChromeExtensions.Configured && len(in.ChromeExtensions.Items) == 0 {
		in.ChromeExtensions = DefaultChromeExtensionsSettings()
	} else if cleanExt, err := ValidateChromeExtensionsSettings(in.ChromeExtensions); err == nil {
		in.ChromeExtensions = cleanExt
	} else {
		in.ChromeExtensions = DefaultChromeExtensionsSettings()
	}
	in.Updates = NormalizeUpdateSettings(in.Updates)
	return in
}

func (s *Store) newInitialState() persistedState {
	standalone := s.opts.DefaultSettings.StandaloneLoginEnabled
	if s.opts.EnvStandalonePwdHash != "" {
		standalone = true
	}
	st := persistedState{
		SchemaVersion:          stateSchemaVer,
		UpdatedAt:              s.opts.Now().Unix(),
		AdminPasswordHash:      "",
		PwdVer:                 1,
		StandaloneLoginEnabled: standalone,
		IgnoreEnvAPISecret:     false,
		Keys:                   []APIKeyRecord{},
		Workspaces:             make(map[string]WorkspaceRecord),
		AppPolicies:            make(map[string]AppPolicy),
		PolicyRevisions:        make(map[string]int64),
		Settings:               s.opts.DefaultSettings,
		Audit:                  []AuditEntry{},
	}
	st.Settings.StandaloneLoginEnabled = standalone
	return st
}

func (s *Store) loadOrInitStateFile() error {
	statePath := filepath.Join(s.opts.DataDir, stateFileName)
	raw, err := readStartupFile(statePath, json.Valid)
	if errors.Is(err, os.ErrNotExist) {
		s.state = s.newInitialState()
		if err := s.writeStateLocked(true); !errors.Is(err, os.ErrExist) {
			return err
		}
		// Another startup has already initialized the store. Use its state.
		raw, err = readStartupFile(statePath, json.Valid)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", statePath, err)
	}

	var loaded *persistedState
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return fmt.Errorf("parse %s: %w", statePath, err)
	}
	if loaded == nil {
		return fmt.Errorf("parse %s: expected a state object", statePath)
	}
	if loaded.SchemaVersion > stateSchemaVer {
		return fmt.Errorf("unsupported state schema version %d in %s (maximum %d)", loaded.SchemaVersion, statePath, stateSchemaVer)
	}
	if loaded.SchemaVersion <= 0 {
		loaded.SchemaVersion = stateSchemaVer
	}
	if loaded.PwdVer <= 0 {
		loaded.PwdVer = 1
	}
	if loaded.Keys == nil {
		loaded.Keys = []APIKeyRecord{}
	}
	if loaded.Workspaces == nil {
		loaded.Workspaces = make(map[string]WorkspaceRecord)
	}
	if loaded.AppPolicies == nil {
		loaded.AppPolicies = make(map[string]AppPolicy)
	} else {
		cleanedPolicies := make(map[string]AppPolicy, len(loaded.AppPolicies))
		for rawNS, rawPol := range loaded.AppPolicies {
			ns, nsErr := ValidatePolicyNamespace(rawNS)
			if nsErr != nil || rawPol.IsEmpty() {
				continue
			}
			if cleanPol, polErr := ValidateAppPolicy(rawPol); polErr == nil && !cleanPol.IsEmpty() {
				cleanedPolicies[ns] = cleanPol
			}
		}
		loaded.AppPolicies = cleanedPolicies
	}
	if loaded.PolicyRevisions == nil {
		loaded.PolicyRevisions = make(map[string]int64)
	}
	if loaded.Audit == nil {
		loaded.Audit = []AuditEntry{}
	}
	if len(loaded.Audit) > MaxAuditEntries {
		loaded.Audit = loaded.Audit[len(loaded.Audit)-MaxAuditEntries:]
	}
	if loaded.Settings.AllowedProbeProxies == nil {
		loaded.Settings.AllowedProbeProxies = []string{}
	}
	if loaded.Settings.AutoSleepDisabled {
		loaded.Settings.IdleTimeoutMin = 0
	} else if loaded.Settings.IdleTimeoutMin <= 0 {
		loaded.Settings.IdleTimeoutMin = s.opts.DefaultSettings.IdleTimeoutMin
		loaded.Settings.AutoSleepDisabled = s.opts.DefaultSettings.AutoSleepDisabled
	}
	if loaded.Settings.KeepAliveMaxMin <= 0 {
		loaded.Settings.KeepAliveMaxMin = s.opts.DefaultSettings.KeepAliveMaxMin
	}
	if loaded.Settings.ProbeMaxConcurrency <= 0 {
		loaded.Settings.ProbeMaxConcurrency = s.opts.DefaultSettings.ProbeMaxConcurrency
	}
	if mode, err := NormalizeUIMode(loaded.Settings.DefaultUIMode, s.opts.DefaultSettings.DefaultUIMode); err == nil {
		loaded.Settings.DefaultUIMode = mode
	} else {
		loaded.Settings.DefaultUIMode = UIModeImmersive
	}
	if loaded.Settings.ImmersiveShellDisabled && loaded.Settings.DefaultUIMode == UIModeImmersive {
		loaded.Settings.DefaultUIMode = UIModeStandard
	}
	if !loaded.Settings.hideSelkiesSidebarSet && !loaded.Settings.HideSelkiesSidebar {
		loaded.Settings.HideSelkiesSidebar = true
	}
	loaded.Settings.hideSelkiesSidebarSet = true
	loaded.Settings.ImmersiveMethod = NormalizeImmersiveMethod(loaded.Settings.ImmersiveMethod)
	loaded.Settings.NewTabMediaPolicy = NormalizeNewTabMediaPolicy(loaded.Settings.NewTabMediaPolicy)
	loaded.Settings.ScrollbarStyle = NormalizeScrollbarStyle(loaded.Settings.ScrollbarStyle)
	loaded.Settings.FontFallback = NormalizeFontFallback(loaded.Settings.FontFallback)
	loaded.Settings.FontLatinFallback = NormalizeFontLatinFallback(loaded.Settings.FontLatinFallback)
	loaded.Settings.fontLatinFallbackSet = true
	loaded.Settings.FontMonoFallback = NormalizeFontMonoFallback(loaded.Settings.FontMonoFallback)
	loaded.Settings.fontMonoFallbackSet = true
	if loaded.Settings.FontRevision < 0 {
		loaded.Settings.FontRevision = 0
	}
	if !loaded.Settings.mobileAutoAdaptSet && !loaded.Settings.MobileAutoAdapt {
		loaded.Settings.MobileAutoAdapt = true
	}
	loaded.Settings.mobileAutoAdaptSet = true
	loaded.Settings.singleTabModeSet = true
	loaded.Settings.UILang = NormalizeUILang(loaded.Settings.UILang)
	if !loaded.Settings.uiRadiusSet {
		loaded.Settings.UIRadius = s.opts.DefaultSettings.UIRadius
	} else {
		loaded.Settings.UIRadius = NormalizeUIRadius(loaded.Settings.UIRadius)
	}
	loaded.Settings.uiRadiusSet = true
	if loaded.Settings.MaxActiveBrowsers < MinMaxActiveBrowsers {
		loaded.Settings.MaxActiveBrowsers = s.opts.DefaultSettings.MaxActiveBrowsers
		if loaded.Settings.MaxActiveBrowsers < MinMaxActiveBrowsers {
			loaded.Settings.MaxActiveBrowsers = DefaultMaxActiveBrowsers
		}
	} else if loaded.Settings.MaxActiveBrowsers > MaxMaxActiveBrowsers {
		loaded.Settings.MaxActiveBrowsers = MaxMaxActiveBrowsers
	}
	if loaded.Settings.Stream.Framerate == 0 {
		loaded.Settings.Stream = DefaultStreamSettings()
	} else {
		loaded.Settings.Stream.Preset = DetectStreamPreset(loaded.Settings.Stream)
		if loaded.Settings.Stream.Revision <= 0 {
			loaded.Settings.Stream.Revision = 1
		}
	}
	if !loaded.Settings.ChromeSync.Configured {
		loaded.Settings.ChromeSync = DefaultChromeSyncSettings()
	}
	if !loaded.Settings.ChromeExtensions.Configured && len(loaded.Settings.ChromeExtensions.Items) == 0 {
		loaded.Settings.ChromeExtensions = DefaultChromeExtensionsSettings()
	} else if cleanExt, extErr := ValidateChromeExtensionsSettings(loaded.Settings.ChromeExtensions); extErr == nil {
		loaded.Settings.ChromeExtensions = cleanExt
	} else {
		loaded.Settings.ChromeExtensions = DefaultChromeExtensionsSettings()
	}
	loaded.Settings.input = nil
	loaded.Settings.Updates = NormalizeUpdateSettings(loaded.Settings.Updates)
	loaded.Settings.StandaloneLoginEnabled = loaded.StandaloneLoginEnabled
	// Retain sequence numbers across fast restarts within the same second.
	for _, entry := range loaded.Audit {
		if suffix, ok := strings.CutPrefix(entry.ID, fmt.Sprintf("aud_%d_", entry.Timestamp)); ok {
			if seq, err := strconv.ParseUint(suffix, 10, 64); err == nil {
				s.auditSeq = max(s.auditSeq, seq)
			}
		}
	}
	s.state = *loaded
	return nil
}

func (s *Store) rebuildHashCacheLocked() {
	clear(s.keyHashRaw)
	for _, k := range s.state.Keys {
		if raw, err := hex.DecodeString(k.KeyHash); err == nil && len(raw) == 32 {
			var sum [32]byte
			copy(sum[:], raw)
			s.keyHashRaw[k.ID] = sum
		}
	}
}

// Sealer exposes the underlying Sealer for deterministic subkey derivation (session & admin cookies).
func (s *Store) Sealer() *Sealer {
	return s.sealer
}

// Stateless reports whether Store is operating in explicit stateless mode.
func (s *Store) Stateless() bool {
	return s.opts.Stateless
}

// Close stops background lazy flushing and performs a final flush if dirty.
func (s *Store) Close() error {
	var flushErr error
	s.stopOnce.Do(func() {
		close(s.stopCh)
		<-s.doneCh
		flushErr = s.Flush()
	})
	return flushErr
}

// Flush persists in-memory usage counter updates immediately if dirty.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty || s.opts.Stateless {
		s.dirty = false
		return nil
	}
	if err := s.saveLocked(); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

func (s *Store) flushLoop() {
	defer close(s.doneCh)
	ticker := time.NewTicker(s.opts.FlushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			_ = s.Flush()
		}
	}
}

func (s *Store) saveLocked() error {
	return s.writeStateLocked(false)
}

func (s *Store) writeStateLocked(initial bool) error {
	if s.opts.Stateless {
		return nil
	}
	next := s.state
	next.UpdatedAt = s.opts.Now().Unix()
	next.StandaloneLoginEnabled = next.Settings.StandaloneLoginEnabled

	payload, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state.json: %w", err)
	}
	payload = append(payload, '\n')

	if err := writeStoreFile(filepath.Join(s.opts.DataDir, stateFileName), payload, initial); err != nil {
		return err
	}
	s.state = next
	s.dirty = false
	return nil
}

// Initialized reports whether an admin password exists (either in state.json or fallback .env hash).
func (s *Store) Initialized() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.effectivePasswordHashLocked() != ""
}

// PasswordSource returns "state", "env", or "none".
func (s *Store) PasswordSource() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state.AdminPasswordHash != "" {
		return "state"
	}
	if s.opts.EnvStandalonePwdHash != "" {
		return "env"
	}
	return "none"
}

// PwdVer returns the current admin password version embedded into admin session cookies.
func (s *Store) PwdVer() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.PwdVer
}

// StandaloneLoginEnabled reports whether /login direct browser desktop login is enabled (OD-1).
func (s *Store) StandaloneLoginEnabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.state.Settings.StandaloneLoginEnabled {
		return false
	}
	return s.effectivePasswordHashLocked() != ""
}

func (s *Store) effectivePasswordHashLocked() string {
	if s.state.AdminPasswordHash != "" {
		return s.state.AdminPasswordHash
	}
	return s.opts.EnvStandalonePwdHash
}

// SetupAdminPassword atomically sets the initial admin password once when uninitialized.
func (s *Store) SetupAdminPassword(password, ip string) (int64, error) {
	if err := validatePasswordStrength(password); err != nil {
		return 0, err
	}
	// Pre-compute PBKDF2 hash outside write lock, then verify uninitialized under write lock.
	hash, err := auth.HashPassword(password)
	if err != nil {
		return 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.opts.Stateless {
		return 0, ErrStatelessReadOnly
	}
	if s.effectivePasswordHashLocked() != "" {
		return 0, ErrAlreadyInitialized
	}
	s.state.AdminPasswordHash = hash
	if s.state.PwdVer <= 0 {
		s.state.PwdVer = 1
	}
	if err := s.saveWithAuditLocked("SETUP", AuditCategoryAuth, "管理员 Web 会话", ip, "完成首次管理员访问口令初始化"); err != nil {
		s.state.AdminPasswordHash = ""
		return 0, err
	}
	return s.state.PwdVer, nil
}

// VerifyAdminPassword checks password against the active admin password hash in constant time.
func (s *Store) VerifyAdminPassword(password string) (int64, bool) {
	s.mu.RLock()
	hash := s.effectivePasswordHashLocked()
	ver := s.state.PwdVer
	s.mu.RUnlock()

	if hash == "" || password == "" {
		return 0, false
	}
	if !auth.VerifyPassword(password, hash) {
		return 0, false
	}
	return ver, true
}

// ChangeAdminPassword verifies currentPassword, updates adminPasswordHash, increments PwdVer, and persists atomically.
func (s *Store) ChangeAdminPassword(currentPassword, newPassword, ip string) (int64, error) {
	if err := validatePasswordStrength(newPassword); err != nil {
		return 0, err
	}
	s.mu.RLock()
	curHash := s.effectivePasswordHashLocked()
	curVer := s.state.PwdVer
	stateless := s.opts.Stateless
	s.mu.RUnlock()

	if stateless {
		return 0, ErrStatelessReadOnly
	}
	if curHash == "" {
		return 0, ErrNotInitialized
	}
	if !auth.VerifyPassword(currentPassword, curHash) {
		return 0, ErrInvalidPassword
	}

	newHash, err := auth.HashPassword(newPassword)
	if err != nil {
		return 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Re-verify under write lock in case a concurrent password change just occurred.
	// Validate the verified snapshot, avoiding another password derivation
	// while holding the exclusive lock shared by all workspace requests.
	if s.state.PwdVer != curVer || s.effectivePasswordHashLocked() != curHash {
		return 0, ErrInvalidPassword
	}
	prevHash := s.state.AdminPasswordHash
	prevVer := s.state.PwdVer

	s.state.AdminPasswordHash = newHash
	s.state.PwdVer++
	if err := s.saveWithAuditLocked("PASSWORD_CHANGE", AuditCategoryAuth, "管理员 Web 会话", ip, fmt.Sprintf("更新管理员访问口令 (pwdVer=%d，旧会话已吊销)", s.state.PwdVer)); err != nil {
		s.state.AdminPasswordHash = prevHash
		s.state.PwdVer = prevVer
		return 0, err
	}
	return s.state.PwdVer, nil
}

func validatePasswordStrength(pw string) error {
	if n := utf8.RuneCountInString(pw); n < MinPasswordLen || n > MaxPasswordLen {
		return ErrWeakPassword
	}
	return nil
}

// ValidateScopes validates, deduplicates, and canonicalizes requested API key scopes.
func ValidateScopes(scopes []string) ([]string, error) {
	want := make(map[string]bool, len(scopes))
	for _, raw := range scopes {
		sc := strings.ToLower(strings.TrimSpace(raw))
		switch sc {
		case ScopeBrowserRead, "read":
			want[ScopeBrowserRead] = true
		case ScopeBrowserLaunch, "launch":
			want[ScopeBrowserLaunch] = true
		case ScopeBrowserControl, "control":
			want[ScopeBrowserControl] = true
		case ScopeBrowserProbe, "probe":
			want[ScopeBrowserProbe] = true
		case "":
			continue
		default:
			return nil, fmt.Errorf("%w: unknown scope %q", ErrInvalidKeyInput, raw)
		}
	}
	if len(want) == 0 {
		return nil, fmt.Errorf("%w: at least one scope is required", ErrInvalidKeyInput)
	}
	out := make([]string, 0, len(want))
	for _, canonical := range AllScopes {
		if want[canonical] {
			out = append(out, canonical)
		}
	}
	return out, nil
}

// CreateKeyInput specifies parameters for issuing a new named API key.
type CreateKeyInput struct {
	Name          string   `json:"name"`
	Caller        string   `json:"caller"`
	Namespace     string   `json:"namespace,omitempty"`
	Scopes        []string `json:"scopes"`
	ExpiresAt     *int64   `json:"expiresAt"`
	ExpiresInDays int      `json:"expiresInDays"`
}

func expiryAfterDays(now time.Time, days int) (*int64, error) {
	const day = 24 * time.Hour
	if days > int((1<<63-1)/day) {
		return nil, fmt.Errorf("%w: expiresInDays exceeds supported duration", ErrInvalidKeyInput)
	}
	exp := now.Add(time.Duration(days) * day).Unix()
	return &exp, nil
}

// CreateAPIKey generates a 256-bit `agc_*` API key, seals it with KeyID AAD, persists state.json, and returns the view + one-time plaintext.
func (s *Store) CreateAPIKey(in CreateKeyInput, ip string) (APIKeyView, string, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len([]rune(name)) > 64 {
		return APIKeyView{}, "", fmt.Errorf("%w: name must be 1..64 characters", ErrInvalidKeyInput)
	}
	caller := strings.TrimSpace(in.Caller)
	if len([]rune(caller)) > 64 {
		return APIKeyView{}, "", fmt.Errorf("%w: caller must be <= 64 characters", ErrInvalidKeyInput)
	}
	ns, err := ValidateNamespace(in.Namespace)
	if err != nil {
		return APIKeyView{}, "", err
	}
	var scopes []string
	if in.Scopes == nil {
		scopes = append([]string(nil), AllScopes...)
	} else {
		scopes, err = ValidateScopes(in.Scopes)
		if err != nil {
			return APIKeyView{}, "", err
		}
	}

	var idBytes [8]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return APIKeyView{}, "", err
	}
	keyID := "k_" + hex.EncodeToString(idBytes[:])

	var secretBytes [32]byte
	if _, err := rand.Read(secretBytes[:]); err != nil {
		return APIKeyView{}, "", err
	}
	plainKey := "agc_" + base64.RawURLEncoding.EncodeToString(secretBytes[:])
	prefix, suffix := extractPrefixSuffix(plainKey)

	sum := sha256.Sum256([]byte(plainKey))
	sealed, err := s.sealer.SealAPIKey(plainKey, keyID)
	if err != nil {
		return APIKeyView{}, "", err
	}

	now := s.opts.Now()
	var expiresAt *int64
	if in.ExpiresAt != nil && *in.ExpiresAt > 0 {
		exp := *in.ExpiresAt
		expiresAt = &exp
	} else if in.ExpiresInDays > 0 {
		expiresAt, err = expiryAfterDays(now, in.ExpiresInDays)
		if err != nil {
			return APIKeyView{}, "", err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.opts.Stateless {
		return APIKeyView{}, "", ErrStatelessReadOnly
	}
	if len(s.state.Keys) >= MaxAPIKeys {
		return APIKeyView{}, "", ErrTooManyKeys
	}

	rec := APIKeyRecord{
		ID:           keyID,
		Name:         name,
		Caller:       caller,
		Namespace:    ns,
		Prefix:       prefix,
		Suffix:       suffix,
		KeyHash:      hex.EncodeToString(sum[:]),
		SealedSecret: sealed,
		Scopes:       scopes,
		Enabled:      true,
		CreatedAt:    now.Unix(),
		ExpiresAt:    expiresAt,
	}
	s.state.Keys = append([]APIKeyRecord{rec}, s.state.Keys...)
	s.keyHashRaw[keyID] = sum

	nsSuffix := ""
	if rec.Namespace != "" {
		nsSuffix = " ns=" + rec.Namespace
	}
	if err := s.saveWithAuditLocked(
		"KEY_CREATE",
		AuditCategoryAuth,
		"管理员 Web 会话",
		ip,
		fmt.Sprintf("新建 API Key: %s (%s)%s [%s]", rec.Name, maskPrefixSuffix(rec.Prefix, rec.Suffix), nsSuffix, strings.Join(shortScopes(rec.Scopes), ", ")),
	); err != nil {
		s.state.Keys = s.state.Keys[1:]
		delete(s.keyHashRaw, keyID)
		return APIKeyView{}, "", err
	}
	return s.toKeyViewLocked(rec, now.Unix()), plainKey, nil
}

// ListAPIKeys returns sanitized key views alongside .env master key status.
func (s *Store) ListAPIKeys() ([]APIKeyView, EnvKeyStatus) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	nowUnix := s.opts.Now().Unix()
	views := make([]APIKeyView, 0, len(s.state.Keys))
	for _, rec := range s.state.Keys {
		views = append(views, s.toKeyViewLocked(rec, nowUnix))
	}

	envEffNS := EffectiveKeyNamespace(EnvMasterKeyID, "")
	var envSummary []string
	envHasCustom := false
	if s.state.AppPolicies != nil {
		if pol, ok := s.state.AppPolicies[envEffNS]; ok && !pol.IsEmpty() {
			envHasCustom = true
			envSummary = SummarizeAppPolicy(pol)
		}
	}
	envStatus := EnvKeyStatus{
		Configured:         s.opts.EnvAPISecret != "",
		Ignored:            s.state.IgnoreEnvAPISecret,
		EffectiveNamespace: envEffNS,
		HasCustomPolicy:    envHasCustom,
		PolicySummary:      envSummary,
		Scopes:             append([]string(nil), AllScopes...),
		LastUsedAt:         s.envLastUsed,
		LastUsedIP:         s.envLastIP,
		UseCount:           s.envUseCount,
	}
	if s.opts.EnvAPISecret != "" {
		p, sf := extractPrefixSuffix(s.opts.EnvAPISecret)
		envStatus.Prefix = p
		envStatus.Suffix = sf
		envStatus.Masked = maskPrefixSuffix(p, sf)
		envStatus.SecretLength = len(s.opts.EnvAPISecret)
	}
	return views, envStatus
}

// ActiveKeysCount returns the count of currently enabled, non-expired API keys (including active .env master key if configured and not ignored).
func (s *Store) ActiveKeysCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	nowUnix := s.opts.Now().Unix()
	count := 0
	for _, k := range s.state.Keys {
		if k.Enabled && (k.ExpiresAt == nil || nowUnix < *k.ExpiresAt) {
			count++
		}
	}
	if s.opts.EnvAPISecret != "" && !s.state.IgnoreEnvAPISecret {
		count++
	}
	return count
}

// UpdateKeyInput specifies mutable fields for PATCH /admin/api/keys/{id}.
type UpdateKeyInput struct {
	Name          *string  `json:"name"`
	Caller        *string  `json:"caller"`
	Namespace     *string  `json:"namespace"`
	Enabled       *bool    `json:"enabled"`
	Scopes        []string `json:"scopes"`
	ExpiresAt     *int64   `json:"expiresAt"`
	ClearExpiry   bool     `json:"clearExpiry"`
	ExpiresInDays *int     `json:"expiresInDays"`
}

// UpdateAPIKey updates metadata, namespace, enabled flag, scopes, or expiry of an existing key.
func (s *Store) UpdateAPIKey(id string, in UpdateKeyInput, ip string) (APIKeyView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.opts.Stateless {
		return APIKeyView{}, ErrStatelessReadOnly
	}
	idx := s.findKeyIndexLocked(id)
	if idx < 0 {
		return APIKeyView{}, ErrKeyNotFound
	}
	orig := s.state.Keys[idx]
	updated := orig

	var changes []string
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" || len([]rune(name)) > 64 {
			return APIKeyView{}, fmt.Errorf("%w: name must be 1..64 characters", ErrInvalidKeyInput)
		}
		if name != updated.Name {
			updated.Name = name
			changes = append(changes, "名称="+name)
		}
	}
	if in.Caller != nil {
		caller := strings.TrimSpace(*in.Caller)
		if len([]rune(caller)) > 64 {
			return APIKeyView{}, fmt.Errorf("%w: caller must be <= 64 characters", ErrInvalidKeyInput)
		}
		updated.Caller = caller
	}
	if in.Namespace != nil {
		ns, err := ValidateNamespace(*in.Namespace)
		if err != nil {
			return APIKeyView{}, err
		}
		if ns != updated.Namespace {
			updated.Namespace = ns
			nsLabel := ns
			if nsLabel == "" {
				nsLabel = "自动(" + EffectiveKeyNamespace(updated.ID, "") + ")"
			}
			changes = append(changes, "命名空间="+nsLabel)
		}
	}
	if in.Scopes != nil {
		scopes, err := ValidateScopes(in.Scopes)
		if err != nil {
			return APIKeyView{}, err
		}
		if !stringSlicesEqual(effectiveKeyScopes(updated.Scopes), scopes) {
			changes = append(changes, "权限=["+strings.Join(shortScopes(scopes), ",")+"]")
		}
		updated.Scopes = scopes
	}
	if in.Enabled != nil && *in.Enabled != updated.Enabled {
		updated.Enabled = *in.Enabled
		if updated.Enabled {
			changes = append(changes, "状态=启用")
		} else {
			changes = append(changes, "状态=停用")
		}
	}
	now := s.opts.Now()
	if in.ClearExpiry {
		updated.ExpiresAt = nil
		changes = append(changes, "有效期=永久")
	} else if in.ExpiresAt != nil {
		if *in.ExpiresAt <= 0 {
			updated.ExpiresAt = nil
		} else {
			exp := *in.ExpiresAt
			updated.ExpiresAt = &exp
		}
	} else if in.ExpiresInDays != nil {
		if *in.ExpiresInDays <= 0 {
			updated.ExpiresAt = nil
		} else {
			expiry, err := expiryAfterDays(now, *in.ExpiresInDays)
			if err != nil {
				return APIKeyView{}, err
			}
			updated.ExpiresAt = expiry
		}
	}

	// Check for remaining users of the old namespace after moving this key.
	s.state.Keys[idx] = updated
	var migratedFromNS, migratedToNS string
	var migratedPol AppPolicy
	var migratedPrevRev int64
	oldEffNS := EffectiveKeyNamespace(orig.ID, orig.Namespace)
	newEffNS := EffectiveKeyNamespace(updated.ID, updated.Namespace)
	if oldEffNS != newEffNS && oldEffNS == "key_"+orig.ID && newEffNS != StandaloneNamespace && s.state.AppPolicies != nil {
		oldPol, hasOld := s.state.AppPolicies[oldEffNS]
		newPol, hasNew := s.state.AppPolicies[newEffNS]
		if hasOld && !oldPol.IsEmpty() && (!hasNew || newPol.IsEmpty()) {
			migratedFromNS = oldEffNS
			migratedToNS = newEffNS
			migratedPol = oldPol.Clone()
			s.state.AppPolicies[newEffNS] = migratedPol.Clone()
			if !s.isNamespaceReferencedLocked(oldEffNS) {
				delete(s.state.AppPolicies, oldEffNS)
			}
			if s.state.PolicyRevisions == nil {
				s.state.PolicyRevisions = make(map[string]int64)
			}
			migratedPrevRev = s.state.PolicyRevisions[newEffNS]
			s.state.PolicyRevisions[newEffNS] = migratedPrevRev + 1
			changes = append(changes, "应用策略自动迁移="+oldEffNS+"->"+newEffNS)
		}
	}

	detail := fmt.Sprintf("更新 API Key: %s (%s)", updated.Name, strings.Join(changes, ", "))
	if len(changes) == 0 {
		detail = fmt.Sprintf("更新 API Key: %s", updated.Name)
	}
	if err := s.saveWithAuditLocked("KEY_UPDATE", AuditCategoryAuth, "管理员 Web 会话", ip, detail); err != nil {
		s.state.Keys[idx] = orig
		if migratedFromNS != "" {
			s.state.AppPolicies[migratedFromNS] = migratedPol
			delete(s.state.AppPolicies, migratedToNS)
			if migratedPrevRev == 0 {
				delete(s.state.PolicyRevisions, migratedToNS)
			} else {
				s.state.PolicyRevisions[migratedToNS] = migratedPrevRev
			}
		}
		return APIKeyView{}, err
	}
	return s.toKeyViewLocked(updated, now.Unix()), nil
}

// DeleteAPIKey permanently revokes and deletes an API key.
func (s *Store) DeleteAPIKey(id, ip string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.opts.Stateless {
		return ErrStatelessReadOnly
	}
	idx := s.findKeyIndexLocked(id)
	if idx < 0 {
		return ErrKeyNotFound
	}
	removed := s.state.Keys[idx]
	previous := s.state
	s.state.Keys = append(s.state.Keys[:idx:idx], s.state.Keys[idx+1:]...)
	s.removeOrphanPolicyLocked(EffectiveKeyNamespace(removed.ID, removed.Namespace))
	delete(s.keyHashRaw, id)

	if err := s.saveWithAuditLocked(
		"KEY_DELETE",
		AuditCategoryAuth,
		"管理员 Web 会话",
		ip,
		fmt.Sprintf("吊销并删除 API Key: %s (%s)", removed.Name, maskPrefixSuffix(removed.Prefix, removed.Suffix)),
	); err != nil {
		s.state = previous
		s.rebuildHashCacheLocked()
		return err
	}
	return nil
}

// RevealAPIKey unseals an API key plaintext for an authenticated admin session and writes a mandatory KEY_REVEAL audit entry.
func (s *Store) RevealAPIKey(id, mode, ip string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	modeLabel := "查看明文"
	if strings.EqualFold(strings.TrimSpace(mode), "copy") {
		modeLabel = "复制明文"
	}

	if id == EnvMasterKeyID {
		if s.opts.EnvAPISecret == "" {
			return "", ErrKeyNotFound
		}
		p, sf := extractPrefixSuffix(s.opts.EnvAPISecret)
		if err := s.saveWithAuditLocked(
			"KEY_REVEAL",
			AuditCategoryReveal,
			"管理员 Web 会话",
			ip,
			fmt.Sprintf("%s: 环境变量内置主密钥 (%s)", modeLabel, maskPrefixSuffix(p, sf)),
		); err != nil {
			return "", fmt.Errorf("%w: %w", ErrAuditSaveFailed, err)
		}
		return s.opts.EnvAPISecret, nil
	}

	idx := s.findKeyIndexLocked(id)
	if idx < 0 {
		return "", ErrKeyNotFound
	}
	rec := s.state.Keys[idx]
	plain, err := s.sealer.UnsealAPIKey(rec.SealedSecret, rec.ID)
	if err != nil {
		s.appendAuditLocked(
			"KEY_REVEAL",
			AuditCategoryReveal,
			"管理员 Web 会话",
			ip,
			fmt.Sprintf("%s失败 (封存校验拒绝): %s (%s)", modeLabel, rec.Name, maskPrefixSuffix(rec.Prefix, rec.Suffix)),
		)
		s.dirty = true
		_ = s.saveLocked()
		return "", err
	}

	if err := s.saveWithAuditLocked(
		"KEY_REVEAL",
		AuditCategoryReveal,
		"管理员 Web 会话",
		ip,
		fmt.Sprintf("%s API Key: %s (%s)", modeLabel, rec.Name, maskPrefixSuffix(rec.Prefix, rec.Suffix)),
	); err != nil {
		return "", fmt.Errorf("%w: %w", ErrAuditSaveFailed, err)
	}
	return plain, nil
}

// SetIgnoreEnvAPISecret toggles whether the .env ANGE_CHROME_API_SECRET fallback is ignored.
func (s *Store) SetIgnoreEnvAPISecret(ignore bool, ip string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.opts.Stateless {
		return ErrStatelessReadOnly
	}
	prev := s.state.IgnoreEnvAPISecret
	s.state.IgnoreEnvAPISecret = ignore

	msg := "恢复兼容环境变量内置主密钥"
	if ignore {
		msg = "停用环境变量内置主密钥（仅允许后台签发的 API Key）"
	}
	if err := s.saveWithAuditLocked("ENV_KEY_POLICY", AuditCategoryAuth, "管理员 Web 会话", ip, msg); err != nil {
		s.state.IgnoreEnvAPISecret = prev
		return err
	}
	return nil
}

// VerifyBearerKey authenticates token in constant time against stored API keys (and .env master key if enabled),
// checks enabled/expiry state and required scopes, and updates usage counters.
func (s *Store) VerifyBearerKey(token, clientIP string, requiredScopes ...string) (*VerifiedKey, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, ErrInvalidBearer
	}
	incomingHash := sha256.Sum256([]byte(token))

	s.mu.Lock()
	defer s.mu.Unlock()

	nowUnix := s.opts.Now().Unix()

	// 1. Check .env master key when configured and not ignored.
	if !s.state.IgnoreEnvAPISecret && s.opts.EnvAPISecret != "" {
		if subtle.ConstantTimeCompare([]byte(token), []byte(s.opts.EnvAPISecret)) == 1 {
			s.envUseCount++
			s.envLastUsed = nowUnix
			s.envLastIP = clientIP
			return &VerifiedKey{
				ID:        EnvMasterKeyID,
				Name:      "环境变量内置主密钥",
				Caller:    "env",
				Namespace: "",
				IsEnv:     true,
				Scopes:    append([]string(nil), AllScopes...),
			}, nil
		}
	}

	// 2. Constant-time scan over stored API keys (<= 50 entries).
	matchedIdx := -1
	for i := range s.state.Keys {
		rec := &s.state.Keys[i]
		expectedHash, ok := s.keyHashRaw[rec.ID]
		if !ok {
			continue
		}
		if subtle.ConstantTimeCompare(incomingHash[:], expectedHash[:]) == 1 && matchedIdx < 0 {
			matchedIdx = i
		}
	}
	if matchedIdx < 0 {
		return nil, ErrInvalidBearer
	}

	rec := &s.state.Keys[matchedIdx]
	if !rec.Enabled {
		return nil, ErrInvalidBearer
	}
	if rec.ExpiresAt != nil && nowUnix >= *rec.ExpiresAt {
		return nil, ErrInvalidBearer
	}

	recScopes := effectiveKeyScopes(rec.Scopes)
	for _, reqScope := range requiredScopes {
		if reqScope == "" {
			continue
		}
		if !containsScope(recScopes, reqScope) {
			return nil, &InsufficientScopeError{RequiredScope: reqScope}
		}
	}

	rec.UseCount++
	rec.LastUsedAt = nowUnix
	rec.LastUsedIP = clientIP
	s.dirty = true

	return &VerifiedKey{
		ID:        rec.ID,
		Name:      rec.Name,
		Caller:    rec.Caller,
		Namespace: rec.Namespace,
		IsEnv:     false,
		Scopes:    recScopes,
	}, nil
}

// ActiveIssuer checks a ticket or session issuer without unsealing the key or updating API usage.
func (s *Store) ActiveIssuer(id, namespace string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if id == EnvMasterKeyID {
		return !s.state.IgnoreEnvAPISecret && s.opts.EnvAPISecret != "" && namespace == EffectiveKeyNamespace(id, "")
	}
	i := s.findKeyIndexLocked(id)
	if i < 0 {
		return false
	}
	key := s.state.Keys[i]
	return key.Enabled && (key.ExpiresAt == nil || s.opts.Now().Unix() < *key.ExpiresAt) &&
		EffectiveKeyNamespace(id, key.Namespace) == namespace
}

// GetSettings returns a copy of current RuntimeSettings.
func (s *Store) GetSettings() RuntimeSettings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.settingsLocked()
}

func (s *Store) settingsLocked() RuntimeSettings {
	out := s.state.Settings
	out.AllowedProbeProxies = append([]string(nil), s.state.Settings.AllowedProbeProxies...)
	out.ChromeExtensions = s.state.Settings.ChromeExtensions.Clone()
	return out
}

// UILang returns the persisted UI language mode ("auto", "zh-CN", "zh-TW", or "en").
func (s *Store) UILang() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return NormalizeUILang(s.state.Settings.UILang)
}

// UIRadius returns the persisted global UI corner radius in px (0..28, default 16).
func (s *Store) UIRadius() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.state.Settings.uiRadiusSet {
		return DefaultUIRadius
	}
	return NormalizeUIRadius(s.state.Settings.UIRadius)
}

// ValidateRuntimeSettings checks invariants on RuntimeSettings before saving and hot-applying.
func ValidateRuntimeSettings(in RuntimeSettings) (RuntimeSettings, error) {
	in.input = nil
	if in.IdleTimeoutMin < 0 || in.IdleTimeoutMin > 1440 {
		return in, errors.New("idleTimeoutMin must be between 0 and 1440 (0 disables auto-sleep)")
	}
	in.AutoSleepDisabled = in.IdleTimeoutMin == 0
	if in.DisconnectGraceSec < 0 || in.DisconnectGraceSec > 3600 {
		return in, errors.New("disconnectGraceSec must be between 0 and 3600")
	}
	if in.KeepAliveMaxMin < 1 || in.KeepAliveMaxMin > 1440 {
		return in, errors.New("keepAliveMaxMin must be between 1 and 1440")
	}
	if in.ProbeMaxConcurrency < 1 || in.ProbeMaxConcurrency > config.MaxProbeConcurrencyLimit {
		return in, fmt.Errorf("probeMaxConcurrency must be between 1 and %d", config.MaxProbeConcurrencyLimit)
	}
	if in.MaxActiveBrowsers == 0 {
		in.MaxActiveBrowsers = DefaultMaxActiveBrowsers
	} else if in.MaxActiveBrowsers < MinMaxActiveBrowsers || in.MaxActiveBrowsers > MaxMaxActiveBrowsers {
		return in, fmt.Errorf("maxActiveBrowsers must be between %d and %d", MinMaxActiveBrowsers, MaxMaxActiveBrowsers)
	}
	fallbackUIMode := UIModeImmersive
	if in.ImmersiveShellDisabled {
		fallbackUIMode = UIModeStandard
	}
	cleanUIMode, err := NormalizeUIMode(in.DefaultUIMode, fallbackUIMode)
	if err != nil {
		return in, err
	}
	in.DefaultUIMode = cleanUIMode
	if in.DefaultUIMode == UIModeImmersive {
		in.ImmersiveShellDisabled = false
	}
	if !in.hideSelkiesSidebarSet && !in.HideSelkiesSidebar {
		in.HideSelkiesSidebar = true
	}
	in.hideSelkiesSidebarSet = true
	if strings.TrimSpace(in.ImmersiveMethod) == "" {
		in.ImmersiveMethod = ImmersiveMethodApp
	} else {
		cleanMethod, err := ValidateImmersiveMethod(in.ImmersiveMethod)
		if err != nil {
			return in, err
		}
		in.ImmersiveMethod = cleanMethod
	}
	if strings.TrimSpace(in.NewTabMediaPolicy) == "" {
		in.NewTabMediaPolicy = NewTabMediaPolicyPause
	} else {
		cleanMediaPol, err := ValidateNewTabMediaPolicy(in.NewTabMediaPolicy)
		if err != nil {
			return in, err
		}
		in.NewTabMediaPolicy = cleanMediaPol
	}
	if strings.TrimSpace(in.ScrollbarStyle) == "" {
		in.ScrollbarStyle = ScrollbarStyleOverlay
	} else {
		cleanScrollbar, err := ValidateScrollbarStyle(in.ScrollbarStyle)
		if err != nil {
			return in, err
		}
		in.ScrollbarStyle = cleanScrollbar
	}
	cleanFallback, err := ValidateFontFallback(in.FontFallback)
	if err != nil {
		return in, err
	}
	in.FontFallback = cleanFallback
	cleanLatinFallback, err := ValidateFontLatinFallback(in.FontLatinFallback)
	if err != nil {
		return in, err
	}
	in.FontLatinFallback = cleanLatinFallback
	in.fontLatinFallbackSet = true
	cleanMonoFallback, err := ValidateFontMonoFallback(in.FontMonoFallback)
	if err != nil {
		return in, err
	}
	in.FontMonoFallback = cleanMonoFallback
	in.fontMonoFallbackSet = true
	if !in.mobileAutoAdaptSet && !in.MobileAutoAdapt {
		in.MobileAutoAdapt = true
	}
	in.mobileAutoAdaptSet = true
	in.singleTabModeSet = true
	if strings.TrimSpace(in.UILang) == "" {
		in.UILang = UILangAuto
	} else {
		cleanLang, err := ValidateUILang(in.UILang)
		if err != nil {
			return in, err
		}
		in.UILang = cleanLang
	}
	if in.UIRadius < MinUIRadius || in.UIRadius > MaxUIRadius {
		return in, fmt.Errorf("uiRadius must be between %d and %d", MinUIRadius, MaxUIRadius)
	}
	if !in.uiRadiusSet && in.UIRadius == 0 {
		in.UIRadius = DefaultUIRadius
	}
	in.uiRadiusSet = true

	cleaned := make([]string, 0, len(in.AllowedProbeProxies))
	seen := make(map[string]bool, len(in.AllowedProbeProxies))
	for _, p := range in.AllowedProbeProxies {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		cleaned = append(cleaned, trimmed)
	}
	if err := cdp.ValidateProbeProxyAllowlist(cleaned); err != nil {
		return in, fmt.Errorf("invalid allowedProbeProxies: %w", err)
	}
	in.AllowedProbeProxies = cleaned
	if in.Stream == (StreamSettings{}) {
		in.Stream = DefaultStreamSettings()
	} else {
		streamClean, err := ValidateStreamSettings(in.Stream)
		if err != nil {
			return in, err
		}
		in.Stream = streamClean
	}
	in.ChromeSync.Configured = true
	if !in.ChromeExtensions.Configured && len(in.ChromeExtensions.Items) == 0 {
		in.ChromeExtensions = DefaultChromeExtensionsSettings()
	} else {
		extClean, err := ValidateChromeExtensionsSettings(in.ChromeExtensions)
		if err != nil {
			return in, err
		}
		in.ChromeExtensions = extClean
	}
	updClean, err := ValidateUpdateSettings(in.Updates)
	if err != nil {
		return in, err
	}
	in.Updates = updClean
	return in, nil
}

// UpdateSettings validates and atomically persists RuntimeSettings.
func (s *Store) UpdateSettings(in RuntimeSettings, ip string) (RuntimeSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateSettingsLocked(in, ip)
}

func (s *Store) updateSettingsLocked(in RuntimeSettings, ip string) (RuntimeSettings, error) {
	if s.opts.Stateless {
		return RuntimeSettings{}, ErrStatelessReadOnly
	}
	prev := s.state.Settings
	prevStandalone := s.state.StandaloneLoginEnabled

	if fields := in.input; fields != nil {
		if fields.IdleTimeoutMin == nil {
			in.IdleTimeoutMin = prev.IdleTimeoutMin
		}
		if fields.DisconnectGraceSec == nil {
			in.DisconnectGraceSec = prev.DisconnectGraceSec
		}
		if fields.AllowPrivateURLs == nil {
			in.AllowPrivateURLs = prev.AllowPrivateURLs
		}
		if fields.AllowNotifications == nil {
			in.AllowNotifications = prev.AllowNotifications
		}
		if fields.StandaloneLoginEnabled == nil {
			in.StandaloneLoginEnabled = prev.StandaloneLoginEnabled
		}
		if fields.ImmersiveShellDisabled == nil && strings.TrimSpace(in.DefaultUIMode) == "" {
			in.ImmersiveShellDisabled = prev.ImmersiveShellDisabled
		}
		if fields.HideSelkiesSidebar == nil {
			in.HideSelkiesSidebar = prev.HideSelkiesSidebar
		}
		if fields.MobileAutoAdapt == nil {
			in.MobileAutoAdapt = prev.MobileAutoAdapt
		}
		if in.Updates.Configured && len(fields.Updates) > 0 {
			// Overlay an explicit partial update without resetting sibling options.
			type rawUpdates UpdateSettings
			merged := rawUpdates(prev.Updates)
			if err := json.Unmarshal(fields.Updates, &merged); err != nil {
				return RuntimeSettings{}, err
			}
			in.Updates = UpdateSettings(merged)
			in.Updates.Configured = true
		}
	}
	if in.AllowedProbeProxies == nil {
		in.AllowedProbeProxies = prev.AllowedProbeProxies
	}

	if in.MaxActiveBrowsers == 0 {
		if prev.MaxActiveBrowsers >= MinMaxActiveBrowsers && prev.MaxActiveBrowsers <= MaxMaxActiveBrowsers {
			in.MaxActiveBrowsers = prev.MaxActiveBrowsers
		} else {
			in.MaxActiveBrowsers = DefaultMaxActiveBrowsers
		}
	}
	if strings.TrimSpace(in.DefaultUIMode) == "" {
		if in.ImmersiveShellDisabled {
			in.DefaultUIMode = UIModeStandard
		} else if prev.DefaultUIMode == UIModeImmersive || prev.DefaultUIMode == UIModeStandard {
			in.DefaultUIMode = prev.DefaultUIMode
		} else {
			in.DefaultUIMode = UIModeImmersive
		}
	}
	if !in.hideSelkiesSidebarSet {
		if in.HideSelkiesSidebar {
			in.hideSelkiesSidebarSet = true
		} else if prev.hideSelkiesSidebarSet {
			in.HideSelkiesSidebar = prev.HideSelkiesSidebar
			in.hideSelkiesSidebarSet = true
		} else {
			in.HideSelkiesSidebar = true
			in.hideSelkiesSidebarSet = true
		}
	}
	if strings.TrimSpace(in.ImmersiveMethod) == "" {
		in.ImmersiveMethod = NormalizeImmersiveMethod(prev.ImmersiveMethod)
	}
	if strings.TrimSpace(in.NewTabMediaPolicy) == "" {
		in.NewTabMediaPolicy = NormalizeNewTabMediaPolicy(prev.NewTabMediaPolicy)
	}
	if strings.TrimSpace(in.ScrollbarStyle) == "" {
		in.ScrollbarStyle = NormalizeScrollbarStyle(prev.ScrollbarStyle)
	}
	if strings.TrimSpace(in.FontFallback) == "" {
		in.FontFallback = NormalizeFontFallback(prev.FontFallback)
	}
	if !in.fontLatinFallbackSet {
		if strings.TrimSpace(in.FontLatinFallback) != "" {
			in.fontLatinFallbackSet = true
		} else {
			in.FontLatinFallback = NormalizeFontLatinFallback(prev.FontLatinFallback)
			in.fontLatinFallbackSet = true
		}
	}
	if !in.fontMonoFallbackSet {
		if strings.TrimSpace(in.FontMonoFallback) != "" {
			in.fontMonoFallbackSet = true
		} else {
			in.FontMonoFallback = NormalizeFontMonoFallback(prev.FontMonoFallback)
			in.fontMonoFallbackSet = true
		}
	}
	if !in.mobileAutoAdaptSet {
		if in.MobileAutoAdapt {
			in.mobileAutoAdaptSet = true
		} else if prev.mobileAutoAdaptSet {
			in.MobileAutoAdapt = prev.MobileAutoAdapt
			in.mobileAutoAdaptSet = true
		} else {
			in.MobileAutoAdapt = true
			in.mobileAutoAdaptSet = true
		}
	}
	if !in.singleTabModeSet {
		if in.SingleTabMode {
			in.singleTabModeSet = true
		} else if prev.singleTabModeSet {
			in.SingleTabMode = prev.SingleTabMode
			in.singleTabModeSet = true
		} else {
			in.singleTabModeSet = true
		}
	}
	if strings.TrimSpace(in.UILang) == "" {
		in.UILang = NormalizeUILang(prev.UILang)
	}
	if !in.uiRadiusSet {
		if in.UIRadius != 0 && in.UIRadius != DefaultUIRadius {
			in.uiRadiusSet = true
		} else if prev.uiRadiusSet {
			in.UIRadius = prev.UIRadius
			in.uiRadiusSet = true
		} else {
			in.UIRadius = DefaultUIRadius
			in.uiRadiusSet = true
		}
	}
	if in.Stream == (StreamSettings{}) {
		if prev.Stream.Framerate > 0 {
			in.Stream = prev.Stream
		} else {
			in.Stream = DefaultStreamSettings()
		}
	}
	if !in.ChromeSync.Configured && in.ChromeSync == (ChromeSyncSettings{}) {
		if prev.ChromeSync.Configured {
			in.ChromeSync = prev.ChromeSync
		} else {
			in.ChromeSync = DefaultChromeSyncSettings()
		}
	}
	if !in.ChromeExtensions.Configured && len(in.ChromeExtensions.Items) == 0 {
		if prev.ChromeExtensions.Configured || len(prev.ChromeExtensions.Items) > 0 {
			in.ChromeExtensions = prev.ChromeExtensions.Clone()
		} else {
			in.ChromeExtensions = DefaultChromeExtensionsSettings()
		}
	}
	if !in.Updates.Configured && in.Updates == (UpdateSettings{}) {
		if prev.Updates.Configured || prev.Updates != (UpdateSettings{}) {
			in.Updates = NormalizeUpdateSettings(prev.Updates)
		} else {
			in.Updates = DefaultUpdateSettings()
		}
	}

	clean, err := ValidateRuntimeSettings(in)
	if err != nil {
		return RuntimeSettings{}, err
	}

	prevMethod := NormalizeImmersiveMethod(prev.ImmersiveMethod)
	if prev.Stream.Revision <= 0 {
		clean.Stream.Revision = 1
	} else if !streamConfigEqual(prev.Stream, clean.Stream) || prev.HideSelkiesSidebar != clean.HideSelkiesSidebar || prevMethod != clean.ImmersiveMethod {
		clean.Stream.Revision = prev.Stream.Revision + 1
	} else {
		clean.Stream.Revision = prev.Stream.Revision
	}

	prevFallback := NormalizeFontFallback(prev.FontFallback)
	prevLatinFallback := NormalizeFontLatinFallback(prev.FontLatinFallback)
	prevMonoFallback := NormalizeFontMonoFallback(prev.FontMonoFallback)
	if prev.FontRevision < 0 {
		clean.FontRevision = 0
	} else {
		clean.FontRevision = prev.FontRevision
	}
	if prevFallback != clean.FontFallback || prevLatinFallback != clean.FontLatinFallback || prevMonoFallback != clean.FontMonoFallback {
		clean.FontRevision++
	}

	prevGlobalMode := s.resolveEffectivePolicyLocked(StandaloneNamespace).DefaultUIMode
	s.state.Settings = clean
	s.state.StandaloneLoginEnabled = clean.StandaloneLoginEnabled
	nextGlobalMode := s.resolveEffectivePolicyLocked(StandaloneNamespace).DefaultUIMode

	var prevWorkspaceModes map[string]string
	if prevGlobalMode != nextGlobalMode && s.state.Workspaces != nil {
		for k, rec := range s.state.Workspaces {
			ns := strings.ToLower(strings.TrimSpace(rec.Namespace))
			inherits := ns == "" || ns == StandaloneNamespace
			if !inherits {
				if s.state.AppPolicies == nil {
					inherits = true
				} else if pol, ok := s.state.AppPolicies[ns]; !ok || pol.DefaultUIMode == nil {
					inherits = true
				}
			}
			if inherits && rec.UIMode != nextGlobalMode {
				if prevWorkspaceModes == nil {
					prevWorkspaceModes = make(map[string]string)
				}
				prevWorkspaceModes[k] = rec.UIMode
				rec.UIMode = nextGlobalMode
				s.state.Workspaces[k] = rec
			}
		}
	}

	idleLabel := fmt.Sprintf("%dm", clean.IdleTimeoutMin)
	if clean.IdleTimeoutMin == 0 {
		idleLabel = "已关闭(常驻)"
	}
	sidebarLabel := "显示"
	if clean.HideSelkiesSidebar {
		sidebarLabel = "隐藏"
	}
	notifLabel := "关闭"
	if clean.AllowNotifications {
		notifLabel = "允许"
	}
	singleTabLabel := "关"
	if clean.SingleTabMode {
		singleTabLabel = "开"
	}
	syncAuditSuffix := ""
	if prev.ChromeSync != clean.ChromeSync {
		syncAuditSuffix = ", " + formatChromeSyncAuditSummary(clean.ChromeSync)
	}
	if prev.Updates != clean.Updates {
		syncAuditSuffix += ", " + formatUpdatesAuditSummary(clean.Updates)
	}
	latinFontLabel := clean.FontLatinFallback
	if latinFontLabel == "" {
		latinFontLabel = "跟随中文"
	}
	monoFontLabel := clean.FontMonoFallback
	if monoFontLabel == "" {
		monoFontLabel = "自动"
	}
	extAuditSummary := formatChromeExtensionsAuditSummary(clean.ChromeExtensions)
	if err := s.saveWithAuditLocked(
		"SETTINGS_UPDATE",
		AuditCategoryControl,
		"管理员 Web 会话",
		ip,
		fmt.Sprintf(
			"热更新运行配置: 语言=%s, 圆角=%dpx, 闲置休眠=%s, 断线宽限=%ds, 保活上限=%dm, 并发上限=%d, 默认界面=%s, 隐栏=%s, 新页签媒体=%s, 滚动条=%s, 中文兜底=%s, 西文兜底=%s, 等宽兜底=%s, 移动适配=%v, 允许内网=%v, 通知=%s, 单页签=%s, 独立登录=%v, 纯净宿主壳=%v, 侧边栏=%s, 探针并发=%d, 代理白名单=%d项, 画质=%s(%dfps/CRF%d), %s%s",
			clean.UILang,
			clean.UIRadius,
			idleLabel,
			clean.DisconnectGraceSec,
			clean.KeepAliveMaxMin,
			clean.MaxActiveBrowsers,
			clean.DefaultUIMode,
			clean.ImmersiveMethod,
			clean.NewTabMediaPolicy,
			clean.ScrollbarStyle,
			clean.FontFallback,
			latinFontLabel,
			monoFontLabel,
			clean.MobileAutoAdapt,
			clean.AllowPrivateURLs,
			notifLabel,
			singleTabLabel,
			clean.StandaloneLoginEnabled,
			!clean.ImmersiveShellDisabled,
			sidebarLabel,
			clean.ProbeMaxConcurrency,
			len(clean.AllowedProbeProxies),
			streamPresetLabel(clean.Stream.Preset),
			clean.Stream.Framerate,
			clean.Stream.VideoCRF,
			extAuditSummary,
			syncAuditSuffix,
		),
	); err != nil {
		s.state.Settings = prev
		s.state.StandaloneLoginEnabled = prevStandalone
		for k, oldMode := range prevWorkspaceModes {
			if rec, ok := s.state.Workspaces[k]; ok {
				rec.UIMode = oldMode
				s.state.Workspaces[k] = rec
			}
		}
		return RuntimeSettings{}, err
	}
	return s.settingsLocked(), nil
}

// UpdateUpdateSettings validates and atomically persists ONLY the Updates policy block
// without overwriting other RuntimeSettings fields.
func (s *Store) UpdateUpdateSettings(in UpdateSettings, ip string) (UpdateSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.opts.Stateless {
		return UpdateSettings{}, ErrStatelessReadOnly
	}
	in.Configured = true
	clean, err := ValidateUpdateSettings(in)
	if err != nil {
		return UpdateSettings{}, err
	}
	prev := s.state.Settings.Updates
	s.state.Settings.Updates = clean
	if err := s.saveWithAuditLocked(
		"SETTINGS_UPDATE",
		AuditCategoryControl,
		"管理员 Web 会话",
		ip,
		fmt.Sprintf("更新自动更新策略: %s", formatUpdatesAuditSummary(clean)),
	); err != nil {
		s.state.Settings.Updates = prev
		return UpdateSettings{}, err
	}
	return clean, nil
}

// BumpFontRevision atomically increments FontRevision (and resets FontFallback to fallbackReset
// if current FontFallback is not contained in allowedFallbacks when len(allowedFallbacks) > 0),
// records an optional audit event, and persists state.json.
func (s *Store) BumpFontRevision(fallbackReset string, allowedFallbacks []string, auditAction, ip, auditDetail string) (RuntimeSettings, error) {
	return s.BumpFontRevisionWithAllFallbacks(fallbackReset, allowedFallbacks, nil, nil, auditAction, ip, auditDetail)
}

// BumpFontRevisionWithFallbacks atomically increments FontRevision, resets FontFallback to fallbackReset
// if removed from allowedFallbacks, and resets FontLatinFallback to "" (follow CJK fallback) if removed
// from allowedLatinFallbacks, then records an optional audit event and persists state.json.
func (s *Store) BumpFontRevisionWithFallbacks(fallbackReset string, allowedFallbacks, allowedLatinFallbacks []string, auditAction, ip, auditDetail string) (RuntimeSettings, error) {
	return s.BumpFontRevisionWithAllFallbacks(fallbackReset, allowedFallbacks, allowedLatinFallbacks, nil, auditAction, ip, auditDetail)
}

// BumpFontRevisionWithAllFallbacks atomically increments FontRevision and auto-resets FontFallback,
// FontLatinFallback, and FontMonoFallback if their selected custom family was removed.
func (s *Store) BumpFontRevisionWithAllFallbacks(fallbackReset string, allowedFallbacks, allowedLatinFallbacks, allowedMonoFallbacks []string, auditAction, ip, auditDetail string) (RuntimeSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.opts.Stateless {
		return RuntimeSettings{}, ErrStatelessReadOnly
	}
	prev := s.state.Settings
	if s.state.Settings.FontRevision < 0 {
		s.state.Settings.FontRevision = 0
	}
	s.state.Settings.FontRevision++
	s.state.Settings.FontFallback = NormalizeFontFallback(s.state.Settings.FontFallback)
	s.state.Settings.FontLatinFallback = NormalizeFontLatinFallback(s.state.Settings.FontLatinFallback)
	s.state.Settings.fontLatinFallbackSet = true
	s.state.Settings.FontMonoFallback = NormalizeFontMonoFallback(s.state.Settings.FontMonoFallback)
	s.state.Settings.fontMonoFallbackSet = true

	if len(allowedFallbacks) > 0 {
		curLower := strings.ToLower(s.state.Settings.FontFallback)
		found := false
		for _, f := range allowedFallbacks {
			if strings.ToLower(strings.TrimSpace(f)) == curLower {
				found = true
				break
			}
		}
		if !found {
			s.state.Settings.FontFallback = NormalizeFontFallback(fallbackReset)
		}
	}

	if len(allowedLatinFallbacks) > 0 && s.state.Settings.FontLatinFallback != "" {
		curLower := strings.ToLower(s.state.Settings.FontLatinFallback)
		found := false
		for _, f := range allowedLatinFallbacks {
			candLower := strings.ToLower(strings.TrimSpace(f))
			if candLower == curLower || (candLower == "inter" && curLower == "inter variable") || (candLower == "inter variable" && curLower == "inter") {
				found = true
				break
			}
		}
		if !found {
			s.state.Settings.FontLatinFallback = DefaultFontLatinFallback
		}
	}

	if len(allowedMonoFallbacks) > 0 && s.state.Settings.FontMonoFallback != "" {
		curLower := strings.ToLower(s.state.Settings.FontMonoFallback)
		found := false
		for _, f := range allowedMonoFallbacks {
			candLower := strings.ToLower(strings.TrimSpace(f))
			if candLower == curLower || (candLower == "jetbrains mono" && curLower == "jetbrainsmono") || (candLower == "jetbrainsmono" && curLower == "jetbrains mono") {
				found = true
				break
			}
		}
		if !found {
			s.state.Settings.FontMonoFallback = DefaultFontMonoFallback
		}
	}

	if err := s.saveWithAuditLocked(auditAction, AuditCategoryControl, "管理员 Web 会话", ip, auditDetail); err != nil {
		s.state.Settings = prev
		return RuntimeSettings{}, err
	}
	return s.settingsLocked(), nil
}

// AddAllowedProbeProxy appends entry to allowedProbeProxies if valid and not already present (used by OD-3 one-click allowlist).
func (s *Store) AddAllowedProbeProxy(entry, ip string) (RuntimeSettings, error) {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return RuntimeSettings{}, errors.New("proxy allowlist entry must not be empty")
	}
	if err := cdp.ValidateProbeProxyAllowlist([]string{entry}); err != nil {
		return RuntimeSettings{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.settingsLocked()
	for _, existing := range cur.AllowedProbeProxies {
		if strings.EqualFold(existing, entry) {
			return cur, nil
		}
	}
	cur.AllowedProbeProxies = append(cur.AllowedProbeProxies, entry)
	return s.updateSettingsLocked(cur, ip)
}

// RecordAudit appends an audit event to the 500-item ring buffer (marking dirty for lazy flush, or persisting immediately for security events).
func (s *Store) RecordAudit(action, category, actor, ip, detail string, immediateFlush bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.appendAuditLocked(action, category, actor, ip, detail)
	s.dirty = true
	if immediateFlush && !s.opts.Stateless {
		_ = s.saveLocked()
	}
}

// saveWithAuditLocked commits a mutation and its optional success event together.
// appendAuditLocked never overwrites live entries, so the old slice also restores
// the oldest entry when an insertion would have evicted it from a full ring.
func (s *Store) saveWithAuditLocked(action, category, actor, ip, detail string) error {
	previous, seq := s.state.Audit, s.auditSeq
	if strings.TrimSpace(action) != "" {
		s.appendAuditLocked(action, category, actor, ip, detail)
	}
	if err := s.saveLocked(); err != nil {
		s.state.Audit, s.auditSeq = previous, seq
		return err
	}
	return nil
}

func (s *Store) appendAuditLocked(action, category, actor, ip, detail string) {
	s.auditSeq++
	now := s.opts.Now().Unix()
	if category == "" {
		category = AuditCategoryControl
	}
	if actor == "" {
		actor = "系统"
	}
	if ip == "" {
		ip = "-"
	}
	entry := AuditEntry{
		ID:        fmt.Sprintf("aud_%d_%d", now, s.auditSeq),
		Timestamp: now,
		Action:    action,
		Category:  category,
		Actor:     actor,
		IP:        ip,
		Detail:    detail,
	}
	s.state.Audit = append(s.state.Audit, entry)
	if len(s.state.Audit) > MaxAuditEntries {
		excess := len(s.state.Audit) - MaxAuditEntries
		s.state.Audit = append([]AuditEntry(nil), s.state.Audit[excess:]...)
	}
}

// ListAudit returns audit entries ordered newest-first, filtered by category ("all", "reveal", "auth", "control") and capped to limit.
func (s *Store) ListAudit(category string, limit int) []AuditEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	cat := strings.ToLower(strings.TrimSpace(category))
	if cat == "" {
		cat = AuditCategoryAll
	}
	if limit <= 0 || limit > MaxAuditEntries {
		limit = MaxAuditEntries
	}

	out := make([]AuditEntry, 0, minInt(limit, len(s.state.Audit)))
	for i := len(s.state.Audit) - 1; i >= 0 && len(out) < limit; i-- {
		item := s.state.Audit[i]
		if cat != AuditCategoryAll && !strings.EqualFold(item.Category, cat) {
			continue
		}
		out = append(out, item)
	}
	return out
}

func (s *Store) findKeyIndexLocked(id string) int {
	for i := range s.state.Keys {
		if s.state.Keys[i].ID == id {
			return i
		}
	}
	return -1
}

func (s *Store) toKeyViewLocked(rec APIKeyRecord, nowUnix int64) APIKeyView {
	sealState := "ok"
	secretLen := DefaultAPIKeySecretLength
	if plain, err := s.sealer.UnsealAPIKey(rec.SealedSecret, rec.ID); err != nil {
		sealState = "unreadable"
	} else if len(plain) > 0 {
		secretLen = len(plain)
	}
	var expiresAt *int64
	if rec.ExpiresAt != nil {
		exp := *rec.ExpiresAt
		expiresAt = &exp
	}
	expired := expiresAt != nil && nowUnix >= *expiresAt
	effNS := EffectiveKeyNamespace(rec.ID, rec.Namespace)
	hasCustom := false
	var policySummary []string
	if s.state.AppPolicies != nil {
		if pol, ok := s.state.AppPolicies[effNS]; ok && !pol.IsEmpty() {
			hasCustom = true
			policySummary = SummarizeAppPolicy(pol)
		}
	}
	return APIKeyView{
		ID:                 rec.ID,
		Name:               rec.Name,
		Caller:             rec.Caller,
		Namespace:          rec.Namespace,
		EffectiveNamespace: effNS,
		Prefix:             rec.Prefix,
		Suffix:             rec.Suffix,
		Masked:             maskPrefixSuffix(rec.Prefix, rec.Suffix),
		SecretLength:       secretLen,
		SealState:          sealState,
		Scopes:             effectiveKeyScopes(rec.Scopes),
		Enabled:            rec.Enabled,
		Expired:            expired,
		HasCustomPolicy:    hasCustom,
		PolicySummary:      policySummary,
		CreatedAt:          rec.CreatedAt,
		ExpiresAt:          expiresAt,
		LastUsedAt:         rec.LastUsedAt,
		LastUsedIP:         rec.LastUsedIP,
		UseCount:           rec.UseCount,
	}
}

func effectiveKeyScopes(raw []string) []string {
	if len(raw) == 0 {
		return append([]string(nil), AllScopes...)
	}
	return append([]string(nil), raw...)
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func extractPrefixSuffix(secret string) (string, string) {
	if len(secret) <= 12 {
		if len(secret) <= 4 {
			return secret, ""
		}
		return secret[:2], secret[len(secret)-2:]
	}
	return secret[:8], secret[len(secret)-4:]
}

func maskPrefixSuffix(prefix, suffix string) string {
	if suffix == "" {
		return prefix + "••••••••"
	}
	return prefix + "••••••••" + suffix
}

func shortScopes(scopes []string) []string {
	out := make([]string, 0, len(scopes))
	for _, sc := range scopes {
		out = append(out, strings.TrimPrefix(sc, "browser:"))
	}
	return out
}

func containsScope(scopes []string, want string) bool {
	for _, sc := range scopes {
		if sc == want {
			return true
		}
	}
	return false
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
