package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"ange-chrome/internal/cdp"
)

const ChromeManagedPolicyFileName = "ange-chrome.json"

var keyScopedNamespacePattern = regexp.MustCompile(`^key_[a-z0-9_.-]{1,56}$`)

// AppPolicy defines optional per-namespace (per-API-key) overrides for runtime policies.
// Any nil field inherits the global RuntimeSettings baseline; non-nil fields override it for this namespace.
type AppPolicy struct {
	ChromeSync                *ChromeSyncSettings `json:"chromeSync,omitempty"`
	EnabledExtensionIDs       *[]string           `json:"enabledExtensionIds,omitempty"`
	DefaultUIMode             *string             `json:"defaultUiMode,omitempty"`
	ImmersiveMethod           *string             `json:"immersiveMethod,omitempty"`
	ScrollbarStyle            *string             `json:"scrollbarStyle,omitempty"`
	NewTabMediaPolicy         *string             `json:"newTabMediaPolicy,omitempty"`
	AllowClientUIModeOverride *bool               `json:"allowClientUiModeOverride,omitempty"`
	HideSelkiesSidebar        *bool               `json:"hideSelkiesSidebar,omitempty"`
	MobileAutoAdapt           *bool               `json:"mobileAutoAdapt,omitempty"`
	AllowPrivateURLs          *bool               `json:"allowPrivateUrls,omitempty"`
	AllowNotifications        *bool               `json:"allowNotifications,omitempty"`
	SingleTabMode             *bool               `json:"singleTabMode,omitempty"`
	AllowedProbeProxies       *[]string           `json:"allowedProbeProxies,omitempty"`
	FrameAncestors            *[]string           `json:"frameAncestors,omitempty"`
	IdleTimeoutMin            *int                `json:"idleTimeoutMin,omitempty"`
	KeepAliveMaxMin           *int                `json:"keepAliveMaxMin,omitempty"`
}

// IsEmpty reports whether every override field in AppPolicy is nil (100% inheriting global defaults).
func (p AppPolicy) IsEmpty() bool {
	return p.ChromeSync == nil &&
		p.EnabledExtensionIDs == nil &&
		p.DefaultUIMode == nil &&
		p.ImmersiveMethod == nil &&
		p.ScrollbarStyle == nil &&
		p.NewTabMediaPolicy == nil &&
		p.AllowClientUIModeOverride == nil &&
		p.HideSelkiesSidebar == nil &&
		p.MobileAutoAdapt == nil &&
		p.AllowPrivateURLs == nil &&
		p.AllowNotifications == nil &&
		p.SingleTabMode == nil &&
		p.AllowedProbeProxies == nil &&
		p.FrameAncestors == nil &&
		p.IdleTimeoutMin == nil &&
		p.KeepAliveMaxMin == nil
}

// Clone returns a deep copy of AppPolicy so callers cannot mutate internal Store state.
func (p AppPolicy) Clone() AppPolicy {
	var out AppPolicy
	if p.ChromeSync != nil {
		cs := *p.ChromeSync
		out.ChromeSync = &cs
	}
	if p.EnabledExtensionIDs != nil {
		cp := make([]string, len(*p.EnabledExtensionIDs))
		copy(cp, *p.EnabledExtensionIDs)
		out.EnabledExtensionIDs = &cp
	}
	if p.DefaultUIMode != nil {
		v := *p.DefaultUIMode
		out.DefaultUIMode = &v
	}
	if p.ImmersiveMethod != nil {
		v := *p.ImmersiveMethod
		out.ImmersiveMethod = &v
	}
	if p.ScrollbarStyle != nil {
		v := *p.ScrollbarStyle
		out.ScrollbarStyle = &v
	}
	if p.NewTabMediaPolicy != nil {
		v := *p.NewTabMediaPolicy
		out.NewTabMediaPolicy = &v
	}
	if p.AllowClientUIModeOverride != nil {
		v := *p.AllowClientUIModeOverride
		out.AllowClientUIModeOverride = &v
	}
	if p.HideSelkiesSidebar != nil {
		v := *p.HideSelkiesSidebar
		out.HideSelkiesSidebar = &v
	}
	if p.MobileAutoAdapt != nil {
		v := *p.MobileAutoAdapt
		out.MobileAutoAdapt = &v
	}
	if p.AllowPrivateURLs != nil {
		v := *p.AllowPrivateURLs
		out.AllowPrivateURLs = &v
	}
	if p.AllowNotifications != nil {
		v := *p.AllowNotifications
		out.AllowNotifications = &v
	}
	if p.SingleTabMode != nil {
		v := *p.SingleTabMode
		out.SingleTabMode = &v
	}
	if p.AllowedProbeProxies != nil {
		cp := make([]string, len(*p.AllowedProbeProxies))
		copy(cp, *p.AllowedProbeProxies)
		out.AllowedProbeProxies = &cp
	}
	if p.FrameAncestors != nil {
		cp := make([]string, len(*p.FrameAncestors))
		copy(cp, *p.FrameAncestors)
		out.FrameAncestors = &cp
	}
	if p.IdleTimeoutMin != nil {
		v := *p.IdleTimeoutMin
		out.IdleTimeoutMin = &v
	}
	if p.KeepAliveMaxMin != nil {
		v := *p.KeepAliveMaxMin
		out.KeepAliveMaxMin = &v
	}
	return out
}

