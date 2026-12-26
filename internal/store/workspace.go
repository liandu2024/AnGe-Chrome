package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	UIModeStandard  = "standard"
	UIModeImmersive = "immersive"

	ImmersiveMethodFullscreen = "fullscreen"
	ImmersiveMethodKiosk      = "kiosk"
	ImmersiveMethodCrop       = "crop"
	ImmersiveMethodApp        = "app"

	NewTabMediaPolicyPause    = "pause"
	NewTabMediaPolicyAutoplay = "autoplay"

	StandaloneNamespace     = "standalone"
	StandaloneUserID        = "admin"
	StandaloneWorkspaceKey  = "standalone/admin"
	StandaloneSlug          = "standalone"
	StandaloneContainerName = "ange-chrome-u-standalone"

	SharedUserID = "_shared"

	DefaultMaxActiveBrowsers = 2
	MinMaxActiveBrowsers     = 1
	MaxMaxActiveBrowsers     = 16
	MaxUserIDRunes           = 64
	MaxDisplayLabelRunes     = 64
)

var (
	ErrInvalidNamespace         = errors.New("invalid namespace")
	ErrInvalidUserID            = errors.New("invalid userId")
	ErrInvalidUIMode            = errors.New("invalid uiMode: must be \"standard\" or \"immersive\"")
	ErrInvalidImmersiveMethod   = errors.New("invalid immersiveMethod: must be \"fullscreen\", \"kiosk\", \"crop\", or \"app\"")
	ErrInvalidNewTabMediaPolicy = errors.New("invalid newTabMediaPolicy: must be \"pause\" or \"autoplay\"")

	namespacePattern         = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	managedContainerNameExpr = regexp.MustCompile(`^ange-chrome-u-[a-z0-9-]+$`)
)

// WorkspaceIdentity holds the deterministic two-level isolation identifiers and container/directory mapping.
type WorkspaceIdentity struct {
	WorkspaceKey  string `json:"workspaceKey"`
	Namespace     string `json:"namespace"`
	UserID        string `json:"userId"`
	Slug          string `json:"slug"`
	ContainerName string `json:"containerName"`
	IsStandalone  bool   `json:"isStandalone,omitempty"`
}

// WorkspaceRecord persists metadata, active UI mode, and session revocation state for a user workspace.
type WorkspaceRecord struct {
	WorkspaceKey      string `json:"workspaceKey"`
	Namespace         string `json:"namespace"`
	UserID            string `json:"userId"`
	UserName          string `json:"userName,omitempty"`
	SourceName        string `json:"sourceName,omitempty"`
	Slug              string `json:"slug"`
	ContainerName     string `json:"containerName"`
	UIMode            string `json:"uiMode"`
	RevokedBefore     int64  `json:"revokedBefore,omitempty"`
	RevokedBeforeNano int64  `json:"revokedBeforeNano,omitempty"`
	LastActiveAt      int64  `json:"lastActiveAt"`
	CreatedAt         int64  `json:"createdAt"`
}

// WorkspaceDisplay describes the human-readable source (API key / standalone / shared namespace) and user label
// for a workspace without affecting its deterministic (namespace, userId) container isolation key.
type WorkspaceDisplay struct {
	SourceType     string   `json:"sourceType"`
	SourceLabel    string   `json:"sourceLabel"`
	SourceKeyNames []string `json:"sourceKeyNames,omitempty"`
	UserName       string   `json:"userName"`
	UserLabel      string   `json:"userLabel"`
}

// SanitizeWorkspaceDisplayLabel strips control characters, trims leading/trailing whitespace,
// and truncates to at most 64 runes without ever rejecting caller requests.
func SanitizeWorkspaceDisplayLabel(raw string) string {
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return ""
	}
	if runes := []rune(cleaned); len(runes) > MaxDisplayLabelRunes {
		cleaned = strings.TrimSpace(string(runes[:MaxDisplayLabelRunes]))
	}
	return cleaned
}

