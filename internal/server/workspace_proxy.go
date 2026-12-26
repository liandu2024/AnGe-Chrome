package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxybridge"
	"ange-chrome/internal/store"
)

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

func detectPoolBridgeListenAddr() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "127.0.0.1:0"
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		if v4 := ipNet.IP.To4(); v4 != nil && v4.IsPrivate() {
			return net.JoinHostPort(v4.String(), "0")
		}
	}
	return "127.0.0.1:0"
}

func (s *Server) initProxyBridge(deps Dependencies) {
	gatewayHost := "127.0.0.1"
	listenAddr := "127.0.0.1:0"
	if s.pool != nil {
		gatewayHost = strings.TrimSpace(s.cfg.GatewayContainer)
		if gatewayHost == "" {
			gatewayHost = "ange-chrome-gateway"
		}
		listenAddr = detectPoolBridgeListenAddr()
	}

	var selfPorts []int
	if p := extractListenPort(s.cfg.Listen); p > 0 {
		selfPorts = append(selfPorts, p)
	}
	if p := extractListenPort(s.cfg.TLSListen); p > 0 {
		selfPorts = append(selfPorts, p)
	}

	s.proxyBridge = proxybridge.NewManager(proxybridge.Options{
		GatewayHost: gatewayHost,
		ListenAddr:  listenAddr,
		SelfPorts:   selfPorts,
		ListenFunc:  deps.ProxyBridgeListenFn,
		DialContext: deps.ProxyBridgeDialFn,
		HasActiveWS: s.namespaceHasActiveWS,
		OnExpire: func(ns string) {
			_ = s.syncNamespaceChromePolicy(ns)
		},
	})
	if s.pool != nil {
		s.pool.SetNamespaceProxyLookup(s.activeNamespaceLocalProxy)
	}
}

// Close releases background proxy bridge listeners and workspace telemetry collectors.
func (s *Server) Close() {
	if s == nil {
		return
	}
	if s.proxyBridge != nil {
		s.proxyBridge.Close()
	}
	if s.cdp != nil {
		stopTelemetryIfPresent(s.cdp)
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
		_ = s.syncNamespaceChromePolicy(ns)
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
		if err := s.syncNamespaceChromePolicy(ns); err != nil {
			s.proxyBridge.Unbind(ns)
			_ = s.syncNamespaceChromePolicy(ns)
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
	if err := s.syncNamespaceChromePolicy(ns); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "proxy_policy_sync_failed"})
		return
	}

	if wasBound {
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