// EffectiveAppPolicy represents the resolved runtime policies after merging AppPolicy overrides onto global RuntimeSettings.
type EffectiveAppPolicy struct {
	Namespace                 string                   `json:"namespace"`
	HasCustomPolicy           bool                     `json:"hasCustomPolicy"`
	ChromeSync                ChromeSyncSettings       `json:"chromeSync"`
	ChromeExtensions          ChromeExtensionsSettings `json:"chromeExtensions"`
	DefaultUIMode             string                   `json:"defaultUiMode"`
	ImmersiveMethod           string                   `json:"immersiveMethod"`
	ScrollbarStyle            string                   `json:"scrollbarStyle"`
	FontFallback              string                   `json:"fontFallback"`
	NewTabMediaPolicy         string                   `json:"newTabMediaPolicy"`
	AllowClientUIModeOverride bool                     `json:"allowClientUiModeOverride"`
	HideSelkiesSidebar        bool                     `json:"hideSelkiesSidebar"`
	MobileAutoAdapt           bool                     `json:"mobileAutoAdapt"`
	AllowPrivateURLs          bool                     `json:"allowPrivateUrls"`
	AllowNotifications        bool                     `json:"allowNotifications"`
	SingleTabMode             bool                     `json:"singleTabMode"`
	AllowedProbeProxies       []string                 `json:"allowedProbeProxies"`
	FrameAncestors            []string                 `json:"frameAncestors"`
	IdleTimeoutMin            int                      `json:"idleTimeoutMin"`
	KeepAliveMaxMin           int                      `json:"keepAliveMaxMin"`
	PolicyRevision            int64                    `json:"policyRevision"`
}

// PolicyDirName deterministically maps a namespace to a safe subdirectory name under /chrome-policy.
// "standalone" (or empty) maps to "standalone"; all other namespaces map to "ns-" + sha256(ns)[:12] (lowercase hex).
func PolicyDirName(namespace string) string {
	ns := strings.ToLower(strings.TrimSpace(namespace))
	if ns == "" || ns == StandaloneNamespace {
		return StandaloneNamespace
	}
	sum := sha256.Sum256([]byte(ns))
	return "ns-" + hex.EncodeToString(sum[:6])
}

// ValidatePolicyNamespace validates a runtime policy target namespace (either an explicit app namespace
// like "ange-panel" or an auto-isolated key namespace like "key_k_..."). "standalone" and empty are rejected.
func ValidatePolicyNamespace(raw string) (string, error) {
	ns := strings.ToLower(strings.TrimSpace(raw))
	if ns == "" {
		return "", fmt.Errorf("%w: namespace must not be empty", ErrInvalidNamespace)
	}
	if ns == StandaloneNamespace {
		return "", fmt.Errorf("%w: namespace %q uses global RuntimeSettings directly", ErrInvalidNamespace, StandaloneNamespace)
	}
	if strings.Contains(ns, "/") || strings.Contains(ns, "..") {
		return "", fmt.Errorf("%w: invalid namespace %q", ErrInvalidNamespace, raw)
	}
	if namespacePattern.MatchString(ns) || keyScopedNamespacePattern.MatchString(ns) {
		return ns, nil
	}
	return "", fmt.Errorf("%w: %q does not match allowed namespace format", ErrInvalidNamespace, raw)
}