// ValidateNamespace validates an optional API key namespace.
// Empty string is allowed (runtime auto-derives "key_" + apiKey.ID); non-empty is lowercased,
// must match ^[a-z0-9][a-z0-9._-]{0,31}$, and must not be the reserved "standalone" namespace.
func ValidateNamespace(raw string) (string, error) {
	ns := strings.ToLower(strings.TrimSpace(raw))
	if ns == "" {
		return "", nil
	}
	if ns == StandaloneNamespace {
		return "", fmt.Errorf("%w: %w: namespace %q is reserved", ErrInvalidKeyInput, ErrInvalidNamespace, StandaloneNamespace)
	}
	if strings.Contains(ns, "..") || !namespacePattern.MatchString(ns) {
		return "", fmt.Errorf("%w: %w: must match ^[a-z0-9][a-z0-9._-]{0,31}$ and exclude consecutive dots", ErrInvalidKeyInput, ErrInvalidNamespace)
	}
	return ns, nil
}

// EffectiveKeyNamespace derives the runtime namespace for an API key.
// Keys without an explicit namespace are strictly isolated as "key_" + keyID (never merged into a shared "default").
func EffectiveKeyNamespace(keyID, configuredNamespace string) string {
	if ns := strings.ToLower(strings.TrimSpace(configuredNamespace)); ns != "" && ns != StandaloneNamespace {
		return ns
	}
	id := strings.TrimSpace(keyID)
	if id == "" {
		return "key_anonymous"
	}
	return "key_" + id
}

// SanitizeUserID strips control characters, trims whitespace, and validates length (1..64) and path safety (no '/' or '..').
func SanitizeUserID(raw string) (string, error) {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return "", fmt.Errorf("%w: userId must not be empty", ErrInvalidUserID)
	}
	if len([]rune(cleaned)) > MaxUserIDRunes {
		return "", fmt.Errorf("%w: userId exceeds %d characters", ErrInvalidUserID, MaxUserIDRunes)
	}
	if strings.Contains(cleaned, "/") || strings.Contains(cleaned, "..") {
		return "", fmt.Errorf("%w: userId must not contain '/' or '..'", ErrInvalidUserID)
	}
	return cleaned, nil
}

// ResolveUserID resolves userId with priority: rawUserID > rawOperatorID > "_shared" (when allowSharedFallback is true).
// Explicitly supplied but invalid values (e.g. "../admin" or "a/b") fail closed with ErrInvalidUserID instead of falling back.
func ResolveUserID(rawUserID, rawOperatorID string, allowSharedFallback bool) (string, error) {
	if strings.TrimSpace(rawUserID) != "" {
		return SanitizeUserID(rawUserID)
	}
	if strings.TrimSpace(rawOperatorID) != "" {
		return SanitizeUserID(rawOperatorID)
	}
	if allowSharedFallback {
		return SharedUserID, nil
	}
	return "", fmt.Errorf("%w: userId is required", ErrInvalidUserID)
}

// NormalizeUIMode validates raw ("standard" | "immersive") or falls back to fallback / "standard" when raw is empty.
func NormalizeUIMode(raw, fallback string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" {
		fb := strings.ToLower(strings.TrimSpace(fallback))
		if fb == UIModeImmersive {
			return UIModeImmersive, nil
		}
		return UIModeStandard, nil
	}
	switch m {
	case UIModeStandard, UIModeImmersive:
		return m, nil
	default:
		return "", ErrInvalidUIMode
	}
}

// NormalizeUIModeOrDefault normalizes raw into "standard" or "immersive", defaulting to "immersive".
func NormalizeUIModeOrDefault(raw string) string {
	m, err := NormalizeUIMode(raw, UIModeImmersive)
	if err != nil {
		return UIModeImmersive
	}
	return m
}

