package server

import (
	"os"
	"path/filepath"
	"strings"

	"ange-chrome/internal/store"
)

const ChromeManagedPolicyFilename = store.ChromeManagedPolicyFileName

// syncChromeManagedPolicy atomically writes Chrome's official Linux managed policy JSON file (ange-chrome.json)
// with mode 0644 (and dir mode 0755) so the non-root browser container (UID 1000) can read it and Chrome's inotify
// watcher hot-reloads BrowserSignin / SyncDisabled / SyncTypesListDisabled / ExtensionInstallForcelist / DefaultNotificationsSetting within 1-2 seconds.
func syncChromeManagedPolicy(policyDir string, cfg store.ChromeSyncSettings) error {
	return syncChromeManagedPolicyWithOptions(policyDir, cfg, store.DefaultChromeExtensionsSettings(), false)
}

func syncChromeManagedPolicyWithExtensions(policyDir string, syncCfg store.ChromeSyncSettings, extCfg store.ChromeExtensionsSettings) error {
	return syncChromeManagedPolicyWithOptions(policyDir, syncCfg, extCfg, false)
}

func syncChromeManagedPolicyWithOptions(policyDir string, syncCfg store.ChromeSyncSettings, extCfg store.ChromeExtensionsSettings, allowNotifications bool) error {
	dir := strings.TrimSpace(policyDir)
	if dir == "" {
		return nil
	}
	if err := store.WriteChromeManagedPolicyFileWithOptions(dir, ChromeManagedPolicyFilename, syncCfg, extCfg, allowNotifications); err != nil {
		return err
	}
	// Clean up pre-upgrade legacy filename if present in root policy dir so Chrome never merges stale policies.
	_ = os.Remove(filepath.Join(dir, "ange-chrome-managed.json"))
	return nil
}

func (s *Server) syncNamespaceChromePolicy(namespace string) error {
	baseDir := strings.TrimSpace(s.cfg.ChromePolicyDir)
	if baseDir == "" {
		return nil
	}
	eff := s.store.ResolveEffectivePolicy(namespace)
	subDir := filepath.Join(baseDir, store.PolicyDirName(namespace))
	return syncChromeManagedPolicyWithOptions(subDir, eff.ChromeSync, eff.ChromeExtensions, eff.AllowNotifications)
}

// syncStartupChromePolicies writes root ange-chrome.json (legacy single-container fallback),
// standalone/ange-chrome.json, and all known application/key namespaces' ange-chrome.json files on startup.
func (s *Server) syncStartupChromePolicies(rt store.RuntimeSettings) bool {
	baseDir := strings.TrimSpace(s.cfg.ChromePolicyDir)
	if baseDir == "" {
		return false
	}
	if err := syncChromeManagedPolicyWithOptions(baseDir, rt.ChromeSync, rt.ChromeExtensions, rt.AllowNotifications); err != nil {
		return false
	}
	ok := true
	for _, ns := range s.store.KnownPolicyNamespaces() {
		if err := s.syncNamespaceChromePolicy(ns); err != nil {
			ok = false
		}
	}
	return ok
}

// syncGlobalChromePolicies refreshes root ange-chrome.json, standalone/ange-chrome.json,
// and every known namespace (preserving custom per-namespace overrides while applying global defaults).
func (s *Server) syncGlobalChromePolicies(rt store.RuntimeSettings) bool {
	baseDir := strings.TrimSpace(s.cfg.ChromePolicyDir)
	if baseDir == "" {
		return false
	}
	if err := syncChromeManagedPolicyWithOptions(baseDir, rt.ChromeSync, rt.ChromeExtensions, rt.AllowNotifications); err != nil {
		return false
	}
	ok := true
	for _, ns := range s.store.KnownPolicyNamespaces() {
		if err := s.syncNamespaceChromePolicy(ns); err != nil {
			ok = false
		}
	}
	return ok
}