// ValidateAppPolicy validates all non-nil override fields in AppPolicy and normalizes slice/mode values.
func ValidateAppPolicy(in AppPolicy) (AppPolicy, error) {
	var out AppPolicy

	if in.ChromeSync != nil {
		cs := *in.ChromeSync
		cs.Configured = true
		if !cs.AllowSignin {
			cs.SyncEnabled = false
		}
		out.ChromeSync = &cs
	}

	if in.EnabledExtensionIDs != nil {
		cleaned := make([]string, 0, len(*in.EnabledExtensionIDs))
		seen := make(map[string]bool, len(*in.EnabledExtensionIDs))
		for _, raw := range *in.EnabledExtensionIDs {
			trimmed := strings.ToLower(strings.TrimSpace(raw))
			if !IsValidChromeExtensionID(trimmed) {
				parsedID, _, ok := ParseChromeExtensionInput(raw)
				if !ok {
					return AppPolicy{}, fmt.Errorf("%w: %q", ErrInvalidChromeExtensionID, raw)
				}
				trimmed = parsedID
			}
			if seen[trimmed] {
				continue
			}
			if len(cleaned) >= MaxCommonChromeExtensions {
				return AppPolicy{}, ErrTooManyChromeExtensions
			}
			seen[trimmed] = true
			cleaned = append(cleaned, trimmed)
		}
		out.EnabledExtensionIDs = &cleaned
	}

	if in.DefaultUIMode != nil {
		rawMode := strings.ToLower(strings.TrimSpace(*in.DefaultUIMode))
		if rawMode != UIModeStandard && rawMode != UIModeImmersive {
			return AppPolicy{}, ErrInvalidUIMode
		}
		out.DefaultUIMode = &rawMode
	}

	if in.ImmersiveMethod != nil {
		cleanMethod, err := ValidateImmersiveMethod(*in.ImmersiveMethod)
		if err != nil {
			return AppPolicy{}, err
		}
		out.ImmersiveMethod = &cleanMethod
	}

	if in.ScrollbarStyle != nil {
		cleanScrollbar, err := ValidateScrollbarStyle(*in.ScrollbarStyle)
		if err != nil {
			return AppPolicy{}, err
		}
		out.ScrollbarStyle = &cleanScrollbar
	}

	if in.NewTabMediaPolicy != nil {
		cleanMedia, err := ValidateNewTabMediaPolicy(*in.NewTabMediaPolicy)
		if err != nil {
			return AppPolicy{}, err
		}
		out.NewTabMediaPolicy = &cleanMedia
	}

	if in.AllowClientUIModeOverride != nil {
		v := *in.AllowClientUIModeOverride
		out.AllowClientUIModeOverride = &v
	}

	if in.HideSelkiesSidebar != nil {
		v := *in.HideSelkiesSidebar
		out.HideSelkiesSidebar = &v
	}

	if in.MobileAutoAdapt != nil {
		v := *in.MobileAutoAdapt
		out.MobileAutoAdapt = &v
	}

	if in.AllowPrivateURLs != nil {
		v := *in.AllowPrivateURLs
		out.AllowPrivateURLs = &v
	}

	if in.AllowNotifications != nil {
		v := *in.AllowNotifications
		out.AllowNotifications = &v
	}
	if in.SingleTabMode != nil {
		v := *in.SingleTabMode
		out.SingleTabMode = &v
	}

	if in.AllowedProbeProxies != nil {
		cleaned := make([]string, 0, len(*in.AllowedProbeProxies))
		seen := make(map[string]bool, len(*in.AllowedProbeProxies))
		for _, p := range *in.AllowedProbeProxies {
			trimmed := strings.TrimSpace(p)
			if trimmed == "" || seen[trimmed] {
				continue
			}
			seen[trimmed] = true
			cleaned = append(cleaned, trimmed)
		}
		if err := cdp.ValidateProbeProxyAllowlist(cleaned); err != nil {
			return AppPolicy{}, fmt.Errorf("invalid allowedProbeProxies: %w", err)
		}
		out.AllowedProbeProxies = &cleaned
	}

	if in.FrameAncestors != nil {
		cleaned, err := ValidateFrameAncestorsList(*in.FrameAncestors)
		if err != nil {
			return AppPolicy{}, fmt.Errorf("invalid frameAncestors: %w", err)
		}
		out.FrameAncestors = &cleaned
	}

	if in.IdleTimeoutMin != nil {
		v := *in.IdleTimeoutMin
		if v < 0 || v > 1440 {
			return AppPolicy{}, errors.New("idleTimeoutMin must be between 0 and 1440 (0 disables auto-sleep)")
		}
		out.IdleTimeoutMin = &v
	}

	if in.KeepAliveMaxMin != nil {
		v := *in.KeepAliveMaxMin
		if v < 1 || v > 1440 {
			return AppPolicy{}, errors.New("keepAliveMaxMin must be between 1 and 1440")
		}
		out.KeepAliveMaxMin = &v
	}

	return out, nil
}