// NormalizeImmersiveMethod normalizes raw immersive method ("fullscreen" -> "fullscreen", "kiosk" -> "kiosk", "crop" -> "crop"; empty, "app", or any other value -> "app").
func NormalizeImmersiveMethod(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ImmersiveMethodFullscreen:
		return ImmersiveMethodFullscreen
	case ImmersiveMethodKiosk:
		return ImmersiveMethodKiosk
	case ImmersiveMethodCrop:
		return ImmersiveMethodCrop
	case ImmersiveMethodApp:
		return ImmersiveMethodApp
	default:
		return ImmersiveMethodApp
	}
}

// ValidateImmersiveMethod validates an explicitly supplied immersiveMethod ("fullscreen", "kiosk", "crop", or "app").
func ValidateImmersiveMethod(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	switch m {
	case ImmersiveMethodFullscreen, ImmersiveMethodKiosk, ImmersiveMethodCrop, ImmersiveMethodApp:
		return m, nil
	default:
		return "", ErrInvalidImmersiveMethod
	}
}

// NormalizeNewTabMediaPolicy normalizes raw new-tab media policy ("autoplay" -> "autoplay"; empty or any other value -> "pause").
func NormalizeNewTabMediaPolicy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case NewTabMediaPolicyAutoplay:
		return NewTabMediaPolicyAutoplay
	default:
		return NewTabMediaPolicyPause
	}
}

// ValidateNewTabMediaPolicy validates an explicitly supplied newTabMediaPolicy ("pause" or "autoplay").
func ValidateNewTabMediaPolicy(raw string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(raw))
	switch m {
	case NewTabMediaPolicyPause, NewTabMediaPolicyAutoplay:
		return m, nil
	default:
		return "", ErrInvalidNewTabMediaPolicy
	}
}

// StandaloneWorkspace returns the fixed identity for standalone password login (/login) and /admin quick browser.
func StandaloneWorkspace() WorkspaceIdentity {
	return WorkspaceIdentity{
		WorkspaceKey:  StandaloneWorkspaceKey,
		Namespace:     StandaloneNamespace,
		UserID:        StandaloneUserID,
		Slug:          StandaloneSlug,
		ContainerName: StandaloneContainerName,
		IsStandalone:  true,
	}
}

// DeriveWorkspaceIdentity computes the deterministic workspaceKey, slug, and containerName for (namespace, userId).
func DeriveWorkspaceIdentity(namespace, rawUserID string) (WorkspaceIdentity, error) {
	ns := strings.TrimSpace(namespace)
	if ns == "" {
		return WorkspaceIdentity{}, fmt.Errorf("%w: runtime namespace must not be empty", ErrInvalidNamespace)
	}
	if ns == StandaloneNamespace {
		cleanUser, err := SanitizeUserID(rawUserID)
		if err != nil {
			return WorkspaceIdentity{}, err
		}
		if cleanUser == StandaloneUserID {
			return StandaloneWorkspace(), nil
		}
		return WorkspaceIdentity{}, fmt.Errorf("%w: namespace %q only permits user %q", ErrInvalidNamespace, StandaloneNamespace, StandaloneUserID)
	}
	if strings.Contains(ns, "/") || strings.Contains(ns, "..") {
		return WorkspaceIdentity{}, fmt.Errorf("%w: invalid runtime namespace %q", ErrInvalidNamespace, ns)
	}

	cleanUser, err := SanitizeUserID(rawUserID)
	if err != nil {
		return WorkspaceIdentity{}, err
	}

	wsKey := ns + "/" + cleanUser
	slug := workspaceSlug(wsKey)
	containerName := "ange-chrome-" + slug // e.g. "ange-chrome-u-a1b2c3d4e5f67890"
	return WorkspaceIdentity{
		WorkspaceKey:  wsKey,
		Namespace:     ns,
		UserID:        cleanUser,
		Slug:          slug,
		ContainerName: containerName,
	}, nil
}

