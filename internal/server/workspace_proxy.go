package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxybridge"
	"ange-chrome/internal/store"
)

const proxyPolicyPeriodicReconcileInterval = 30 * time.Second

type cdpNetworkCacheFlusher interface {
	FlushNetworkCacheBestEffort(ctx context.Context) error
}

func extractListenPort(addr string) int {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return 0
	}
	_, portStr, err := net.SplitHostPort(trimmed)
	if err != nil {
		return 0
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return 0
	}
	return p
}

func isUsableBridgeUnicastIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	return true
}

func localUnicastInterfacePrefixes() []netip.Prefix {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	seen := make(map[netip.Addr]struct{})
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil {
			continue
		}
		parsed, ok := netip.AddrFromSlice(ipNet.IP)
		if !ok {
			continue
		}
		unmapped := parsed.Unmap()
		if !isUsableBridgeUnicastIP(unmapped) {
			continue
		}
		if _, dup := seen[unmapped]; dup {
			continue
		}
		seen[unmapped] = struct{}{}
		ones, _ := ipNet.Mask.Size()
		if ipNet.IP.To4() != nil && len(ipNet.Mask) == 16 {
			ones -= 96
		}
		if ones < 0 {
			ones = unmapped.BitLen()
		}
		if pref := netip.PrefixFrom(unmapped, ones); pref.IsValid() {
			out = append(out, pref)
		}
	}
	return out
}