// SummarizeAppPolicy generates compact human-readable Chinese badges summarizing non-nil overrides in p.
func SummarizeAppPolicy(p AppPolicy) []string {
	if p.IsEmpty() {
		return []string{}
	}
	summary := make([]string, 0, 6)

	if p.ChromeSync != nil {
		cs := *p.ChromeSync
		switch {
		case !cs.AllowSignin:
			summary = append(summary, "Google登录:禁")
		case !cs.SyncEnabled:
			summary = append(summary, "Google同步:关闭")
		case cs.SyncExtensions && cs.SyncBookmarks && cs.SyncPasswords && cs.SyncHistory && cs.SyncTabs && cs.SyncAutofill && cs.SyncPreferences:
			summary = append(summary, "Google同步:全开")
		default:
			summary = append(summary, "Google同步:部分")
		}
	}

	if p.EnabledExtensionIDs != nil {
		if len(*p.EnabledExtensionIDs) == 0 {
			summary = append(summary, "插件:已停用")
		} else {
			summary = append(summary, fmt.Sprintf("插件:%d项", len(*p.EnabledExtensionIDs)))
		}
	}

	if p.DefaultUIMode != nil || p.AllowClientUIModeOverride != nil {
		locked := p.AllowClientUIModeOverride != nil && !*p.AllowClientUIModeOverride
		if p.DefaultUIMode != nil {
			modeLabel := "完整浏览器"
			if *p.DefaultUIMode == UIModeImmersive {
				modeLabel = "沉浸无栏"
			}
			if locked {
				summary = append(summary, "锁定"+modeLabel)
			} else {
				summary = append(summary, "界面:"+modeLabel)
			}
		} else if locked {
			summary = append(summary, "锁定界面模式")
		} else {
			summary = append(summary, "允许覆盖界面")
		}
	}

	if p.ImmersiveMethod != nil {
		switch NormalizeImmersiveMethod(*p.ImmersiveMethod) {
		case ImmersiveMethodKiosk:
			summary = append(summary, "隐栏:Kiosk")
		case ImmersiveMethodCrop:
			summary = append(summary, "隐栏:裁切")
		case ImmersiveMethodApp:
			summary = append(summary, "隐栏:应用窗口")
		default:
			summary = append(summary, "隐栏:全屏")
		}
	}

	if p.ScrollbarStyle != nil {
		if NormalizeScrollbarStyle(*p.ScrollbarStyle) == ScrollbarStyleClassic {
			summary = append(summary, "滚动条:经典")
		} else {
			summary = append(summary, "滚动条:悬浮")
		}
	}

	if p.NewTabMediaPolicy != nil {
		if NormalizeNewTabMediaPolicy(*p.NewTabMediaPolicy) == NewTabMediaPolicyAutoplay {
			summary = append(summary, "媒体:自动播")
		} else {
			summary = append(summary, "媒体:先暂停")
		}
	}

	if p.HideSelkiesSidebar != nil {
		if *p.HideSelkiesSidebar {
			summary = append(summary, "隐藏侧边栏")
		} else {
			summary = append(summary, "显示侧边栏")
		}
	}

	if p.MobileAutoAdapt != nil && !*p.MobileAutoAdapt {
		summary = append(summary, "移动适配:关")
	}

	if p.AllowPrivateURLs != nil {
		if *p.AllowPrivateURLs {
			summary = append(summary, "允许内网")
		} else {
			summary = append(summary, "禁止内网")
		}
	}

	if p.AllowNotifications != nil {
		if *p.AllowNotifications {
			summary = append(summary, "通知:允许")
		} else {
			summary = append(summary, "通知:禁用")
		}
	}

	if p.SingleTabMode != nil {
		if *p.SingleTabMode {
			summary = append(summary, "单页签:开")
		} else {
			summary = append(summary, "单页签:关")
		}
	}

	if p.AllowedProbeProxies != nil {
		if len(*p.AllowedProbeProxies) == 0 {
			summary = append(summary, "禁探针代理")
		} else {
			summary = append(summary, fmt.Sprintf("代理白名单:%d项", len(*p.AllowedProbeProxies)))
		}
	}

	if p.FrameAncestors != nil {
		if len(*p.FrameAncestors) == 0 {
			summary = append(summary, "嵌入:禁止")
		} else {
			summary = append(summary, fmt.Sprintf("嵌入源:%d项", len(*p.FrameAncestors)))
		}
	}

	if p.IdleTimeoutMin != nil {
		if *p.IdleTimeoutMin == 0 {
			summary = append(summary, "休眠:常驻")
		} else {
			summary = append(summary, fmt.Sprintf("休眠:%dm", *p.IdleTimeoutMin))
		}
	}

	if p.KeepAliveMaxMin != nil {
		summary = append(summary, fmt.Sprintf("保活:%dm", *p.KeepAliveMaxMin))
	}

	return summary
}

// WriteChromeManagedPolicyFile atomically writes Chrome's official Linux managed policy JSON (mode 0644, dir 0755)
// into targetDir/<filename> so Chrome's inotify watcher hot-reloads BrowserSignin / SyncDisabled / SyncTypesListDisabled within 1-2s.
func WriteChromeManagedPolicyFile(targetDir, filename string, cfg ChromeSyncSettings) error {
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
	_ = os.Chmod(dir, 0o755)

	policy := BuildChromeManagedPolicy(cfg)
	payload, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal chrome managed policy: %w", err)
	}
	payload = append(payload, '\n')

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := filepath.Join(dir, "."+filename+".tmp."+hex.EncodeToString(rnd[:]))
	finalPath := filepath.Join(dir, filename)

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