func workspaceSlug(wsKey string) string {
	sum := sha256.Sum256([]byte(wsKey))
	hex16 := hex.EncodeToString(sum[:8]) // First 16 lowercase hex chars of sha256(workspaceKey)
	return "u-" + hex16
}

// HostConfigDir returns the host bind-mount source directory for a workspace's persistent Chrome /config volume.
// standalone/admin reuses <hostDataDir>/browser-config; all other workspaces use <hostDataDir>/users/<slug>/config.
func HostConfigDir(hostDataDir string, id WorkspaceIdentity) string {
	base := strings.TrimSpace(hostDataDir)
	if id.IsStandalone || id.WorkspaceKey == StandaloneWorkspaceKey {
		return filepath.Join(base, "browser-config")
	}
	return filepath.Join(base, "users", id.Slug, "config")
}

// IsValidManagedContainerName reports whether name matches ^ange-chrome-u-[a-z0-9-]+$.
func IsValidManagedContainerName(name string) bool {
	return managedContainerNameExpr.MatchString(strings.TrimSpace(name))
}

// EnsureWorkspace upserts a WorkspaceRecord in state.json (updating uiMode and lastActiveAt if changed
// while preserving any previously persisted sourceName / userName metadata).
func (s *Store) EnsureWorkspace(id WorkspaceIdentity, uiMode string) (WorkspaceRecord, error) {
	return s.EnsureWorkspaceWithMeta(id, uiMode, "", "")
}

// EnsureWorkspaceWithMeta upserts a WorkspaceRecord in state.json and updates optional display metadata
// (sourceName and userName) whenever non-empty sanitized values differ from persisted values.
func (s *Store) EnsureWorkspaceWithMeta(id WorkspaceIdentity, uiMode, sourceName, userName string) (WorkspaceRecord, error) {
	if id.WorkspaceKey == "" {
		return WorkspaceRecord{}, errors.New("workspaceKey must not be empty")
	}
	cleanMode, err := NormalizeUIMode(uiMode, s.DefaultUIMode())
	if err != nil {
		return WorkspaceRecord{}, err
	}
	cleanSource := SanitizeWorkspaceDisplayLabel(sourceName)
	cleanUser := SanitizeWorkspaceDisplayLabel(userName)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.state.Workspaces == nil {
		s.state.Workspaces = make(map[string]WorkspaceRecord)
	}
	nowUnix := s.opts.Now().Unix()
	rec, exists := s.state.Workspaces[id.WorkspaceKey]
	previous := rec
	modeChanged := exists && rec.UIMode != cleanMode
	metaChanged := false
	if !exists {
		rec = WorkspaceRecord{
			WorkspaceKey:  id.WorkspaceKey,
			Namespace:     id.Namespace,
			UserID:        id.UserID,
			UserName:      cleanUser,
			SourceName:    cleanSource,
			Slug:          id.Slug,
			ContainerName: id.ContainerName,
			UIMode:        cleanMode,
			LastActiveAt:  nowUnix,
			CreatedAt:     nowUnix,
		}
	} else {
		rec.Namespace = id.Namespace
		rec.UserID = id.UserID
		rec.Slug = id.Slug
		rec.ContainerName = id.ContainerName
		rec.UIMode = cleanMode
		rec.LastActiveAt = nowUnix
		if rec.CreatedAt <= 0 {
			rec.CreatedAt = nowUnix
		}
		if cleanSource != "" && rec.SourceName != cleanSource {
			rec.SourceName = cleanSource
			metaChanged = true
		}
		if cleanUser != "" && rec.UserName != cleanUser {
			rec.UserName = cleanUser
			metaChanged = true
		}
	}
	if !exists {
		rec.RevokedBeforeNano = s.state.DeletedWorkspaceCutoffs[id.Slug]
		rec.RevokedBefore = rec.RevokedBeforeNano / int64(time.Second)
		delete(s.state.DeletedWorkspaceCutoffs, id.Slug)
	}
	s.state.Workspaces[id.WorkspaceKey] = rec
	if (!exists || modeChanged || metaChanged) && !s.opts.Stateless {
		if err := s.saveLocked(); err != nil {
			if exists {
				s.state.Workspaces[id.WorkspaceKey] = previous
			} else {
				delete(s.state.Workspaces, id.WorkspaceKey)
				if rec.RevokedBeforeNano != 0 {
					s.state.DeletedWorkspaceCutoffs[id.Slug] = rec.RevokedBeforeNano
				}
			}
			return WorkspaceRecord{}, err
		}
	} else {
		s.dirty = true
	}
	return rec, nil
}

