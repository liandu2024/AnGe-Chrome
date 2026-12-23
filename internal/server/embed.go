package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/store"
)

// GatewayCapabilities declares feature negotiation tokens exposed via GET /api/v1/whoami and GET /api/v1/health.
var GatewayCapabilities = []string{
	"workspace_proxy_v1",
	"cdp_telemetry_v1",
	"embed_proxy_v1",
	"workspace_reset_v1",
}

type ctxKeyEmbedSession struct{}

type embedSessionContext struct {
	Prefix      string
	Profile     string
	Namespace   string
	Claims      *auth.SessionClaims
	VerifiedKey *store.VerifiedKey
}

func embedContextFromRequest(r *http.Request) *embedSessionContext {
	if r == nil {
		return nil
	}
	ec, _ := r.Context().Value(ctxKeyEmbedSession{}).(*embedSessionContext)
	return ec
}

func embedPrefixFromRequest(r *http.Request) string {
	if ec := embedContextFromRequest(r); ec != nil {
		return ec.Prefix
	}
	return ""
}

func normalizeSessionProfile(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "troubleshoot") {
		return "troubleshoot"
	}
	return ""
}

func (s *Server) embedIsTroubleshootProfile(r *http.Request) bool {
	if r == nil {
		return false
	}
	if ec := embedContextFromRequest(r); ec != nil {
		return ec.Prefix != "" || strings.EqualFold(ec.Profile, "troubleshoot")
	}
	if s != nil && s.sess != nil {
		if claims, err := s.sess.VerifyRequest(r); err == nil && claims != nil {
			return strings.EqualFold(claims.Profile, "troubleshoot")
		}
	}
	return false
}

func applyTroubleshootStreamSettings(in store.StreamSettings) store.StreamSettings {
	out := in
	out.Preset = "troubleshoot"
	out.Framerate = 15
	out.VideoBitrateMbps = 2
	out.VideoCRF = 26
	out.UsePaintOver = true
	out.PaintOverCRF = 14
	if out.Revision <= 0 {
		out.Revision = 915
	} else {
		out.Revision = out.Revision*1000 + 915
	}
	return out
}

func buildFrameAncestorsCSP(origins []string) string {
	if len(origins) == 0 {
		return "frame-ancestors 'none'"
	}
	parts := make([]string, 0, len(origins)+1)
	parts = append(parts, "'self'")
	for _, orig := range origins {
		trimmed := strings.TrimSpace(orig)
		if trimmed == "" || strings.EqualFold(trimmed, "'self'") {
			continue
		}
		parts = append(parts, trimmed)
	}
	return "frame-ancestors " + strings.Join(parts, " ")
}

func (s *Server) namespaceAllowsCrossSiteEmbed(namespace string) bool {
	pol := s.effectivePolicy(namespace)
	return len(pol.FrameAncestors) > 0
}

func (s *Server) applyNamespaceFrameAncestorsHeader(w http.ResponseWriter, namespace string) bool {
	pol := s.effectivePolicy(namespace)
	if len(pol.FrameAncestors) == 0 {
		return false
	}
	w.Header().Del("X-Frame-Options")
	w.Header().Set("Content-Security-Policy", buildFrameAncestorsCSP(pol.FrameAncestors))
	return true
}

func (s *Server) prefixInternalRedirectPath(r *http.Request, target string) string {
	pref := embedPrefixFromRequest(r)
	if pref == "" || !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") {
		return target
	}
	if target == pref || strings.HasPrefix(target, pref+"/") {
		return target
	}
	if target == "/" {
		return pref + "/"
	}
	return pref + target
}

func (s *Server) redirectBrowser(w http.ResponseWriter, r *http.Request, target string, status int) {
	loc := s.prefixInternalRedirectPath(r, target)
	if strings.Contains(loc, "/@") {
		// Preserve exact "/@https://..." double-slash shell routes without http.Redirect's path.Clean collapsing.
		w.Header().Set("Location", loc)
		w.WriteHeader(status)
		return
	}
	http.Redirect(w, r, loc, status)
}

func isAdminOrControlAPIPath(urlPath string) bool {
	return urlPath == "/admin" ||
		strings.HasPrefix(urlPath, "/admin/") ||
		urlPath == "/api/v1" ||
		strings.HasPrefix(urlPath, "/api/v1/")
}