func lookupGatewayHostIPs(host string) []netip.Addr {
	clean := strings.TrimSpace(host)
	if clean == "" {
		return nil
	}
	if ip, err := netip.ParseAddr(strings.Trim(clean, "[]")); err == nil {
		if isUsableBridgeUnicastIP(ip) {
			return []netip.Addr{ip.Unmap()}
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", clean)
	if err != nil || len(ips) == 0 {
		return nil
	}
	out := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		if isUsableBridgeUnicastIP(ip) {
			out = append(out, ip.Unmap())
		}
	}
	return out
}

// selectPoolBridgeListenAddr chooses the TCP bind address and optional client-subnet allowlist for pool mode.
// Unlike net.IP.IsPrivate(), it supports any non-RFC1918 Docker bridge subnet (such as 172.0.19.0/24 or 100.64.0.0/10),
// prefers the gateway's exact PoolNetwork endpoint when multi-homed, and falls back to ":0" (never "127.0.0.1:0")
// whenever multiple interfaces exist or exact network discovery is unavailable.
func selectPoolBridgeListenAddr(
	poolNetIPs []netip.Addr,
	poolPrefixes []netip.Prefix,
	dnsIPs []netip.Addr,
	ifacePrefixes []netip.Prefix,
) (listenAddr string, allowedPrefixes []netip.Prefix) {
	localIPs := make([]netip.Addr, 0, len(ifacePrefixes))
	localPrefixByIP := make(map[netip.Addr]netip.Prefix, len(ifacePrefixes))
	for _, pref := range ifacePrefixes {
		if !pref.IsValid() {
			continue
		}
		ip := pref.Addr().Unmap()
		if !isUsableBridgeUnicastIP(ip) {
			continue
		}
		if _, dup := localPrefixByIP[ip]; dup {
			continue
		}
		localPrefixByIP[ip] = pref.Masked()
		localIPs = append(localIPs, ip)
	}

	dedupCleanPrefixes := func(in []netip.Prefix) []netip.Prefix {
		var out []netip.Prefix
		seen := make(map[netip.Prefix]struct{}, len(in))
		for _, p := range in {
			if !p.IsValid() {
				continue
			}
			m := netip.PrefixFrom(p.Addr().Unmap(), p.Bits()).Masked()
			if !m.IsValid() {
				continue
			}
			if _, dup := seen[m]; !dup {
				seen[m] = struct{}{}
				out = append(out, m)
			}
		}
		return out
	}

	filterToLocal := func(candidates []netip.Addr) ([]netip.Addr, []netip.Prefix) {
		var matched []netip.Addr
		var prefixes []netip.Prefix
		seen := make(map[netip.Addr]struct{}, len(candidates))
		for _, raw := range candidates {
			ip := raw.Unmap()
			if !isUsableBridgeUnicastIP(ip) {
				continue
			}
			if _, dup := seen[ip]; dup {
				continue
			}
			if len(localPrefixByIP) > 0 {
				pref, ok := localPrefixByIP[ip]
				if !ok {
					continue
				}
				prefixes = append(prefixes, pref)
			}
			seen[ip] = struct{}{}
			matched = append(matched, ip)
		}
		return matched, dedupCleanPrefixes(prefixes)
	}

	// 1. Prefer gateway's exact PoolNetwork endpoint(s) from Docker ContainerInspect.
	if matched, localMatchedPrefs := filterToLocal(poolNetIPs); len(matched) > 0 {
		allowed := dedupCleanPrefixes(poolPrefixes)
		if len(allowed) == 0 {
			allowed = localMatchedPrefs
		}
		if len(matched) == 1 {
			return net.JoinHostPort(matched[0].String(), "0"), allowed
		}
		return ":0", allowed
	}

	// 2. Fallback to Docker embedded DNS resolution of gatewayHost intersected with local interfaces.
	if matched, matchedPrefs := filterToLocal(dnsIPs); len(matched) > 0 {
		if len(matched) == 1 {
			return net.JoinHostPort(matched[0].String(), "0"), matchedPrefs
		}
		return ":0", matchedPrefs
	}

	// 3. Fallback to local non-loopback unicast interfaces (supporting any subnet, including 172.0.19.0/24).
	if len(localIPs) == 1 {
		return net.JoinHostPort(localIPs[0].String(), "0"), nil
	}
	return ":0", nil
}

func (s *Server) initProxyBridge(deps Dependencies) {
	gatewayHost := "127.0.0.1"
	listenAddr := "127.0.0.1:0"
	var allowedPrefixes []netip.Prefix
	if s.pool != nil {
		gatewayHost = strings.TrimSpace(s.cfg.GatewayContainer)
		if gatewayHost == "" {
			gatewayHost = "ange-chrome-gateway"
		}
		poolIPs, poolPrefixes := s.pool.GatewayPoolNetworkAddrs()
		var dnsIPs []netip.Addr
		if len(poolIPs) == 0 {
			dnsIPs = lookupGatewayHostIPs(gatewayHost)
		}
		listenAddr, allowedPrefixes = selectPoolBridgeListenAddr(poolIPs, poolPrefixes, dnsIPs, localUnicastInterfacePrefixes())
	}

	var selfPorts []int
	if p := extractListenPort(s.cfg.Listen); p > 0 {
		selfPorts = append(selfPorts, p)
	}
	if p := extractListenPort(s.cfg.TLSListen); p > 0 {
		selfPorts = append(selfPorts, p)
	}

	s.proxyBridge = proxybridge.NewManager(proxybridge.Options{
		GatewayHost:           gatewayHost,
		ListenAddr:            listenAddr,
		SelfPorts:             selfPorts,
		AllowedClientPrefixes: allowedPrefixes,
		SweepInterval:         deps.ProxyBridgeSweepInterval,
		Now:                   deps.ProxyBridgeNow,
		ListenFunc:            deps.ProxyBridgeListenFn,
		DialContext:           deps.ProxyBridgeDialFn,
		HasActiveWS:           s.namespaceHasActiveWS,
		OnExpire: func(ns string) {
			_ = s.syncNamespaceChromePolicyAfterProxyChange(ns, "lease_expired")
			go s.flushNamespaceNetworkCacheBestEffort(ns)
		},
		OnSweep: s.onProxyBridgeSweep,
	})
	if s.pool != nil {
		s.pool.SetNamespaceProxyLookup(s.activeNamespaceLocalProxy)
		s.pool.SetNamespacePolicySync(s.syncNamespaceChromePolicy)
		s.pool.SetNamespaceSleepHook(s.cleanupNamespaceProxyIfIdle)
	} else if s.mgr != nil {
		s.mgr.SetOnSleep(s.cleanupLegacyProxiesIfIdle)
	}
}

// Close releases background proxy bridge listeners, clears their Chrome proxy policies,
// and stops workspace telemetry collectors.
func (s *Server) Close() {
	if s == nil {
		return
	}
	if s.proxyBridge != nil {
		closedNS := s.proxyBridge.Close()
		for _, ns := range closedNS {
			_ = s.syncNamespaceChromePolicyAfterProxyChange(ns, "server_shutdown")
		}
	}
	if s.cdp != nil {
		stopTelemetryIfPresent(s.cdp)
	}
}

func (s *Server) syncNamespaceChromePolicyAfterProxyChange(namespace, reason string) error {
	ns := strings.ToLower(strings.TrimSpace(namespace))
	if ns == "" {
		ns = store.StandaloneNamespace
	}
	// Publish results in the same order as the policy writes. An earlier
	// success must not clear a newer failure from the retry queue.
	s.policySyncMu.Lock()
	err := s.syncNamespaceChromePolicyLocked(ns)
	s.pendingProxySyncMu.Lock()
	if s.pendingProxySyncNS == nil {
		s.pendingProxySyncNS = make(map[string]struct{})
	}
	if err != nil {
		s.pendingProxySyncNS[ns] = struct{}{}
	} else {
		delete(s.pendingProxySyncNS, ns)
	}
	s.pendingProxySyncMu.Unlock()
	s.policySyncMu.Unlock()
	if err != nil {
		log.Printf("[ange-chrome] warning: failed to sync Chrome proxy policy for namespace %q (%s): %v", ns, reason, err)
	}
	return err
}

func (s *Server) clearPendingProxyPolicySync(namespace string) {
	ns := strings.ToLower(strings.TrimSpace(namespace))
	if ns == "" {
		ns = store.StandaloneNamespace
	}
	s.pendingProxySyncMu.Lock()
	delete(s.pendingProxySyncNS, ns)
	s.pendingProxySyncMu.Unlock()
}

func (s *Server) onProxyBridgeSweep() {
	if s == nil {
		return
	}
	s.pendingProxySyncMu.Lock()
	pending := make([]string, 0, len(s.pendingProxySyncNS))
	for ns := range s.pendingProxySyncNS {
		pending = append(pending, ns)
	}
	now := time.Now()
	needPeriodicReconcile := len(pending) > 0 || s.lastProxyReconcile.IsZero() || now.Sub(s.lastProxyReconcile) >= proxyPolicyPeriodicReconcileInterval
	if needPeriodicReconcile {
		s.lastProxyReconcile = now
	}
	s.pendingProxySyncMu.Unlock()

	for _, ns := range pending {
		_ = s.syncNamespaceChromePolicyAfterProxyChange(ns, "sweep_retry")
	}
	if needPeriodicReconcile {
		s.reconcileStaleChromeProxyPolicies()
	}
}

func (s *Server) flushNamespaceNetworkCacheBestEffort(namespace string) {
	if s == nil {
		return
	}
	if s.pool != nil {
		inspectors := s.pool.ReadyCDPInspectorsByNamespace(namespace)
		for _, insp := range inspectors {
			if flusher, ok := insp.(cdpNetworkCacheFlusher); ok {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = flusher.FlushNetworkCacheBestEffort(ctx)
				cancel()
			}
		}
		return
	}
	if s.mgr != nil && s.mgr.State() == lifecycle.StateReady && s.cdp != nil {
		if flusher, ok := s.cdp.(cdpNetworkCacheFlusher); ok {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = flusher.FlushNetworkCacheBestEffort(ctx)
			cancel()
		}
	}
}

func (s *Server) namespaceHasActiveWS(namespace string) bool {
	if s.pool != nil {
		return s.pool.NamespaceHasActiveWS(namespace)
	}
	if s.mgr == nil {
		return false
	}
	return s.mgr.Status().ActiveWS > 0
}

func (s *Server) namespaceHasActiveWorkspaces(namespace string) bool {
	if s.pool != nil {
		return s.pool.NamespaceHasActiveWorkspaces(namespace)
	}
	if s.mgr == nil {
		return false
	}
	st := s.mgr.State()
	return st == lifecycle.StateReady || st == lifecycle.StateWaking || st == lifecycle.StateDraining
}

func (s *Server) cleanupNamespaceProxyIfIdle(namespace string) {
	if s == nil || s.proxyBridge == nil {
		return
	}
	ns := strings.ToLower(strings.TrimSpace(namespace))
	if ns == "" {
		ns = store.StandaloneNamespace
	}
	if s.namespaceHasActiveWorkspaces(ns) {
		return
	}
	if s.proxyBridge.Unbind(ns) {
		_ = s.syncNamespaceChromePolicyAfterProxyChange(ns, "workspace_idle")
	}
}

func (s *Server) cleanupLegacyProxiesIfIdle() {
	if s == nil || s.pool != nil || s.proxyBridge == nil {
		return
	}
	if s.namespaceHasActiveWorkspaces(store.StandaloneNamespace) {
		return
	}
	for ns := range s.proxyBridge.ActiveLocalProxies() {
		if s.proxyBridge.Unbind(ns) {
			_ = s.syncNamespaceChromePolicyAfterProxyChange(ns, "legacy_workspace_idle")
		}
	}
}

func (s *Server) withAPIAuthMethods(methods []string, next http.HandlerFunc, requiredScopes ...string) http.HandlerFunc {
	allowed := make(map[string]bool, len(methods))
	for _, m := range methods {
		allowed[m] = true
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !allowed[r.Method] {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		ip := auth.ClientIP(r, s.cfg.TrustProxy)

		token, ok := auth.ExtractBearerToken(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}

		vk, err := s.store.VerifyBearerKey(token, ip, requiredScopes...)
		if err != nil {
			var scopeErr *store.InsufficientScopeError
			if errors.As(err, &scopeErr) {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error":         "insufficient_scope",
					"requiredScope": scopeErr.RequiredScope,
					"message":       fmt.Sprintf("API key lacks required scope %q", scopeErr.RequiredScope),
				})
				return
			}
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}

		ctx := context.WithValue(r.Context(), ctxKeyVerifiedCaller{}, vk)
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) handleAPIWorkspacesProxy(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPut:
		s.handleAPIWorkspacesProxyPut(w, r)
	case http.MethodDelete:
		s.handleAPIWorkspacesProxyDelete(w, r)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
	}
}