// ResolveWorkspaceDisplay maps a workspace's namespace, userId, and persisted display snapshots against
// live API keys to produce human-readable source and account labels for /admin.
func ResolveWorkspaceDisplay(namespace, userID, storedSourceName, storedUserName string, keys []APIKeyView, envKey EnvKeyStatus) WorkspaceDisplay {
	ns := strings.TrimSpace(namespace)
	uid := strings.TrimSpace(userID)
	cleanSource := SanitizeWorkspaceDisplayLabel(storedSourceName)
	cleanUser := SanitizeWorkspaceDisplayLabel(storedUserName)

	if ns == StandaloneNamespace {
		userLbl := cleanUser
		if userLbl == "" {
			userLbl = uid
		}
		if userLbl == "" {
			userLbl = StandaloneUserID
		}
		return WorkspaceDisplay{
			SourceType:  "standalone",
			SourceLabel: "",
			UserName:    cleanUser,
			UserLabel:   userLbl,
		}
	}

	userLbl := cleanUser
	if userLbl == "" {
		userLbl = uid
	}

	collectNames := func(onlyActive bool) []string {
		var out []string
		for _, k := range keys {
			if onlyActive && (!k.Enabled || k.Expired) {
				continue
			}
			if EffectiveKeyNamespace(k.ID, k.Namespace) != ns {
				continue
			}
			name := SanitizeWorkspaceDisplayLabel(k.Name)
			if name == "" {
				name = SanitizeWorkspaceDisplayLabel(k.Caller)
			}
			if name == "" {
				name = strings.TrimSpace(k.ID)
			}
			if name != "" {
				out = append(out, name)
			}
		}
		sort.SliceStable(out, func(i, j int) bool {
			li := strings.ToLower(out[i])
			lj := strings.ToLower(out[j])
			if li != lj {
				return li < lj
			}
			return out[i] < out[j]
		})
		return out
	}

	matched := collectNames(true)
	if len(matched) == 0 {
		matched = collectNames(false)
	}
	if len(matched) == 1 {
		return WorkspaceDisplay{
			SourceType:     "key",
			SourceLabel:    matched[0],
			SourceKeyNames: matched,
			UserName:       cleanUser,
			UserLabel:      userLbl,
		}
	}
	if len(matched) > 1 {
		return WorkspaceDisplay{
			SourceType:     "namespace",
			SourceLabel:    matched[0],
			SourceKeyNames: matched,
			UserName:       cleanUser,
			UserLabel:      userLbl,
		}
	}

	envEffNS := envKey.EffectiveNamespace
	if envEffNS == "" {
		envEffNS = EffectiveKeyNamespace(EnvMasterKeyID, "")
	}
	if ns == "env_legacy" || ns == envEffNS {
		lbl := cleanSource
		if lbl == "" {
			lbl = ns
		}
		return WorkspaceDisplay{
			SourceType:  "env_key",
			SourceLabel: lbl,
			UserName:    cleanUser,
			UserLabel:   userLbl,
		}
	}

	if strings.HasPrefix(ns, "key_") || cleanSource != "" {
		lbl := cleanSource
		if lbl == "" {
			lbl = ns
		}
		return WorkspaceDisplay{
			SourceType:  "deleted_key",
			SourceLabel: lbl,
			UserName:    cleanUser,
			UserLabel:   userLbl,
		}
	}

	return WorkspaceDisplay{
		SourceType:  "namespace",
		SourceLabel: ns,
		UserName:    cleanUser,
		UserLabel:   userLbl,
	}
}