// GetAppPolicy returns the custom AppPolicy override for namespace if one exists.
func (s *Store) GetAppPolicy(namespace string) (AppPolicy, bool) {
	ns := strings.ToLower(strings.TrimSpace(namespace))
	if ns == "" || ns == StandaloneNamespace {
		return AppPolicy{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state.AppPolicies == nil {
		return AppPolicy{}, false
	}
	pol, ok := s.state.AppPolicies[ns]
	if !ok || pol.IsEmpty() {
		return AppPolicy{}, false
	}
	return pol.Clone(), true
}

func (s *Store) resolveEffectivePolicyLocked(namespace string) EffectiveAppPolicy {
	base := s.state.Settings
	defMode := UIModeStandard
	if base.DefaultUIMode == UIModeImmersive && !base.ImmersiveShellDisabled {
		defMode = UIModeImmersive
	} else if base.DefaultUIMode == UIModeImmersive && base.ImmersiveShellDisabled {
		defMode = UIModeStandard
	}
	baseMethod := NormalizeImmersiveMethod(base.ImmersiveMethod)
	baseScrollbar := NormalizeScrollbarStyle(base.ScrollbarStyle)
	baseFontFallback := NormalizeFontFallback(base.FontFallback)
	baseMediaPol := NormalizeNewTabMediaPolicy(base.NewTabMediaPolicy)
	proxies := make([]string, len(base.AllowedProbeProxies))
	copy(proxies, base.AllowedProbeProxies)

	ns := strings.ToLower(strings.TrimSpace(namespace))
	if ns == "" || ns == StandaloneNamespace {
		return EffectiveAppPolicy{
			Namespace:                 StandaloneNamespace,
			HasCustomPolicy:           false,
			ChromeSync:                base.ChromeSync,
			ChromeExtensions:          base.ChromeExtensions.Clone(),
			DefaultUIMode:             defMode,
			ImmersiveMethod:           baseMethod,
			ScrollbarStyle:            baseScrollbar,
			FontFallback:              baseFontFallback,
			NewTabMediaPolicy:         baseMediaPol,
			AllowClientUIModeOverride: true,
			HideSelkiesSidebar:        base.HideSelkiesSidebar,
			MobileAutoAdapt:           base.MobileAutoAdapt,
			AllowPrivateURLs:          base.AllowPrivateURLs,
			AllowNotifications:        base.AllowNotifications,
			SingleTabMode:             base.SingleTabMode,
			AllowedProbeProxies:       proxies,
			FrameAncestors:            []string{},
			IdleTimeoutMin:            base.IdleTimeoutMin,
			KeepAliveMaxMin:           base.KeepAliveMaxMin,
			PolicyRevision:            base.Stream.Revision,
		}
	}

	eff := EffectiveAppPolicy{
		Namespace:                 ns,
		HasCustomPolicy:           false,
		ChromeSync:                base.ChromeSync,
		ChromeExtensions:          base.ChromeExtensions.Clone(),
		DefaultUIMode:             defMode,
		ImmersiveMethod:           baseMethod,
		ScrollbarStyle:            baseScrollbar,
		FontFallback:              baseFontFallback,
		NewTabMediaPolicy:         baseMediaPol,
		AllowClientUIModeOverride: true,
		HideSelkiesSidebar:        base.HideSelkiesSidebar,
		MobileAutoAdapt:           base.MobileAutoAdapt,
		AllowPrivateURLs:          base.AllowPrivateURLs,
		AllowNotifications:        base.AllowNotifications,
		SingleTabMode:             base.SingleTabMode,
		AllowedProbeProxies:       proxies,
		FrameAncestors:            []string{},
		IdleTimeoutMin:            base.IdleTimeoutMin,
		KeepAliveMaxMin:           base.KeepAliveMaxMin,
		PolicyRevision:            base.Stream.Revision,
	}
	if s.state.PolicyRevisions != nil {
		eff.PolicyRevision += s.state.PolicyRevisions[ns]
	}

	if s.state.AppPolicies == nil {
		return eff
	}
	ov, ok := s.state.AppPolicies[ns]
	if !ok || ov.IsEmpty() {
		return eff
	}
	eff.HasCustomPolicy = true
	if ov.ChromeSync != nil {
		eff.ChromeSync = *ov.ChromeSync
		eff.ChromeSync.Configured = true
	}
	if ov.EnabledExtensionIDs != nil {
		allowSet := make(map[string]bool, len(*ov.EnabledExtensionIDs))
		for _, id := range *ov.EnabledExtensionIDs {
			if cleanID := strings.ToLower(strings.TrimSpace(id)); cleanID != "" {
				allowSet[cleanID] = true
			}
		}
		for i := range eff.ChromeExtensions.Items {
			itemID := strings.ToLower(strings.TrimSpace(eff.ChromeExtensions.Items[i].ID))
			eff.ChromeExtensions.Items[i].Enabled = eff.ChromeExtensions.Items[i].Enabled && allowSet[itemID]
		}
	}
	if ov.DefaultUIMode != nil {
		if *ov.DefaultUIMode == UIModeImmersive {
			eff.DefaultUIMode = UIModeImmersive
		} else {
			eff.DefaultUIMode = UIModeStandard
		}
	}
	if ov.ImmersiveMethod != nil {
		eff.ImmersiveMethod = NormalizeImmersiveMethod(*ov.ImmersiveMethod)
	}
	if ov.ScrollbarStyle != nil {
		eff.ScrollbarStyle = NormalizeScrollbarStyle(*ov.ScrollbarStyle)
	}
	if ov.NewTabMediaPolicy != nil {
		eff.NewTabMediaPolicy = NormalizeNewTabMediaPolicy(*ov.NewTabMediaPolicy)
	}
	if ov.AllowClientUIModeOverride != nil {
		eff.AllowClientUIModeOverride = *ov.AllowClientUIModeOverride
	}
	if ov.HideSelkiesSidebar != nil {
		eff.HideSelkiesSidebar = *ov.HideSelkiesSidebar
	}
	if ov.MobileAutoAdapt != nil {
		eff.MobileAutoAdapt = *ov.MobileAutoAdapt
	}
	if ov.AllowPrivateURLs != nil {
		eff.AllowPrivateURLs = *ov.AllowPrivateURLs
	}
	if ov.AllowNotifications != nil {
		eff.AllowNotifications = *ov.AllowNotifications
	}
	if ov.SingleTabMode != nil {
		eff.SingleTabMode = *ov.SingleTabMode
	}
	if ov.AllowedProbeProxies != nil {
		cp := make([]string, len(*ov.AllowedProbeProxies))
		copy(cp, *ov.AllowedProbeProxies)
		eff.AllowedProbeProxies = cp
	}
	if ov.FrameAncestors != nil {
		cp := make([]string, len(*ov.FrameAncestors))
		copy(cp, *ov.FrameAncestors)
		eff.FrameAncestors = cp
	}
	if ov.IdleTimeoutMin != nil {
		eff.IdleTimeoutMin = *ov.IdleTimeoutMin
	}
	if ov.KeepAliveMaxMin != nil {
		eff.KeepAliveMaxMin = *ov.KeepAliveMaxMin
	}
	return eff
}

// ResolveEffectivePolicy merges any custom AppPolicy for namespace onto the global RuntimeSettings baseline.
// For "standalone" or empty namespace, it returns the global RuntimeSettings baseline directly.
func (s *Store) ResolveEffectivePolicy(namespace string) EffectiveAppPolicy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.resolveEffectivePolicyLocked(namespace)
}

// ResolveUIModeForNamespace resolves the effective UI mode for a launch/open request under namespace,
// honoring AllowClientUIModeOverride (when false, client-supplied uiMode is ignored and locked to DefaultUIMode).
func (s *Store) ResolveUIModeForNamespace(namespace, requestedUIMode string) (string, error) {
	eff := s.ResolveEffectivePolicy(namespace)
	if !eff.AllowClientUIModeOverride {
		return eff.DefaultUIMode, nil
	}
	return NormalizeUIMode(requestedUIMode, eff.DefaultUIMode)
}

// UpdateAppPolicy validates, persists, and audits per-namespace AppPolicy overrides.
// Passing an empty AppPolicy (all fields nil) removes the custom entry so the namespace inherits global defaults.
func (s *Store) UpdateAppPolicy(namespace string, policy AppPolicy, actor, ip string) (AppPolicy, EffectiveAppPolicy, error) {
	ns, err := ValidatePolicyNamespace(namespace)
	if err != nil {
		return AppPolicy{}, EffectiveAppPolicy{}, err
	}
	clean, err := ValidateAppPolicy(policy)
	if err != nil {
		return AppPolicy{}, EffectiveAppPolicy{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.opts.Stateless {
		return AppPolicy{}, EffectiveAppPolicy{}, ErrStatelessReadOnly
	}
	if s.state.AppPolicies == nil {
		s.state.AppPolicies = make(map[string]AppPolicy)
	}
	if s.state.PolicyRevisions == nil {
		s.state.PolicyRevisions = make(map[string]int64)
	}

	prevEff := s.resolveEffectivePolicyLocked(ns)
	prevPol, hadPrev := s.state.AppPolicies[ns]
	prevRev := s.state.PolicyRevisions[ns]

	if clean.IsEmpty() {
		delete(s.state.AppPolicies, ns)
	} else {
		s.state.AppPolicies[ns] = clean.Clone()
	}
	s.state.PolicyRevisions[ns] = prevRev + 1
	nextEff := s.resolveEffectivePolicyLocked(ns)

	var prevWorkspaceModes map[string]string
	if prevEff.DefaultUIMode != nextEff.DefaultUIMode && s.state.Workspaces != nil {
		for k, rec := range s.state.Workspaces {
			if strings.EqualFold(strings.TrimSpace(rec.Namespace), ns) && rec.UIMode != nextEff.DefaultUIMode {
				if prevWorkspaceModes == nil {
					prevWorkspaceModes = make(map[string]string)
				}
				prevWorkspaceModes[k] = rec.UIMode
				rec.UIMode = nextEff.DefaultUIMode
				s.state.Workspaces[k] = rec
			}
		}
	}

	act := strings.TrimSpace(actor)
	if act == "" {
		act = "管理员 Web 会话"
	}
	var detail string
	if clean.IsEmpty() {
		detail = fmt.Sprintf("清空应用独立策略 [%s] -> 全部恢复继承全局默认", ns)
	} else {
		detail = fmt.Sprintf("更新应用独立策略 [%s]: %s", ns, strings.Join(SummarizeAppPolicy(clean), ", "))
	}
	s.appendAuditLocked("APP_POLICY_UPDATE", AuditCategoryControl, act, ip, detail)

	if err := s.saveLocked(); err != nil {
		if hadPrev {
			s.state.AppPolicies[ns] = prevPol
		} else {
			delete(s.state.AppPolicies, ns)
		}
		if prevRev == 0 {
			delete(s.state.PolicyRevisions, ns)
		} else {
			s.state.PolicyRevisions[ns] = prevRev
		}
		for k, oldMode := range prevWorkspaceModes {
			if rec, ok := s.state.Workspaces[k]; ok {
				rec.UIMode = oldMode
				s.state.Workspaces[k] = rec
			}
		}
		return AppPolicy{}, EffectiveAppPolicy{}, err
	}

	return clean.Clone(), nextEff, nil
}

// GetAPIKeyByID retrieves a sanitized APIKeyView by ID (including EnvMasterKeyID "__env__" if configured).
func (s *Store) GetAPIKeyByID(id string) (APIKeyView, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return APIKeyView{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	if id == EnvMasterKeyID {
		if s.opts.EnvAPISecret == "" {
			return APIKeyView{}, false
		}
		effNS := EffectiveKeyNamespace(EnvMasterKeyID, "")
		p, sf := extractPrefixSuffix(s.opts.EnvAPISecret)
		pol, hasPol := s.state.AppPolicies[effNS]
		var sum []string
		if hasPol && !pol.IsEmpty() {
			sum = SummarizeAppPolicy(pol)
		} else {
			hasPol = false
			sum = []string{}
		}
		return APIKeyView{
			ID:                 EnvMasterKeyID,
			Name:               "环境变量内置主密钥",
			Caller:             "env",
			Namespace:          "",
			EffectiveNamespace: effNS,
			Prefix:             p,
			Suffix:             sf,
			Masked:             maskPrefixSuffix(p, sf),
			SecretLength:       len(s.opts.EnvAPISecret),
			SealState:          "ok",
			Scopes:             append([]string(nil), AllScopes...),
			Enabled:            !s.state.IgnoreEnvAPISecret,
			HasCustomPolicy:    hasPol,
			PolicySummary:      sum,
			LastUsedAt:         s.envLastUsed,
			LastUsedIP:         s.envLastIP,
			UseCount:           s.envUseCount,
		}, true
	}

	idx := s.findKeyIndexLocked(id)
	if idx < 0 {
		return APIKeyView{}, false
	}
	return s.toKeyViewLocked(s.state.Keys[idx], s.opts.Now().Unix()), true
}

// KnownPolicyNamespaces returns a sorted, deduplicated list of all known runtime namespaces
// ("standalone", all API keys' effective namespaces, all persisted workspaces, and all custom policy keys).
func (s *Store) KnownPolicyNamespaces() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := map[string]bool{
		StandaloneNamespace: true,
	}
	for _, k := range s.state.Keys {
		seen[EffectiveKeyNamespace(k.ID, k.Namespace)] = true
	}
	if s.opts.EnvAPISecret != "" {
		seen[EffectiveKeyNamespace(EnvMasterKeyID, "")] = true
	}
	for _, ws := range s.state.Workspaces {
		if ns := strings.ToLower(strings.TrimSpace(ws.Namespace)); ns != "" {
			seen[ns] = true
		}
	}
	for ns := range s.state.AppPolicies {
		if clean := strings.ToLower(strings.TrimSpace(ns)); clean != "" {
			seen[clean] = true
		}
	}

	out := make([]string, 0, len(seen))
	for ns := range seen {
		out = append(out, ns)
	}
	sort.Strings(out)
	return out
}

// NamespacesInheritingChromeSync returns "standalone" plus every known namespace that does NOT override ChromeSync.
func (s *Store) NamespacesInheritingChromeSync() []string {
	all := s.KnownPolicyNamespaces()
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]string, 0, len(all))
	for _, ns := range all {
		if ns == StandaloneNamespace {
			out = append(out, ns)
			continue
		}
		if s.state.AppPolicies != nil {
			if pol, ok := s.state.AppPolicies[ns]; ok && pol.ChromeSync != nil {
				continue
			}
		}
		out = append(out, ns)
	}
	return out
}

// NamespacesInheritingImmersiveMethod returns "standalone" plus every known namespace that does NOT override ImmersiveMethod.
func (s *Store) NamespacesInheritingImmersiveMethod() []string {
	all := s.KnownPolicyNamespaces()
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]string, 0, len(all))
	for _, ns := range all {
		if ns == StandaloneNamespace {
			out = append(out, ns)
			continue
		}
		if s.state.AppPolicies != nil {
			if pol, ok := s.state.AppPolicies[ns]; ok && pol.ImmersiveMethod != nil {
				continue
			}
		}
		out = append(out, ns)
	}
	return out
}

