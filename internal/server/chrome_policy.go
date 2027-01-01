package server

import (
	"encoding/json"
	"log"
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
	s.policySyncMu.Lock()
	defer s.policySyncMu.Unlock()
	return s.syncNamespaceChromePolicyLocked(namespace)
}

// The caller holds policySyncMu until any associated retry state is recorded.
func (s *Server) syncNamespaceChromePolicyLocked(namespace string) error {
	baseDir := strings.TrimSpace(s.cfg.ChromePolicyDir)
	if baseDir == "" {
		return nil
	}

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
// standalone/ange-chrome.json, and all known application/key namespaces' ange-chrome.json files on startup,
// then reconciles every on-disk ns-*/ange-chrome.json so orphaned or crashed proxy settings never linger.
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
	if !s.reconcileStaleChromeProxyPolicies() {
		ok = false
	}
	return ok
}

// reconcileStaleChromeProxyPolicies scans root, standalone, and all on-disk ns-*/ange-chrome.json files under
// ChromePolicyDir and strips or repairs ProxySettings/QuicAllowed/WebRtcIPHandling whenever a policy file
// disagrees with the live proxybridge listener table (e.g. after gateway crash/restart, orphan namespace, or transient write failure).
func (s *Server) reconcileStaleChromeProxyPolicies() bool {
	baseDir := strings.TrimSpace(s.cfg.ChromePolicyDir)
	if baseDir == "" {
		return true
	}

	s.policySyncMu.Lock()
	defer s.policySyncMu.Unlock()

	activeByDir := make(map[string]string)
	var rootExpected string
	if s.proxyBridge != nil {
		for ns, localURL := range s.proxyBridge.ActiveLocalProxies() {
			if strings.TrimSpace(localURL) == "" {
				continue
			}
			activeByDir[store.PolicyDirName(ns)] = localURL
		}
		if s.pool == nil {
			rootExpected = activeByDir[store.StandaloneNamespace]
			if rootExpected == "" {
				rootExpected = s.proxyBridge.FirstActiveLocalProxy()
			}
		}
	}

	ok := true
	reconcileFile := func(dir, expectedProxy string) {
		changed, err := reconcileChromePolicyProxyFile(dir, ChromeManagedPolicyFilename, expectedProxy)
		if err != nil {
			log.Printf("[ange-chrome] warning: failed to reconcile Chrome proxy policy in %s: %v", filepath.Join(dir, ChromeManagedPolicyFilename), err)
			ok = false
			return
		}
		if changed {
			log.Printf("[ange-chrome] reconciled stale Chrome proxy policy in %s (activeProxy=%q)", filepath.Join(dir, ChromeManagedPolicyFilename), expectedProxy)
		}
	}

	reconcileFile(baseDir, rootExpected)

	entries, err := os.ReadDir(baseDir)
	if err != nil {
		if !os.IsNotExist(err) {
			ok = false
		}
		return ok
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name != store.StandaloneNamespace && !strings.HasPrefix(name, "ns-") {
			continue
		}
		reconcileFile(filepath.Join(baseDir, name), activeByDir[name])
	}
	return ok
}

func reconcileChromePolicyProxyFile(dir, filename, expectedProxy string) (bool, error) {
	path := filepath.Join(dir, filename)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var pol map[string]any
	if err := json.Unmarshal(raw, &pol); err != nil {
		return false, err
	}
	if pol == nil {
		pol = make(map[string]any)
	}

	cleanExpected := strings.TrimSpace(expectedProxy)
	if cleanExpected == "" {
		_, hasProxy := pol["ProxySettings"]
		_, hasQuic := pol["QuicAllowed"]
		_, hasWebRTC := pol["WebRtcIPHandling"]
		if !hasProxy && !hasQuic && !hasWebRTC {
			return false, nil
		}
		delete(pol, "ProxySettings")
		delete(pol, "QuicAllowed")
		delete(pol, "WebRtcIPHandling")
	} else {
		matches := false
		if ps, ok := pol["ProxySettings"].(map[string]any); ok {
			mode, _ := ps["ProxyMode"].(string)
			srv, _ := ps["ProxyServer"].(string)
			quic, quicOK := pol["QuicAllowed"].(bool)
			webrtc, _ := pol["WebRtcIPHandling"].(string)
			if mode == "fixed_servers" && srv == cleanExpected && quicOK && !quic && webrtc == "disable_non_proxied_udp" {
				matches = true
			}
		}
		if matches {
			return false, nil
		}
		pol["ProxySettings"] = map[string]any{
			"ProxyMode":   "fixed_servers",
			"ProxyServer": cleanExpected,
		}
		pol["QuicAllowed"] = false
		pol["WebRtcIPHandling"] = "disable_non_proxied_udp"
	}

	if err := store.WriteChromeManagedPolicyMapAtomic(dir, filename, pol); err != nil {
		return false, err
	}
	return true, nil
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