// prepareEmbedAndFrameHeaders validates X-AnGe-Embed-* reverse-proxy headers (if present) or applies
// per-namespace AppPolicy.FrameAncestors CSP headers on browser routes.
// Returns (nextReq, true) to continue dispatching, or (nil, false) when an error response has been written.
func (s *Server) prepareEmbedAndFrameHeaders(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")

	if isAdminOrControlAPIPath(r.URL.Path) {
		return r, true
	}

	rawPrefix := strings.TrimSpace(r.Header.Get("X-AnGe-Embed-Prefix"))
	if rawPrefix != "" {
		cleanPrefix, err := store.ValidateEmbedPrefix(rawPrefix)
		if err != nil {
			h.Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_embed_prefix",
				"message": err.Error(),
			})
			return nil, false
		}

		ip := auth.ClientIP(r, s.cfg.TrustProxy)
		if blocked, rem := s.limiter.IsBlocked(ip); blocked {
			retrySec := int(rem.Seconds()) + 1
			h.Set("Retry-After", strconv.Itoa(retrySec))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":         "rate_limited",
				"retryAfterSec": retrySec,
			})
			return nil, false
		}

		var (
			vk      *store.VerifiedKey
			authErr error
		)
		rawSig := strings.TrimSpace(r.Header.Get("X-AnGe-Embed-Sig"))
		if rawSig != "" {
			vk, authErr = s.store.VerifyEmbedHMAC(
				cleanPrefix,
				r.Header.Get("X-AnGe-Embed-Ts"),
				r.Header.Get("X-AnGe-Embed-User"),
				r.Header.Get("X-AnGe-Embed-Key-Id"),
				rawSig,
				ip,
				store.ScopeBrowserLaunch,
			)
		} else if bearerTok, hasBearer := auth.ExtractBearerToken(r); hasBearer {
			vk, authErr = s.store.VerifyBearerKey(bearerTok, ip, store.ScopeBrowserLaunch)
		} else {
			authErr = store.ErrInvalidEmbedAuth
		}

		if authErr != nil {
			var scopeErr *store.InsufficientScopeError
			if errors.As(authErr, &scopeErr) {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error":         "insufficient_scope",
					"requiredScope": scopeErr.RequiredScope,
					"message":       fmt.Sprintf("API key lacks required scope %q", scopeErr.RequiredScope),
				})
				return nil, false
			}
			s.limiter.RecordFailure(ip)
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error": "unauthorized_embed",
			})
			return nil, false
		}

		s.limiter.Reset(ip)

		rawUser := strings.TrimSpace(r.Header.Get("X-AnGe-Embed-User"))
		wsID, err := s.resolveCallerWorkspace(vk, rawUser, "", true)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_user_id",
				"message": err.Error(),
			})
			return nil, false
		}

		requestedUIMode := firstNonEmptyString(
			r.Header.Get("X-AnGe-Embed-Ui-Mode"),
			r.URL.Query().Get("uiMode"),
		)
		uiMode, err := s.resolveCallerUIMode(wsID.Namespace, requestedUIMode)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_ui_mode",
				"message": err.Error(),
			})
			return nil, false
		}

		_, _ = s.store.EnsureWorkspace(wsID, uiMode)

		now := time.Now()
		embedProf := normalizeSessionProfile(r.Header.Get("X-AnGe-Embed-Profile"))
		claims := &auth.SessionClaims{
			SID:          "embed:" + vk.ID + ":" + wsID.WorkspaceKey,
			OperatorID:   wsID.UserID,
			WorkspaceKey: wsID.WorkspaceKey,
			Namespace:    wsID.Namespace,
			UserID:       wsID.UserID,
			UIMode:       uiMode,
			Profile:      embedProf,
			IssuedAt:     now.Unix(),
			IssuedAtNano: now.UnixNano(),
			ExpiresAt:    now.Add(time.Hour).Unix(),
		}

		h.Del("X-Frame-Options")
		h.Set("Content-Security-Policy", "frame-ancestors 'self'")

		ec := &embedSessionContext{
			Prefix:      cleanPrefix,
			Profile:     embedProf,
			Namespace:   wsID.Namespace,
			Claims:      claims,
			VerifiedKey: vk,
		}
		ctx := context.WithValue(r.Context(), ctxKeyEmbedSession{}, ec)
		return r.WithContext(ctx), true
	}

	// Cross-origin iframe mode: if request carries a valid browser session cookie whose namespace
	// configured AppPolicy.FrameAncestors, replace X-Frame-Options: DENY with CSP frame-ancestors.
	if claims, err := s.verifyBrowserSession(nil, r); err == nil && claims != nil {
		ns := strings.TrimSpace(claims.Namespace)
		if ns == "" && strings.Contains(claims.WorkspaceKey, "/") {
			ns = strings.SplitN(claims.WorkspaceKey, "/", 2)[0]
		}
		if ns != "" {
			s.applyNamespaceFrameAncestorsHeader(w, ns)
		}
	}
	return r, true
}