// NamespacesInheritingMobileAutoAdapt returns "standalone" plus every known namespace that does NOT override MobileAutoAdapt.
func (s *Store) NamespacesInheritingMobileAutoAdapt() []string {
	all := s.KnownPolicyNamespaces()
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]string, 0, len(all))
	for _, ns := range all {
		if ns == StandaloneNamespace {
			out = append(out, ns)
			continue
		}
		if s.state.AppPolicies != nil {
			if pol, ok := s.state.AppPolicies[ns]; ok && pol.MobileAutoAdapt != nil {
				continue
			}
		}
		out = append(out, ns)
	}
	return out
}

// NamespacesInheritingNewTabMediaPolicy returns "standalone" plus every known namespace that does NOT override NewTabMediaPolicy.
func (s *Store) NamespacesInheritingNewTabMediaPolicy() []string {
	all := s.KnownPolicyNamespaces()
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]string, 0, len(all))
	for _, ns := range all {
		if ns == StandaloneNamespace {
			out = append(out, ns)
			continue
		}
		if s.state.AppPolicies != nil {
			if pol, ok := s.state.AppPolicies[ns]; ok && pol.NewTabMediaPolicy != nil {
				continue
			}
		}
		out = append(out, ns)
	}
	return out
}

// NamespacesInheritingAllowNotifications returns "standalone" plus every known namespace that does NOT override AllowNotifications.
func (s *Store) NamespacesInheritingAllowNotifications() []string {
	all := s.KnownPolicyNamespaces()
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]string, 0, len(all))
	for _, ns := range all {
		if ns == StandaloneNamespace {
			out = append(out, ns)
			continue
		}
		if s.state.AppPolicies != nil {
			if pol, ok := s.state.AppPolicies[ns]; ok && pol.AllowNotifications != nil {
				continue
			}
		}
		out = append(out, ns)
	}
	return out
}

