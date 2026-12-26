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
	return syncChromeManagedPolicyWithProxy(policyDir, syncCfg, extCfg, allowNotifications, "")
}

func syncChromeManagedPolicyWithProxy(policyDir string, syncCfg store.ChromeSyncSettings, extCfg store.ChromeExtensionsSettings, allowNotifications bool, proxyServer string) error {
	dir := strings.TrimSpace(policyDir)
	if dir == "" {
		return nil
	}
	if err := store.WriteChromeManagedPolicyFileWithProxy(dir, ChromeManagedPolicyFilename, syncCfg, extCfg, allowNotifications, proxyServer); err != nil {
		return err
	}
	// Clean up pre-upgrade legacy filename if present in root policy dir so Chrome never merges stale policies.
	_ = os.Remove(filepath.Join(dir, "ange-chrome-managed.json"))
	return nil
}

func (s *Server) activeNamespaceLocalProxy(namespace string) string {
	if s == nil || s.proxyBridge == nil {
		return ""
	}
	return s.proxyBridge.ActiveLocalProxy(namespace)
}

func (s *Server) syncNamespaceChromePolicy(namespace string) error {
	baseDir := strings.TrimSpace(s.cfg.ChromePolicyDir)
	if baseDir == "" {
		return nil
	}
	s.policySyncMu.Lock()
	defer s.policySyncMu.Unlock()

	eff := s.store.ResolveEffectivePolicy(namespace)
	localProxy := s.activeNamespaceLocalProxy(namespace)
	subDir := filepath.Join(baseDir, store.PolicyDirName(namespace))
	if err := syncChromeManagedPolicyWithProxy(subDir, eff.ChromeSync, eff.ChromeExtensions, eff.AllowNotifications, localProxy); err != nil {
		return err
	}
	// In legacy single-container mode (s.pool == nil), the single browser container reads <baseDir>/ange-chrome.json directly.
	if s.pool == nil {
		return syncChromeManagedPolicyWithProxy(baseDir, eff.ChromeSync, eff.ChromeExtensions, eff.AllowNotifications, localProxy)
	}
	return nil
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
// and every known namespace (preserving custom per-namespace overrides and active proxy bindings while applying global defaults).
func (s *Server) syncGlobalChromePolicies(rt store.RuntimeSettings) bool {
	baseDir := strings.TrimSpace(s.cfg.ChromePolicyDir)
	if baseDir == "" {
		return false
	}
	ok := true
	namespaces := s.store.KnownPolicyNamespaces()

	s.policySyncMu.Lock()
	rootProxy := s.activeNamespaceLocalProxy(store.StandaloneNamespace)
	if s.pool == nil && rootProxy == "" && s.proxyBridge != nil {
		rootProxy = s.proxyBridge.FirstActiveLocalProxy()
	}
	if err := syncChromeManagedPolicyWithProxy(baseDir, rt.ChromeSync, rt.ChromeExtensions, rt.AllowNotifications, rootProxy); err != nil {
		ok = false
	}
	for _, ns := range namespaces {
		eff := s.store.ResolveEffectivePolicy(ns)
		localProxy := s.activeNamespaceLocalProxy(ns)
		subDir := filepath.Join(baseDir, store.PolicyDirName(ns))
		if err := syncChromeManagedPolicyWithProxy(subDir, eff.ChromeSync, eff.ChromeExtensions, eff.AllowNotifications, localProxy); err != nil {
			ok = false
		}
	}
	s.policySyncMu.Unlock()
	return ok
}