// ResolveWorkspaceDisplay resolves human-readable source and user labels using the store's live API keys.
func (s *Store) ResolveWorkspaceDisplay(namespace, userID, storedSourceName, storedUserName string) WorkspaceDisplay {
	keys, envKey := s.ListAPIKeys()
	return ResolveWorkspaceDisplay(namespace, userID, storedSourceName, storedUserName, keys, envKey)
}

// TouchWorkspace updates LastActiveAt in memory (marked dirty for periodic background flush).
func (s *Store) TouchWorkspace(workspaceKey string) {
	workspaceKey = strings.TrimSpace(workspaceKey)
	if workspaceKey == "" {
		return
	}
	s.mu.Lock()
	if rec, ok := s.state.Workspaces[workspaceKey]; ok {
		rec.LastActiveAt = s.opts.Now().Unix()
		s.state.Workspaces[workspaceKey] = rec
		s.dirty = true
	}
	s.mu.Unlock()
}

// GetWorkspace retrieves a persisted WorkspaceRecord by workspaceKey.
func (s *Store) GetWorkspace(workspaceKey string) (WorkspaceRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state.Workspaces == nil {
		return WorkspaceRecord{}, false
	}
	rec, ok := s.state.Workspaces[strings.TrimSpace(workspaceKey)]
	return rec, ok
}

// GetWorkspaceBySlug retrieves a persisted WorkspaceRecord by its deterministic slug (e.g. "u-a1b2c3d4e5f67890" or "standalone").
func (s *Store) GetWorkspaceBySlug(slug string) (WorkspaceRecord, bool) {
	cleanSlug := strings.TrimSpace(slug)
	if cleanSlug == "" {
		return WorkspaceRecord{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if cleanSlug == StandaloneSlug || cleanSlug == StandaloneWorkspaceKey {
		if s.state.Workspaces != nil {
			if rec, ok := s.state.Workspaces[StandaloneWorkspaceKey]; ok {
				return rec, true
			}
		}
		sw := StandaloneWorkspace()
		defMode := UIModeStandard
		if s.state.Settings.DefaultUIMode == UIModeImmersive && !s.state.Settings.ImmersiveShellDisabled {
			defMode = UIModeImmersive
		}
		return WorkspaceRecord{
			WorkspaceKey:  sw.WorkspaceKey,
			Namespace:     sw.Namespace,
			UserID:        sw.UserID,
			Slug:          sw.Slug,
			ContainerName: sw.ContainerName,
			UIMode:        defMode,
		}, true
	}
	for _, rec := range s.state.Workspaces {
		if rec.Slug == cleanSlug {
			return rec, true
		}
	}
	return WorkspaceRecord{}, false
}

// ListWorkspaces returns all persisted WorkspaceRecords sorted by LastActiveAt descending, then WorkspaceKey ascending.
func (s *Store) ListWorkspaces() []WorkspaceRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]WorkspaceRecord, 0, len(s.state.Workspaces))
	for _, rec := range s.state.Workspaces {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastActiveAt != out[j].LastActiveAt {
			return out[i].LastActiveAt > out[j].LastActiveAt
		}
		return out[i].WorkspaceKey < out[j].WorkspaceKey
	})
	return out
}

// ErrCannotDeleteStandalone is returned when attempting to delete the built-in standalone/admin workspace.
var ErrCannotDeleteStandalone = errors.New("cannot delete built-in standalone admin workspace")

func (s *Store) isNamespaceReferencedLocked(ns string) bool {
	ns = strings.TrimSpace(ns)
	if ns == "" {
		return false
	}
	if ns == StandaloneNamespace {
		return true
	}
	if !s.state.IgnoreEnvAPISecret && s.opts.EnvAPISecret != "" && ns == EffectiveKeyNamespace(EnvMasterKeyID, "") {
		return true
	}
	for _, rec := range s.state.Keys {
		if EffectiveKeyNamespace(rec.ID, rec.Namespace) == ns {
			return true
		}
	}
	return false
}