func (s *Server) handleAPIWorkspacesProxyPut(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID       string `json:"userId"`
		OperatorID   string `json:"operatorId"`
		ProxyServer  string `json:"proxyServer"`
		TTLSec       int    `json:"ttlSec"`
		AllowPrivate bool   `json:"allowPrivate"`
		VerifyOnly   bool   `json:"verifyOnly"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json", "message": err.Error()})
		return
	}

	vk := verifiedCallerFromCtx(r.Context())
	ns := vk.EffectiveNamespace()

	upstreamURL, redactedUpstream, err := cdp.ValidateWorkspaceUpstreamProxy(body.ProxyServer, nil)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":      false,
			"error":   "invalid_proxy_server",
			"message": err.Error(),
		})
		return
	}

	if err := s.proxyBridge.VerifyUpstream(r.Context(), upstreamURL); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":       false,
			"error":    "upstream_proxy_unreachable",
			"upstream": redactedUpstream,
			"message":  err.Error(),
		})
		return
	}

	if body.VerifyOnly {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"verified": true,
			"upstream": redactedUpstream,
		})
		return
	}

	// Verification can block on the upstream. Recheck the issuer and policy
	// before committing a binding, serialized with key revocation.
	s.keyMutationMu.Lock()
	defer s.keyMutationMu.Unlock()
	if !s.store.ActiveIssuer(vk.ID, ns) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	pol := s.effectivePolicy(ns)
	if body.AllowPrivate && !pol.AllowPrivateURLs {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"ok":      false,
			"error":   "private_urls_forbidden",
			"message": "allowPrivate is disallowed by effective policy (ALLOW_PRIVATE_URLS=false)",
		})
		return
	}
	effectiveAllowPrivate := body.AllowPrivate && pol.AllowPrivateURLs

	var ttl time.Duration
	if body.TTLSec > 0 {
		ttl = time.Duration(min(body.TTLSec, int(proxybridge.MaxLeaseTTL/time.Second))) * time.Second
	}
	localProxy, expSec, changed, err := s.proxyBridge.BindOrRenew(ns, upstreamURL, ttl, effectiveAllowPrivate)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"ok":      false,
			"error":   "proxy_bridge_bind_failed",
			"message": err.Error(),
		})
		return
	}

	if changed {
		if err := s.syncNamespaceChromePolicyAfterProxyChange(ns, "proxy_bind"); err != nil {
			s.proxyBridge.Unbind(ns)
			_ = s.syncNamespaceChromePolicyAfterProxyChange(ns, "proxy_bind_rollback")
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "proxy_policy_sync_failed"})
			return
		}

		// Best-effort flush browser network cache if the target workspace is currently READY (never triggers wake).
		if rt, snap, rtErr := s.primaryStatusForCaller(vk, firstNonEmptyString(body.UserID, body.OperatorID)); rtErr == nil && snap.State == lifecycle.StateReady && rt != nil && rt.cdp != nil {
			if flusher, ok := rt.cdp.(cdpNetworkCacheFlusher); ok {
				flushCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				_ = flusher.FlushNetworkCacheBestEffort(flushCtx)
				cancel()
			}
		}

		ip := auth.ClientIP(r, s.cfg.TrustProxy)
		s.store.RecordAudit(
			"WORKSPACE_PROXY_BIND",
			store.AuditCategoryControl,
			callerActorName(vk, ""),
			ip,
			fmt.Sprintf("热切工作区代理 [%s] -> %s (TTL=%ds)", ns, redactedUpstream, expSec),
			false,
		)
	} else {
		// Idempotent renewal: verify on-disk policy stays in sync (byte-identical no-op in the normal path).
		if err := s.syncNamespaceChromePolicyAfterProxyChange(ns, "proxy_renew"); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "proxy_policy_sync_failed"})
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"verified":     true,
		"changed":      changed,
		"upstream":     redactedUpstream,
		"localProxy":   localProxy,
		"expiresInSec": expSec,
	})
}

func (s *Server) handleAPIWorkspacesProxyDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID     string `json:"userId"`
		OperatorID string `json:"operatorId"`
	}
	if err := decodeOptionalControlBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json", "message": err.Error()})
		return
	}

	vk := verifiedCallerFromCtx(r.Context())
	ns := vk.EffectiveNamespace()
	s.keyMutationMu.Lock()
	defer s.keyMutationMu.Unlock()
	if !s.store.ActiveIssuer(vk.ID, ns) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	wasBound := s.proxyBridge.Unbind(ns)
	if err := s.syncNamespaceChromePolicyAfterProxyChange(ns, "proxy_unbind"); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "proxy_policy_sync_failed"})
		return
	}

	if wasBound {
		s.flushNamespaceNetworkCacheBestEffort(ns)
		ip := auth.ClientIP(r, s.cfg.TrustProxy)
		s.store.RecordAudit(
			"WORKSPACE_PROXY_UNBIND",
			store.AuditCategoryControl,
			callerActorName(vk, ""),
			ip,
			fmt.Sprintf("解绑工作区代理 [%s] 并恢复直连策略", ns),
			false,
		)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
	})
}

func firstNonEmptyString(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}