// NamespacesInheritingScrollbarStyle returns "standalone" plus every known namespace that does NOT override ScrollbarStyle.
func (s *Store) NamespacesInheritingScrollbarStyle() []string {
	all := s.KnownPolicyNamespaces()
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]string, 0, len(all))
	for _, ns := range all {
		if ns == StandaloneNamespace {
			out = append(out, ns)
			continue
		}
		if s.state.AppPolicies != nil {
			if pol, ok := s.state.AppPolicies[ns]; ok && pol.ScrollbarStyle != nil {
				continue
			}
		}
		out = append(out, ns)
	}
	return out
}

// NamespacesInheritingSingleTabMode returns "standalone" plus every known namespace that does NOT override SingleTabMode.
func (s *Store) NamespacesInheritingSingleTabMode() []string {
	all := s.KnownPolicyNamespaces()
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]string, 0, len(all))
	for _, ns := range all {
		if ns == StandaloneNamespace {
			out = append(out, ns)
			continue
		}
		if s.state.AppPolicies != nil {
			if pol, ok := s.state.AppPolicies[ns]; ok && pol.SingleTabMode != nil {
				continue
			}
		}
		out = append(out, ns)
	}
	return out
}

// NamespacesInheritingDefaultUIMode returns "standalone" plus every known namespace that does NOT override DefaultUIMode.
func (s *Store) NamespacesInheritingDefaultUIMode() []string {
	all := s.KnownPolicyNamespaces()
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]string, 0, len(all))
	for _, ns := range all {
		if ns == StandaloneNamespace {
			out = append(out, ns)
			continue
		}
		if s.state.AppPolicies != nil {
			if pol, ok := s.state.AppPolicies[ns]; ok && pol.DefaultUIMode != nil {
				continue
			}
		}
		out = append(out, ns)
	}
	return out
}