// IsNamespaceReferenced reports whether namespace is still referenced by at least one stored API key (or active .env master key).
func (s *Store) IsNamespaceReferenced(namespace string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.isNamespaceReferencedLocked(namespace)
}

// WorkspacesByNamespace returns all persisted WorkspaceIdentities belonging to namespace.
func (s *Store) WorkspacesByNamespace(namespace string) []WorkspaceIdentity {
	ns := strings.TrimSpace(namespace)
	if ns == "" || ns == StandaloneNamespace {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []WorkspaceIdentity
	for _, rec := range s.state.Workspaces {
		if rec.Namespace == ns {
			if id, err := DeriveWorkspaceIdentity(rec.Namespace, rec.UserID); err == nil {
				out = append(out, id)
			}
		}
	}
	return out
}

// Copy only on deletion, so a failed save can restore the previous state.
func (s *Store) removeOrphanPolicyLocked(ns string) {
	if ns == "" || s.isNamespaceReferencedLocked(ns) {
		return
	}
	for _, rec := range s.state.Workspaces {
		if rec.Namespace == ns {
			return
		}
	}
	s.state.AppPolicies = maps.Clone(s.state.AppPolicies)
	s.state.PolicyRevisions = maps.Clone(s.state.PolicyRevisions)
	delete(s.state.AppPolicies, ns)
	delete(s.state.PolicyRevisions, ns)
}

// DeleteWorkspace permanently removes a non-standalone WorkspaceRecord (and orphaned namespace AppPolicy when unreferenced).
func (s *Store) DeleteWorkspace(workspaceKey, ip, reason string) (bool, error) {
	cleanKey := strings.TrimSpace(workspaceKey)
	if cleanKey == "" {
		return false, ErrInvalidUserID
	}
	if cleanKey == StandaloneWorkspaceKey || strings.HasPrefix(cleanKey, StandaloneNamespace+"/") {
		return false, ErrCannotDeleteStandalone
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.opts.Stateless {
		return false, ErrStatelessReadOnly
	}
	rec, existed := s.state.Workspaces[cleanKey]
	if !existed {
		return false, nil
	}
	// Keep the revocation boundary separate from the deleted display record.
	// Use the deterministic slug so this index contains no user names.
	prev := s.state
	s.state.Workspaces = maps.Clone(prev.Workspaces)
	s.state.DeletedWorkspaceCutoffs = maps.Clone(prev.DeletedWorkspaceCutoffs)
	if s.state.DeletedWorkspaceCutoffs == nil {
		s.state.DeletedWorkspaceCutoffs = make(map[string]int64)
	}
	s.state.DeletedWorkspaceCutoffs[rec.Slug] = max(s.opts.Now().UnixNano()+1, rec.RevokedBeforeNano)
	delete(s.state.Workspaces, cleanKey)
	s.removeOrphanPolicyLocked(rec.Namespace)

	detail := "删除隔离工作区 " + cleanKey
	if strings.TrimSpace(reason) != "" {
		detail += " (" + strings.TrimSpace(reason) + ")"
	}
	s.appendAuditLocked("WORKSPACE_DELETE", AuditCategoryControl, "管理员 Web 会话", ip, detail)
	if err := s.saveLocked(); err != nil {
		s.state = prev
		s.auditSeq--
		return false, err
	}
	return existed, nil
}

// DefaultUIMode returns the configured global default UI mode ("standard" or "immersive").
func (s *Store) DefaultUIMode() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state.Settings.DefaultUIMode == UIModeImmersive && !s.state.Settings.ImmersiveShellDisabled {
		return UIModeImmersive
	}
	return UIModeStandard
}

// MaxActiveBrowsers returns the configured concurrency cap (1..16, default 2).
func (s *Store) MaxActiveBrowsers() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := s.state.Settings.MaxActiveBrowsers
	if n < MinMaxActiveBrowsers {
		return DefaultMaxActiveBrowsers
	}
	if n > MaxMaxActiveBrowsers {
		return MaxMaxActiveBrowsers
	}
	return n
}

// RevokeWorkspaceSessions stamps RevokedBefore / RevokedBeforeNano to immediately invalidate all existing
// session cookies for id.WorkspaceKey while keeping the user's persistent Chrome profile intact.
func (s *Store) RevokeWorkspaceSessions(id WorkspaceIdentity) (WorkspaceRecord, error) {
	if id.WorkspaceKey == "" {
		return WorkspaceRecord{}, errors.New("workspaceKey must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.state.Workspaces == nil {
		s.state.Workspaces = make(map[string]WorkspaceRecord)
	}
	now := s.opts.Now()
	nowSec := now.Unix()
	// Add +1ns (and monotonic bump) so cookies issued at the exact same clock tick before Revoke are immediately invalidated,
	// while cookies issued after Revoke (>1ns later in wall time) remain valid.
	revNano := now.UnixNano() + 1

	rec, exists := s.state.Workspaces[id.WorkspaceKey]
	previous := rec
	if !exists {
		defaultMode := UIModeStandard
		if s.state.Settings.DefaultUIMode == UIModeImmersive && !s.state.Settings.ImmersiveShellDisabled {
			defaultMode = UIModeImmersive
		}
		rec = WorkspaceRecord{
			WorkspaceKey:  id.WorkspaceKey,
			Namespace:     id.Namespace,
			UserID:        id.UserID,
			Slug:          id.Slug,
			ContainerName: id.ContainerName,
			UIMode:        defaultMode,
			LastActiveAt:  nowSec,
			CreatedAt:     nowSec,
		}
	}
	revNano = max(revNano, s.state.DeletedWorkspaceCutoffs[id.Slug])
	if revNano <= rec.RevokedBeforeNano {
		revNano = rec.RevokedBeforeNano + 1
	}
	if nowSec < rec.RevokedBefore {
		nowSec = rec.RevokedBefore
	}
	rec.RevokedBefore = nowSec
	rec.RevokedBeforeNano = revNano
	s.state.Workspaces[id.WorkspaceKey] = rec

	if !s.opts.Stateless {
		if err := s.saveLocked(); err != nil {
			if exists {
				s.state.Workspaces[id.WorkspaceKey] = previous
			} else {
				delete(s.state.Workspaces, id.WorkspaceKey)
			}
			return WorkspaceRecord{}, err
		}
	}
	return rec, nil
}

// IsWorkspaceSessionRevoked checks whether session.IssuedAt >= workspace.RevokedBefore fails (i.e., session is revoked).
func (s *Store) IsWorkspaceSessionRevoked(workspaceKey string, issuedAtSec, issuedAtNano int64) bool {
	workspaceKey = strings.TrimSpace(workspaceKey)
	if workspaceKey == "" {
		return false
	}
	s.mu.RLock()
	rec, ok := s.state.Workspaces[workspaceKey]
	if !ok && len(s.state.DeletedWorkspaceCutoffs) != 0 {
		rec.RevokedBeforeNano = s.state.DeletedWorkspaceCutoffs[workspaceSlug(workspaceKey)]
		rec.RevokedBefore = rec.RevokedBeforeNano / int64(time.Second)
	}
	s.mu.RUnlock()
	if rec.RevokedBefore <= 0 && rec.RevokedBeforeNano <= 0 {
		return false
	}
	if issuedAtNano > 0 && rec.RevokedBeforeNano > 0 {
		return issuedAtNano < rec.RevokedBeforeNano
	}
	// Legacy cookies without nanoseconds cannot be ordered within the revocation second.
	return issuedAtSec <= rec.RevokedBefore
}
