package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/store"
	"ange-chrome/internal/web"
)

const (
	AdminCSRFHeader    = "X-AnGe-Admin"
	RevealMaskAfterSec = 30
	RevealMaxPerMinute = 20
)

func (s *Server) registerAdminRoutes() {
	// Admin API endpoints (strictly ange_chrome_admin_sid + double CSRF, never Bearer API Key)
	s.mux.HandleFunc("/admin/api/bootstrap", s.handleAdminBootstrap)
	s.mux.HandleFunc("/admin/api/setup", s.handleAdminSetup)
	s.mux.HandleFunc("/admin/api/login", s.handleAdminLogin)
	s.mux.HandleFunc("/admin/api/logout", s.withAdminAuth(s.handleAdminLogout))

	s.mux.HandleFunc("/admin/api/overview", s.withAdminAuth(s.handleAdminOverview))
	s.mux.HandleFunc("/admin/api/browser/launch", s.withAdminAuth(s.handleAdminBrowserLaunch))
	s.mux.HandleFunc("/admin/api/browser/wake", s.withAdminAuth(s.handleAdminBrowserWake))
	s.mux.HandleFunc("/admin/api/browser/sleep", s.withAdminAuth(s.handleAdminBrowserSleep))
	s.mux.HandleFunc("/admin/api/browser/keepalive", s.withAdminAuth(s.handleAdminBrowserKeepAlive))
	s.mux.HandleFunc("/admin/api/browser/open", s.withAdminAuth(s.handleAdminBrowserOpen))

	// Multi-workspace pool management endpoints (both /{slug}/{action} REST subroutes and legacy body routes)
	s.mux.HandleFunc("/admin/api/workspaces/wake", s.withAdminAuth(s.handleAdminWorkspaceWake))
	s.mux.HandleFunc("/admin/api/workspaces/sleep", s.withAdminAuth(s.handleAdminWorkspaceSleep))
	s.mux.HandleFunc("/admin/api/workspaces/revoke", s.withAdminAuth(s.handleAdminWorkspaceRevoke))
	s.mux.HandleFunc("/admin/api/workspaces/cleanup", s.withAdminAuth(s.handleAdminWorkspaceCleanup))
	s.mux.HandleFunc("/admin/api/workspaces/", s.withAdminAuth(s.handleAdminWorkspaceSubroute))

	s.mux.HandleFunc("/admin/api/keys", s.withAdminAuth(s.handleAdminKeysRoot))
	s.mux.HandleFunc("/admin/api/keys/env-policy", s.withAdminAuth(s.handleAdminKeysEnvPolicy))
	s.mux.HandleFunc("/admin/api/keys/", s.withAdminAuth(s.handleAdminKeySubroute))

	s.mux.HandleFunc("/admin/api/probe", s.withAdminAuth(s.handleAdminProbe))

	s.mux.HandleFunc("/admin/api/settings", s.withAdminAuth(s.handleAdminSettings))
	s.mux.HandleFunc("/admin/api/settings/password", s.withAdminAuth(s.handleAdminChangePassword))
	s.mux.HandleFunc("/admin/api/updates", s.withAdminAuth(s.handleAdminUpdates))
	s.mux.HandleFunc("/admin/api/updates/settings", s.withAdminAuth(s.handleAdminUpdatesSettings))
	s.mux.HandleFunc("/admin/api/updates/check", s.withAdminAuth(s.handleAdminUpdatesCheck))
	s.mux.HandleFunc("/admin/api/updates/chrome/apply", s.withAdminAuth(s.handleAdminUpdatesChromeApply))
	s.mux.HandleFunc("/admin/api/fonts", s.withAdminAuth(s.handleAdminFonts))
	s.mux.HandleFunc("/admin/api/fonts/upload", s.withAdminAuth(s.handleAdminFontsUpload))
	s.mux.HandleFunc("/admin/api/fonts/custom", s.withAdminAuth(s.handleAdminFontsCustomDelete))
	s.mux.HandleFunc("/admin/api/audit", s.withAdminAuth(s.handleAdminAudit))
	s.mux.HandleFunc("/admin/api/about/site-icon/", s.withAdminAuth(s.handleAdminAboutSiteIcon))
	s.mux.HandleFunc("/admin/api/extensions/", s.withAdminAuth(s.handleAdminExtensionIcon))

	// Catch-all for unknown /admin/api/* paths -> 404 JSON (never fall through to SPA HTML or stream proxy)
	s.mux.HandleFunc("/admin/api/", s.withAdminAuth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
	}))

	// Embedded Admin Console SPA & native ESM/CSS assets
	s.mux.HandleFunc("/admin", web.ServeAdmin)
	s.mux.HandleFunc("/admin/", web.ServeAdmin)
}

func (s *Server) withAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")

		// Explicitly forbid any Bearer API key from accessing /admin/api/*
		if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error":   "admin_session_required",
				"message": "API keys are not permitted on /admin/api/* endpoints",
			})
			return
		}

		if !s.store.Initialized() {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error":   "setup_required",
				"message": "admin console password has not been initialized yet",
			})
			return
		}

		if _, err := s.adminSess.VerifyRequest(r, s.store.PwdVer()); err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error":   "admin_session_required",
				"message": "valid admin session cookie is required",
			})
			return
		}

		if isMutatingMethod(r.Method) {
			if code, msg, ok := verifyAdminCSRF(r, s.cfg != nil && s.cfg.TrustProxy); !ok {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error":   code,
					"message": msg,
				})
				return
			}
		}

		// Keep the last-key check and namespace cleanup serialized with new
		// key assignments and policy writes, including environment key changes.
		if isMutatingMethod(r.Method) && (strings.HasPrefix(r.URL.Path, "/admin/api/keys") ||
			(strings.HasPrefix(r.URL.Path, "/admin/api/workspaces/") && strings.HasSuffix(strings.TrimRight(r.URL.Path, "/"), "/delete"))) {
			s.keyMutationMu.Lock()
			defer s.keyMutationMu.Unlock()
		}
		next(w, r)
	}
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

func verifyAdminCSRF(r *http.Request, trustProxy bool) (string, string, bool) {
	if strings.TrimSpace(r.Header.Get(AdminCSRFHeader)) != "1" {
		return "csrf_header_required", "missing required X-AnGe-Admin: 1 header", false
	}
	var trustedFwdHost string
	if trustProxy {
		if rawFwd := r.Header.Get("X-Forwarded-Host"); rawFwd != "" {
			first := strings.TrimSpace(strings.Split(rawFwd, ",")[0])
			if first != "" && !strings.ContainsAny(first, " \t\r\n/@\\") {
				trustedFwdHost = first
			}
		}
	}
	matchesGatewayHost := func(candidateHost string) bool {
		if candidateHost == "" {
			return false
		}
		if strings.EqualFold(candidateHost, r.Host) {
			return true
		}
		return trustedFwdHost != "" && strings.EqualFold(candidateHost, trustedFwdHost)
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !matchesGatewayHost(u.Host) {
			return "csrf_origin_mismatch", "request Origin does not match gateway Host", false
		}
		return "", "", true
	}
	if referer := strings.TrimSpace(r.Header.Get("Referer")); referer != "" {
		u, err := url.Parse(referer)
		if err != nil || !matchesGatewayHost(u.Host) {
			return "csrf_referer_mismatch", "request Referer does not match gateway Host", false
		}
	}
	return "", "", true
}

func parseAdminWorkspaceTarget(rawKey string) (store.WorkspaceIdentity, error) {
	trimmed := strings.TrimSpace(rawKey)
	if trimmed == "" || trimmed == store.StandaloneWorkspaceKey {
		return store.StandaloneWorkspace(), nil
	}
	parts := strings.SplitN(trimmed, "/", 2)
	if len(parts) != 2 {
		return store.WorkspaceIdentity{}, errors.New("invalid workspaceKey format")
	}
	return store.DeriveWorkspaceIdentity(parts[0], parts[1])
}

func (s *Server) handleAdminBootstrap(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "admin_session_required"})
		return
	}

	initialized := s.store.Initialized()
	authenticated := false
	if initialized {
		if _, err := s.adminSess.VerifyRequest(r, s.store.PwdVer()); err == nil {
			authenticated = true
		}
	}

	payload := map[string]any{
		"initialized":            initialized,
		"authenticated":          authenticated,
		"hasUpdate":              authenticated && s.updater != nil && s.updater.HasAvailableUpdate(),
		"stateless":              s.store.Stateless(),
		"poolEnabled":            s.pool != nil,
		"defaultUiMode":          s.effectiveDefaultUIMode(),
		"maxActiveBrowsers":      s.store.MaxActiveBrowsers(),
		"passwordSource":         s.store.PasswordSource(),
		"standaloneLoginEnabled": s.store.StandaloneLoginEnabled(),
		"uiLang":                 s.store.UILang(),
		"uiRadius":               s.store.UIRadius(),
		"brandName":              web.BrandName,
		"logoPath":               web.BrandLogoPath,
		"logoData":               web.BrandLogoDataURI(),
		"version":                Version,
		"driver":                 s.driverName(),
	}
	if authenticated {
		payload["publicUrl"] = s.cfg.PublicURL
		payload["runtimeOS"] = runtime.GOOS
		payload["runtimeArch"] = runtime.GOARCH
		payload["goVersion"] = runtime.Version()
	}

	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleAdminSetup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "admin_session_required"})
		return
	}
	if code, msg, ok := verifyAdminCSRF(r, s.cfg != nil && s.cfg.TrustProxy); !ok {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": code, "message": msg})
		return
	}

	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}

	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	pwdVer, err := s.store.SetupAdminPassword(body.Password, ip)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrAlreadyInitialized):
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":   "setup_already_completed",
				"message": "管理员口令已完成初始化，请直接登录",
			})
		case errors.Is(err, store.ErrWeakPassword):
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "weak_password",
				"message": "管理员口令长度须在 8 至 128 位之间",
			})
		case errors.Is(err, store.ErrStatelessReadOnly):
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":   "stateless_mode",
				"message": "无状态模式不支持在线初始化落盘，请挂载 /data 卷或配置环境变量",
			})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error":   "setup_failed",
				"message": err.Error(),
			})
		}
		return
	}

	if _, err := s.adminSess.IssueCookie(w, r, pwdVer); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "session_issue_failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"initialized":   true,
		"authenticated": true,
	})
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "admin_session_required"})
		return
	}
	if code, msg, ok := verifyAdminCSRF(r, s.cfg != nil && s.cfg.TrustProxy); !ok {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": code, "message": msg})
		return
	}
	if !s.store.Initialized() {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "setup_required",
			"message": "请先完成首次启动口令初始化",
		})
		return
	}

	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	if blocked, rem := s.limiter.IsBlocked(ip); blocked {
		retrySec := int(rem.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(retrySec))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":         "rate_limited",
			"message":       fmt.Sprintf("登录尝试过多，请在 %d 秒后重试", retrySec),
			"retryAfterSec": retrySec,
		})
		return
	}

	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
		return
	}

	pwdVer, ok := s.store.VerifyAdminPassword(body.Password)
	if !ok {
		s.limiter.RecordFailure(ip)
		s.store.RecordAudit("ADMIN_LOGIN_FAIL", store.AuditCategoryAuth, "管理台登录", ip, "管理员口令校验失败", true)
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error":   "invalid_credentials",
			"message": "管理员口令错误",
		})
		return
	}
	s.limiter.Reset(ip)

	if _, err := s.adminSess.IssueCookie(w, r, pwdVer); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "session_issue_failed"})
		return
	}
	s.store.RecordAudit("ADMIN_LOGIN", store.AuditCategoryAuth, "管理员 Web 会话", ip, "登录 /admin 管理控制台", true)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"authenticated": true,
	})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	s.adminSess.ClearCookie(w, r)
	s.store.RecordAudit("ADMIN_LOGOUT", store.AuditCategoryAuth, "管理员 Web 会话", ip, "退出 /admin 管理控制台", false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}

	var (
		snap       lifecycle.StatusSnapshot
		tabs       = []cdp.TabInfo{}
		poolSum    lifecycle.PoolSummary
		workspaces []lifecycle.WorkspaceSnapshot
		targetName = s.cfg.TargetContainer
	)

	if s.pool != nil {
		standaloneRT, _ := s.resolveWorkspaceRuntime(store.StandaloneWorkspace(), "")
		if standaloneRT != nil {
			snap = standaloneRT.mgr.Status()
			targetName = standaloneRT.id.ContainerName
			if snap.State == lifecycle.StateReady {
				listCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
				if listed, err := standaloneRT.cdp.ListTabs(listCtx); err == nil && listed != nil {
					tabs = listed
				}
				cancel()
			}
		}
		poolSum, workspaces = s.pool.Snapshots()
	} else {
		snap = s.mgr.Status()
		if snap.State == lifecycle.StateReady {
			listCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			if listed, err := s.cdp.ListTabs(listCtx); err == nil && listed != nil {
				tabs = listed
			}
			cancel()
		}
		records := s.store.ListWorkspaces()
		workspaces = make([]lifecycle.WorkspaceSnapshot, 0, len(records))
		for _, rec := range records {
			workspaces = append(workspaces, lifecycle.WorkspaceSnapshot{
				WorkspaceKey:    rec.WorkspaceKey,
				Namespace:       rec.Namespace,
				UserID:          rec.UserID,
				UserName:        rec.UserName,
				SourceName:      rec.SourceName,
				Slug:            rec.Slug,
				ContainerName:   rec.ContainerName,
				UIMode:          rec.UIMode,
				ContainerExists: true,
				RevokedBefore:   rec.RevokedBefore,
				CreatedAt:       rec.CreatedAt,
				Status:          snap,
			})
		}
		activeCount := 0
		if snap.State == lifecycle.StateReady || snap.State == lifecycle.StateWaking || snap.State == lifecycle.StateDraining {
			activeCount = 1
		}
		poolSum = lifecycle.PoolSummary{
			Enabled:           false,
			ActiveBrowsers:    activeCount,
			MaxActiveBrowsers: 1,
			TotalWorkspaces:   len(workspaces),
			TotalActiveWS:     snap.ActiveWS,
			DefaultUIMode:     s.effectiveDefaultUIMode(),
		}
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	keys, envKey := s.store.ListAPIKeys()

	envNotice := "未配置宽泛 .env 主密钥，全部走细粒度后台密钥"
	envOK := true
	if envKey.Configured {
		if envKey.Ignored {
			envNotice = "已忽略 .env 主密钥，仅放行后台细粒度 API Key"
		} else if len(keys) > 0 {
			envNotice = "兼容启用 .env 全权限主密钥（建议迁移后开启忽略 ENV）"
			envOK = false
		} else {
			envNotice = "当前使用 .env 主密钥兼容模式"
		}
	}

	baseline := []map[string]any{
		{
			"id":    "admin_cookie",
			"ok":    true,
			"label": "管理会话独立作用域隔离 (ange_chrome_admin_sid · Path=/admin)",
		},
		{
			"id": "workspace_isolation",
			"ok": true,
			"label": ternaryStr(
				s.pool != nil,
				fmt.Sprintf("两级强制隔离多用户容器池已启用 (最大并发 %d · 默认 %s)", poolSum.MaxActiveBrowsers, poolSum.DefaultUIMode),
				"当前运行于兼容单容器模式 (ANGE_CHROME_POOL_ENABLED=false)",
			),
		},
		{
			"id":    "cdp_shield",
			"ok":    true,
			"label": "DevTools 调试端口反代层 403 硬拦截且容器零宿主机端口暴露",
		},
		{
			"id":    "metadata_block",
			"ok":    true,
			"label": "云元数据网段 169.254.0.0/16 永久硬拦截防 SSRF",
		},
		{
			"id":    "aes_seal",
			"ok":    !s.store.Stateless(),
			"label": ternaryStr(!s.store.Stateless(), "本地封存主密钥 AES-256-GCM (KeyID AAD) 加密落盘正常", "当前运行于显式 Stateless 内存无状态模式"),
		},
		{
			"id":    "env_key",
			"ok":    envOK,
			"label": envNotice,
		},
	}

	wsItems := make([]map[string]any, 0, len(workspaces))
	for _, ws := range workspaces {
		disp := store.ResolveWorkspaceDisplay(ws.Namespace, ws.UserID, ws.SourceName, ws.UserName, keys, envKey)
		item := map[string]any{
			"workspaceKey":    ws.WorkspaceKey,
			"namespace":       ws.Namespace,
			"userId":          ws.UserID,
			"userName":        disp.UserName,
			"userLabel":       disp.UserLabel,
			"sourceType":      disp.SourceType,
			"sourceLabel":     disp.SourceLabel,
			"slug":            ws.Slug,
			"containerName":   ws.ContainerName,
			"uiMode":          ws.UIMode,
			"containerExists": ws.ContainerExists,
			"revokedBefore":   ws.RevokedBefore,
			"createdAt":       ws.CreatedAt,
			"state":           ws.Status.State,
			"activeWs":        ws.Status.ActiveWS,
			"lastActiveAt":    ws.Status.LastActiveAt,
			"idleTimeoutSec":  ws.Status.IdleTimeoutSec,
			"sleepInSec":      ws.Status.SleepInSec,
			"keepAliveUntil":  ws.Status.KeepAliveUntil,
			"lastError":       ws.Status.LastError,
			"status":          ws.Status,
		}
		if len(disp.SourceKeyNames) > 0 {
			item["sourceKeyNames"] = disp.SourceKeyNames
		}
		wsItems = append(wsItems, item)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"version":           Version,
		"driver":            s.driverName(),
		"targetContainer":   targetName,
		"publicUrl":         s.cfg.PublicURL,
		"stateless":         s.store.Stateless(),
		"poolEnabled":       poolSum.Enabled,
		"maxActiveBrowsers": poolSum.MaxActiveBrowsers,
		"activeCount":       poolSum.ActiveBrowsers,
		"defaultUiMode":     poolSum.DefaultUIMode,
		"status":            snap,
		"pool":              poolSum,
		"workspaces":        wsItems,
		"gatewayMemory": map[string]uint64{
			"allocBytes": ms.Alloc,
			"sysBytes":   ms.Sys,
		},
		"activeKeysCount":  s.store.ActiveKeysCount(),
		"tabs":             tabs,
		"recentAudit":      s.store.ListAudit(store.AuditCategoryAll, 6),
		"securityBaseline": baseline,
	})
}

func (s *Server) handleAdminBrowserLaunch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var body struct {
		TargetURL    string `json:"targetUrl"`
		Theme        string `json:"theme"`
		WorkspaceKey string `json:"workspaceKey"`
		UIMode       string `json:"uiMode"`
	}
	if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}

	wsID, err := parseAdminWorkspaceTarget(body.WorkspaceKey)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_workspace_key", "message": err.Error()})
		return
	}

	pol := s.effectivePolicy(wsID.Namespace)
	fallbackMode := pol.DefaultUIMode
	if rec, ok := s.store.GetWorkspace(wsID.WorkspaceKey); ok && rec.UIMode != "" && strings.TrimSpace(body.UIMode) == "" {
		fallbackMode = rec.UIMode
	} else if s.pool == nil && strings.TrimSpace(body.UIMode) == "" && s.legacyImmersiveShellEnabled() {
		// In legacy single-container mode without dynamic container creation, keep immersive shell default when active.
		fallbackMode = store.UIModeImmersive
	}
	uiMode, err := store.NormalizeUIMode(body.UIMode, fallbackMode)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_ui_mode", "message": err.Error()})
		return
	}

	var cleanURL string
	if rawTarget := strings.TrimSpace(body.TargetURL); rawTarget != "" {
		if canon, ok := cdp.CanonicalizeAdminLaunchInternalURL(rawTarget); ok {
			cleanURL = canon
		} else if canon, ok := cdp.CanonicalizeInternalShellURL(rawTarget); ok {
			cleanURL = canon
		} else {
			cleanURL, err = cdp.ValidateTargetURL(rawTarget, pol.AllowPrivateURLs)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_target_url", "message": err.Error()})
				return
			}
		}
	}
	_ = s.syncNamespaceChromePolicy(wsID.Namespace)

	rt, err := s.resolveWorkspaceRuntime(wsID, uiMode)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "workspace_init_failed", "message": err.Error()})
		return
	}

	wakeTarget := cleanURL
	if uiMode == store.UIModeImmersive && s.immersiveEnabledFor(rt.tabs) {
		if store.NormalizeImmersiveMethod(pol.ImmersiveMethod) == store.ImmersiveMethodApp {
			wakeTarget = ""
		} else if rt.mgr.State() == lifecycle.StateReady {
			if s.pool == nil {
				wakeTarget = ""
			} else if inst, ok := s.pool.Get(wsID.WorkspaceKey); ok && inst.UIMode() == store.UIModeImmersive && !s.pool.ContainerNeedsImmersiveRecreate(r.Context(), inst) {
				wakeTarget = ""
			}
		}
	}
	_, reqID, curState, wakeErr := s.triggerWorkspaceWake(r.Context(), wsID, uiMode, "", wakeTarget)
	if wakeErr != nil {
		var capErr *lifecycle.CapacityReachedError
		if errors.As(wakeErr, &capErr) {
			writeCapacityError(w, capErr)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "wake_failed", "message": wakeErr.Error()})
		return
	}

	cleanTheme := auth.NormalizeTheme(body.Theme)
	tk, err := s.tickets.IssueTicket(auth.TicketOptions{
		TargetURL:     cleanURL,
		OperatorID:    "admin",
		WorkspaceKey:  wsID.WorkspaceKey,
		Namespace:     wsID.Namespace,
		UserID:        wsID.UserID,
		UIMode:        uiMode,
		ReqID:         reqID,
		Theme:         cleanTheme,
		WakeTriggered: true,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "ticket_issue_failed"})
		return
	}

	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	detail := fmt.Sprintf("签发 30s 启动票据进入工作区 [%s · %s]", wsID.WorkspaceKey, uiMode)
	if cleanURL != "" {
		detail = fmt.Sprintf("签发 30s 票据进入工作区 [%s · %s] 并打开 %s", wsID.WorkspaceKey, uiMode, sanitizeAuditURL(cleanURL))
	}
	s.store.RecordAudit("TICKET_LAUNCH", store.AuditCategoryControl, "管理员 Web 会话", ip, detail, false)

	launchPath := "/launch?ticket=" + url.QueryEscape(tk.Token)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"state":        curState,
		"workspaceKey": wsID.WorkspaceKey,
		"uiMode":       uiMode,
		"launchUrl":    launchPath,
		"launchPath":   launchPath,
	})
}

func (s *Server) handleAdminBrowserWake(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	wsID := store.StandaloneWorkspace()
	uiMode := s.effectiveDefaultUIMode()
	if rec, ok := s.store.GetWorkspace(wsID.WorkspaceKey); ok && rec.UIMode != "" {
		uiMode = rec.UIMode
	}
	_, reqID, st, err := s.triggerWorkspaceWake(r.Context(), wsID, uiMode, "", "")
	if err != nil {
		var capErr *lifecycle.CapacityReachedError
		if errors.As(err, &capErr) {
			writeCapacityError(w, capErr)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "wake_failed", "message": err.Error()})
		return
	}
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	s.store.RecordAudit("BROWSER_WAKE", store.AuditCategoryControl, "管理员 Web 会话", ip, "手动触发唤醒独立云浏览器容器 "+wsID.WorkspaceKey, false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reqId": reqID, "state": st, "workspaceKey": wsID.WorkspaceKey})
}

func (s *Server) handleAdminBrowserSleep(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	wsID := store.StandaloneWorkspace()
	rt, err := s.resolveWorkspaceRuntime(wsID, "")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	st, err := rt.mgr.SleepNow(r.Context())
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	if err != nil {
		s.store.RecordAudit("BROWSER_SLEEP", store.AuditCategoryControl, "管理员 Web 会话", ip, "立即休眠失败: "+err.Error(), false)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"state": st, "error": err.Error()})
		return
	}
	s.store.RecordAudit("BROWSER_SLEEP", store.AuditCategoryControl, "管理员 Web 会话", ip, "手动执行刷盘优雅停机，进入零内存休眠", false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": st, "workspaceKey": wsID.WorkspaceKey})
}

func (s *Server) handleAdminBrowserKeepAlive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var body struct {
		Minutes      int    `json:"minutes"`
		WorkspaceKey string `json:"workspaceKey"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}
	wsID, err := parseAdminWorkspaceTarget(body.WorkspaceKey)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_workspace_key", "message": err.Error()})
		return
	}
	rt, err := s.resolveWorkspaceRuntime(wsID, "")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	until, err := rt.mgr.SetKeepAlive(body.Minutes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_keepalive", "message": err.Error()})
		return
	}
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	var unixPtr *int64
	if until != nil {
		ts := until.Unix()
		unixPtr = &ts
		s.store.RecordAudit("BROWSER_KEEPALIVE", store.AuditCategoryControl, "管理员 Web 会话", ip, fmt.Sprintf("设置免休眠保活锁 %d 分钟 (%s)", body.Minutes, wsID.WorkspaceKey), false)
	} else {
		s.store.RecordAudit("BROWSER_KEEPALIVE", store.AuditCategoryControl, "管理员 Web 会话", ip, "解除免休眠保活锁 ("+wsID.WorkspaceKey+")", false)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "keepAliveUntil": unixPtr})
}

func (s *Server) handleAdminBrowserOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var body struct {
		URL          string `json:"url"`
		WorkspaceKey string `json:"workspaceKey"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}
	wsID, err := parseAdminWorkspaceTarget(body.WorkspaceKey)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_workspace_key", "message": err.Error()})
		return
	}
	pol := s.effectivePolicy(wsID.Namespace)
	cleanURL, err := cdp.ValidateTargetURL(body.URL, pol.AllowPrivateURLs)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_target_url", "message": err.Error()})
		return
	}

	uiMode := pol.DefaultUIMode
	if rec, ok := s.store.GetWorkspace(wsID.WorkspaceKey); ok && rec.UIMode != "" {
		uiMode = rec.UIMode
	}
	_ = s.syncNamespaceChromePolicy(wsID.Namespace)
	openCtx, cancel := context.WithTimeout(r.Context(), s.cfg.WakingTimeout+15*time.Second)
	defer cancel()

	rt, err := s.ensureWorkspaceAwake(openCtx, wsID, uiMode, "", cleanURL)
	if err != nil {
		var capErr *lifecycle.CapacityReachedError
		if errors.As(err, &capErr) {
			writeCapacityError(w, capErr)
			return
		}
		curSt := lifecycle.StateError
		if rt != nil && rt.mgr != nil {
			curSt = rt.mgr.State()
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":      false,
			"state":   curSt,
			"error":   "open_failed",
			"message": err.Error(),
		})
		return
	}
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	s.store.RecordAudit("BROWSER_OPEN", store.AuditCategoryControl, "管理员 Web 会话", ip, "后台投送打开网址 "+sanitizeAuditURL(cleanURL), false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": rt.mgr.State(), "url": cleanURL, "workspaceKey": wsID.WorkspaceKey})
}

func (s *Server) handleAdminWorkspaceWake(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var body struct {
		WorkspaceKey string `json:"workspaceKey"`
		UIMode       string `json:"uiMode"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}
	wsID, err := parseAdminWorkspaceTarget(body.WorkspaceKey)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_workspace_key", "message": err.Error()})
		return
	}
	fallbackMode := s.effectivePolicy(wsID.Namespace).DefaultUIMode
	if rec, ok := s.store.GetWorkspace(wsID.WorkspaceKey); ok && rec.UIMode != "" {
		fallbackMode = rec.UIMode
	}
	uiMode, err := store.NormalizeUIMode(body.UIMode, fallbackMode)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_ui_mode", "message": err.Error()})
		return
	}
	_ = s.syncNamespaceChromePolicy(wsID.Namespace)

	_, reqID, st, wakeErr := s.triggerWorkspaceWake(r.Context(), wsID, uiMode, "", "")
	if wakeErr != nil {
		var capErr *lifecycle.CapacityReachedError
		if errors.As(wakeErr, &capErr) {
			writeCapacityError(w, capErr)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "wake_failed", "message": wakeErr.Error()})
		return
	}
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	s.store.RecordAudit("BROWSER_WAKE", store.AuditCategoryControl, "管理员 Web 会话", ip, fmt.Sprintf("唤醒工作区容器 %s (%s)", wsID.WorkspaceKey, uiMode), false)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"reqId":        reqID,
		"state":        st,
		"workspaceKey": wsID.WorkspaceKey,
		"uiMode":       uiMode,
	})
}

func (s *Server) handleAdminWorkspaceSleep(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var body struct {
		WorkspaceKey string `json:"workspaceKey"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}
	wsID, err := parseAdminWorkspaceTarget(body.WorkspaceKey)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_workspace_key", "message": err.Error()})
		return
	}
	rt, err := s.resolveWorkspaceRuntime(wsID, "")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	st, err := rt.mgr.SleepNow(r.Context())
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	if err != nil {
		s.store.RecordAudit("BROWSER_SLEEP", store.AuditCategoryControl, "管理员 Web 会话", ip, fmt.Sprintf("休眠工作区 %s 失败: %v", wsID.WorkspaceKey, err), false)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"state": st, "error": err.Error()})
		return
	}
	s.store.RecordAudit("BROWSER_SLEEP", store.AuditCategoryControl, "管理员 Web 会话", ip, "休眠工作区容器 "+wsID.WorkspaceKey, false)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": st, "workspaceKey": wsID.WorkspaceKey})
}

func (s *Server) handleAdminWorkspaceRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var body struct {
		WorkspaceKey string `json:"workspaceKey"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}
	wsID, err := parseAdminWorkspaceTarget(body.WorkspaceKey)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_workspace_key", "message": err.Error()})
		return
	}
	if _, err := s.store.RevokeWorkspaceSessions(wsID); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "revoke_failed", "message": err.Error()})
		return
	}
	closedWS := s.closeWorkspaceWebSockets(wsID.WorkspaceKey)
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	s.store.RecordAudit(
		"session.revoke",
		store.AuditCategoryAuth,
		"管理员 Web 会话",
		ip,
		fmt.Sprintf("后台注销工作区会话 %s (断开活跃连接 %d 个，保留持久化登录态)", wsID.WorkspaceKey, closedWS),
		true,
	)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"workspaceKey": wsID.WorkspaceKey,
		"closedWs":     closedWS,
	})
}

func (s *Server) handleAdminWorkspaceCleanup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var body struct {
		WorkspaceKey string `json:"workspaceKey"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}
	wsID, err := parseAdminWorkspaceTarget(body.WorkspaceKey)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_workspace_key", "message": err.Error()})
		return
	}
	if s.pool == nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "pool_disabled",
			"message": "当前运行于旧单容器模式，不支持移除容器实例",
		})
		return
	}
	if err := s.pool.CleanupWorkspaceContainer(r.Context(), wsID); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "cleanup_failed", "message": err.Error()})
		return
	}
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	s.store.RecordAudit(
		"WORKSPACE_CLEANUP",
		store.AuditCategoryControl,
		"管理员 Web 会话",
		ip,
		fmt.Sprintf("清理工作区容器 %s (%s，持久化数据目录已保留)", wsID.WorkspaceKey, wsID.ContainerName),
		false,
	)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"workspaceKey": wsID.WorkspaceKey,
		"state":        lifecycle.StateSleeping,
	})
}

func (s *Server) resolveAdminWorkspaceBySlug(rawSlug string) (store.WorkspaceIdentity, bool) {
	slug := strings.TrimSpace(rawSlug)
	if slug == "" {
		return store.WorkspaceIdentity{}, false
	}
	if slug == store.StandaloneSlug || slug == store.StandaloneWorkspaceKey {
		return store.StandaloneWorkspace(), true
	}
	if rec, ok := s.store.GetWorkspaceBySlug(slug); ok {
		if id, err := store.DeriveWorkspaceIdentity(rec.Namespace, rec.UserID); err == nil {
			return id, true
		}
	}
	if s.pool != nil {
		_, snaps := s.pool.Snapshots()
		for _, ws := range snaps {
			if ws.Slug == slug {
				if ws.Slug == store.StandaloneSlug || ws.WorkspaceKey == store.StandaloneWorkspaceKey {
					return store.StandaloneWorkspace(), true
				}
				if id, err := store.DeriveWorkspaceIdentity(ws.Namespace, ws.UserID); err == nil {
					return id, true
				}
			}
		}
	}
	return store.WorkspaceIdentity{}, false
}

func (s *Server) handleAdminWorkspaceSubroute(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/admin/api/workspaces/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	slug, action := parts[0], parts[1]
	if decoded, err := url.PathUnescape(slug); err == nil && decoded != "" {
		slug = decoded
	}

	wsID, found := s.resolveAdminWorkspaceBySlug(slug)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error":   "workspace_not_found",
			"message": "未找到指定工作区",
		})
		return
	}

	ip := auth.ClientIP(r, s.cfg.TrustProxy)

	switch action {
	case "wake":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		var body struct {
			UIMode string `json:"uiMode"`
		}
		if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
			return
		}
		fallbackMode := s.effectivePolicy(wsID.Namespace).DefaultUIMode
		if rec, ok := s.store.GetWorkspace(wsID.WorkspaceKey); ok && rec.UIMode != "" {
			fallbackMode = rec.UIMode
		}
		uiMode, err := store.NormalizeUIMode(body.UIMode, fallbackMode)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_ui_mode", "message": err.Error()})
			return
		}
		_ = s.syncNamespaceChromePolicy(wsID.Namespace)
		_, reqID, st, wakeErr := s.triggerWorkspaceWake(r.Context(), wsID, uiMode, "", "")
		if wakeErr != nil {
			var capErr *lifecycle.CapacityReachedError
			if errors.As(wakeErr, &capErr) {
				writeCapacityError(w, capErr)
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "wake_failed", "message": wakeErr.Error()})
			return
		}
		s.store.RecordAudit("BROWSER_WAKE", store.AuditCategoryControl, "管理员 Web 会话", ip, fmt.Sprintf("唤醒工作区容器 %s (%s)", wsID.WorkspaceKey, uiMode), false)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"reqId":        reqID,
			"state":        st,
			"workspaceKey": wsID.WorkspaceKey,
			"slug":         wsID.Slug,
			"uiMode":       uiMode,
		})

	case "sleep":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		rt, err := s.resolveWorkspaceRuntime(wsID, "")
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		st, err := rt.mgr.SleepNow(r.Context())
		if err != nil {
			s.store.RecordAudit("BROWSER_SLEEP", store.AuditCategoryControl, "管理员 Web 会话", ip, fmt.Sprintf("休眠工作区 %s 失败: %v", wsID.WorkspaceKey, err), false)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"state": st, "error": err.Error()})
			return
		}
		s.store.RecordAudit("BROWSER_SLEEP", store.AuditCategoryControl, "管理员 Web 会话", ip, "休眠工作区容器 "+wsID.WorkspaceKey, false)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"state":        st,
			"workspaceKey": wsID.WorkspaceKey,
			"slug":         wsID.Slug,
		})

	case "revoke":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		if _, err := s.store.RevokeWorkspaceSessions(wsID); err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "revoke_failed", "message": err.Error()})
			return
		}
		closedWS := s.closeWorkspaceWebSockets(wsID.WorkspaceKey)
		s.store.RecordAudit(
			"session.revoke",
			store.AuditCategoryAuth,
			"管理员 Web 会话",
			ip,
			fmt.Sprintf("后台注销工作区会话 %s (断开活跃连接 %d 个，保留持久化登录态)", wsID.WorkspaceKey, closedWS),
			true,
		)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"workspaceKey": wsID.WorkspaceKey,
			"slug":         wsID.Slug,
			"closedWs":     closedWS,
		})

	case "container":
		if r.Method != http.MethodDelete {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		if s.pool == nil {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":   "pool_disabled",
				"message": "当前运行于旧单容器模式，不支持移除容器实例",
			})
			return
		}
		if err := s.pool.CleanupWorkspaceContainer(r.Context(), wsID); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "cleanup_failed", "message": err.Error()})
			return
		}
		s.store.RecordAudit(
			"WORKSPACE_CLEANUP",
			store.AuditCategoryControl,
			"管理员 Web 会话",
			ip,
			fmt.Sprintf("清理工作区容器 %s (%s，持久化数据目录已保留)", wsID.WorkspaceKey, wsID.ContainerName),
			false,
		)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"workspaceKey": wsID.WorkspaceKey,
			"slug":         wsID.Slug,
			"state":        lifecycle.StateSleeping,
		})

	case "delete":
		if r.Method != http.MethodDelete {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		if wsID.WorkspaceKey == store.StandaloneWorkspaceKey || wsID.Namespace == store.StandaloneNamespace {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":   "cannot_delete_standalone",
				"message": "内置管理控制台工作区不可删除",
			})
			return
		}
		closedWS, err := s.purgeWorkspace(r.Context(), wsID, ip, "")
		if errors.Is(err, lifecycle.ErrWorkspaceRecordDeleteFailed) {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": "workspace_record_delete_failed", "message": lifecycle.ErrWorkspaceRecordDeleteFailed.Error(),
				"containerRemoved": true, "deleted": false, "closedWs": closedWS,
			})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "delete_workspace_failed", "message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"deleted":      true,
			"workspaceKey": wsID.WorkspaceKey,
			"slug":         wsID.Slug,
			"closedWs":     closedWS,
		})

	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
	}
}

func (s *Server) handleAdminKeysRoot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		keys, envStatus := s.store.ListAPIKeys()
		writeJSON(w, http.StatusOK, map[string]any{
			"keys":               keys,
			"publicUrl":          s.cfg.PublicURL,
			"envKeyConfigured":   envStatus.Configured,
			"envKeyMasked":       envStatus.Masked,
			"envKeySecretLength": envStatus.SecretLength,
			"ignoreEnvApiSecret": envStatus.Ignored,
			"envKey":             envStatus,
		})
	case http.MethodPost:
		var in store.CreateKeyInput
		if err := decodeJSONBody(r, &in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
			return
		}
		ip := auth.ClientIP(r, s.cfg.TrustProxy)
		view, plain, err := s.store.CreateAPIKey(in, ip)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, store.ErrTooManyKeys) || errors.Is(err, store.ErrStatelessReadOnly) {
				status = http.StatusConflict
			}
			writeJSON(w, status, map[string]any{"error": "create_key_failed", "message": err.Error()})
			return
		}
		_ = s.syncNamespaceChromePolicy(view.EffectiveNamespace)
		writeJSON(w, http.StatusCreated, map[string]any{
			"item": view,
			"key":  plain,
		})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
	}
}

func (s *Server) handleAdminKeysEnvPolicy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var body struct {
		IgnoreEnvAPISecret bool `json:"ignoreEnvApiSecret"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	if err := s.store.SetIgnoreEnvAPISecret(body.IgnoreEnvAPISecret, ip); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "env_policy_failed", "message": err.Error()})
		return
	}
	s.closeInvalidStreams()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"ignoreEnvApiSecret": body.IgnoreEnvAPISecret,
	})
}

func (s *Server) handleAdminKeySubroute(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/admin/api/keys/")
	rest = strings.Trim(rest, "/")
	if rest == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}

	parts := strings.Split(rest, "/")
	keyID := parts[0]

	if len(parts) == 2 && parts[1] == "reveal" {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		ip := auth.ClientIP(r, s.cfg.TrustProxy)
		if ok, retry := s.revealLimiter.Allow(ip); !ok {
			retrySec := int(retry.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(retrySec))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":         "reveal_rate_limited",
				"message":       fmt.Sprintf("密钥查看过于频繁，请在 %d 秒后重试", retrySec),
				"retryAfterSec": retrySec,
			})
			return
		}

		var body struct {
			Mode string `json:"mode"`
		}
		if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
			return
		}
		if body.Mode == "" {
			body.Mode = "view"
		}

		plain, err := s.store.RevealAPIKey(keyID, body.Mode, ip)
		if err != nil {
			if errors.Is(err, store.ErrKeyNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "key_not_found", "message": "未找到该 API Key"})
				return
			}
			if errors.Is(err, store.ErrAuditSaveFailed) {
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"error": "audit_save_failed", "message": "审计记录保存失败，无法显示密钥",
				})
				return
			}
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":   "key_unseal_failed",
				"message": "本地封存主密钥校验失败，无法还原明文",
			})
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"id":           keyID,
			"key":          plain,
			"maskAfterSec": RevealMaskAfterSec,
		})
		return
	}

	if len(parts) == 2 && parts[1] == "policy" {
		s.handleAdminKeyPolicy(w, r, keyID)
		return
	}

	if len(parts) != 1 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}

	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	switch r.Method {
	case http.MethodPatch:
		var in store.UpdateKeyInput
		if err := decodeJSONBody(r, &in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
			return
		}
		prevKey, hadPrevKey := s.store.GetAPIKeyByID(keyID)
		updated, err := s.store.UpdateAPIKey(keyID, in, ip)
		if err != nil {
			if errors.Is(err, store.ErrKeyNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "key_not_found"})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "update_key_failed", "message": err.Error()})
			return
		}
		s.closeInvalidStreams()
		_ = s.syncNamespaceChromePolicy(updated.EffectiveNamespace)
		if s.pool != nil {
			s.pool.UpdateNamespacePolicy(updated.EffectiveNamespace)
		}
		if hadPrevKey && prevKey.EffectiveNamespace != "" && prevKey.EffectiveNamespace != store.StandaloneNamespace && !s.store.IsNamespaceReferenced(prevKey.EffectiveNamespace) {
			if s.proxyBridge != nil && s.proxyBridge.Unbind(prevKey.EffectiveNamespace) {
				_ = s.syncNamespaceChromePolicyAfterProxyChange(prevKey.EffectiveNamespace, "key_namespace_unreferenced")
			}
		}
		if hadPrevKey && prevKey.EffectiveNamespace != updated.EffectiveNamespace {
			s.hotSwitchUIModeWorkspaces(r.Context(), updated.EffectiveNamespace)
			s.hotSyncMobileAutoAdaptWorkspaces(r.Context(), updated.EffectiveNamespace)
			s.hotSyncNewTabMediaPolicyWorkspaces(r.Context(), updated.EffectiveNamespace)
			s.hotSyncSingleTabModeWorkspaces(r.Context(), updated.EffectiveNamespace)
			if s.pool != nil {
				s.pool.ReconcileRuntimeContainersForNamespaces(r.Context(), updated.EffectiveNamespace)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"item": updated})

	case http.MethodDelete:
		prevKey, hadPrevKey := s.store.GetAPIKeyByID(keyID)
		if err := s.store.DeleteAPIKey(keyID, ip); err != nil {
			if errors.Is(err, store.ErrKeyNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "key_not_found"})
				return
			}
			writeJSON(w, http.StatusConflict, map[string]any{"error": "delete_key_failed", "message": err.Error()})
			return
		}
		s.closeInvalidStreams()
		cleanedWorkspaces, failedWorkspaces := 0, 0
		if hadPrevKey && prevKey.EffectiveNamespace != "" && prevKey.EffectiveNamespace != store.StandaloneNamespace && !s.store.IsNamespaceReferenced(prevKey.EffectiveNamespace) {
			cleanedWorkspaces, failedWorkspaces = s.purgeOrphanNamespaceWorkspaces(r.Context(), prevKey.EffectiveNamespace, ip)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                true,
			"cleanedWorkspaces": cleanedWorkspaces,
			"failedWorkspaces":  failedWorkspaces,
		})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
	}
}

func (s *Server) handleAdminKeyPolicy(w http.ResponseWriter, r *http.Request, keyID string) {
	keyView, found := s.store.GetAPIKeyByID(keyID)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error":   "key_not_found",
			"message": "未找到该 API Key",
		})
		return
	}

	ns := keyView.EffectiveNamespace
	// An explicit namespace may match another key's auto-generated one.
	allKeys, env := s.store.ListAPIKeys()
	sharedKeys := make([]string, 0, 2)
	for _, k := range allKeys {
		if k.EffectiveNamespace == ns {
			sharedKeys = append(sharedKeys, k.Name)
		}
	}
	if env.Configured && env.EffectiveNamespace == ns {
		if master, ok := s.store.GetAPIKeyByID(store.EnvMasterKeyID); ok {
			sharedKeys = append(sharedKeys, master.Name)
		}
	}
	isKeyScoped := strings.TrimSpace(keyView.Namespace) == "" && len(sharedKeys) == 1

	switch r.Method {
	case http.MethodGet:
		override, hasCustom := s.store.GetAppPolicy(ns)
		effective := s.store.ResolveEffectivePolicy(ns)
		globalDefault := s.store.ResolveEffectivePolicy(store.StandaloneNamespace)
		writeJSON(w, http.StatusOK, map[string]any{
			"keyId":           keyView.ID,
			"keyName":         keyView.Name,
			"namespace":       ns,
			"isKeyScoped":     isKeyScoped,
			"hasCustomPolicy": hasCustom,
			"policySummary":   store.SummarizeAppPolicy(override),
			"sharedKeys":      sharedKeys,
			"override":        override,
			"effective":       effective,
			"globalDefault":   globalDefault,
		})

	case http.MethodPut:
		var in store.AppPolicy
		if err := decodeJSONBody(r, &in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_json",
				"message": err.Error(),
			})
			return
		}
		prevEff := s.store.ResolveEffectivePolicy(ns)
		ip := auth.ClientIP(r, s.cfg.TrustProxy)
		override, effective, err := s.store.UpdateAppPolicy(ns, in, "管理员 Web 会话", ip)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, store.ErrStatelessReadOnly) {
				status = http.StatusConflict
			}
			writeJSON(w, status, map[string]any{
				"error":   "policy_update_failed",
				"message": err.Error(),
			})
			return
		}

		if !effective.AllowPrivateURLs && s.proxyBridge != nil {
			s.proxyBridge.DisallowPrivate(ns)
		}
		chromePolicySynced := s.syncNamespaceChromePolicy(ns) == nil
		if s.pool != nil {
			s.pool.UpdateNamespacePolicy(ns)
		}
		defaultUIModeChanged := prevEff.DefaultUIMode != effective.DefaultUIMode
		immersiveMethodChanged := prevEff.ImmersiveMethod != effective.ImmersiveMethod
		if defaultUIModeChanged {
			s.hotSwitchUIModeWorkspaces(r.Context(), ns)
		} else if immersiveMethodChanged {
			s.hotSwitchImmersiveWorkspaces(r.Context(), ns)
		}
		mobileAutoAdaptChanged := prevEff.MobileAutoAdapt != effective.MobileAutoAdapt
		if mobileAutoAdaptChanged {
			s.hotSyncMobileAutoAdaptWorkspaces(r.Context(), ns)
		}
		newTabMediaPolicyChanged := prevEff.NewTabMediaPolicy != effective.NewTabMediaPolicy
		if newTabMediaPolicyChanged {
			s.hotSyncNewTabMediaPolicyWorkspaces(r.Context(), ns)
		}
		singleTabModeChanged := prevEff.SingleTabMode != effective.SingleTabMode
		if singleTabModeChanged {
			s.hotSyncSingleTabModeWorkspaces(r.Context(), ns)
		}
		extensionsChanged := !store.ChromeExtensionsEqual(prevEff.ChromeExtensions, effective.ChromeExtensions)
		notificationsChanged := prevEff.AllowNotifications != effective.AllowNotifications
		scrollbarStyleChanged := prevEff.ScrollbarStyle != effective.ScrollbarStyle
		reconciledIdle, activeAffected := 0, 0
		if scrollbarStyleChanged && s.pool != nil {
			reconciledIdle, activeAffected = s.pool.ReconcileRuntimeContainersForNamespaces(r.Context(), ns)
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                       true,
			"keyId":                    keyView.ID,
			"keyName":                  keyView.Name,
			"namespace":                ns,
			"isKeyScoped":              isKeyScoped,
			"hasCustomPolicy":          !override.IsEmpty(),
			"policySummary":            store.SummarizeAppPolicy(override),
			"sharedKeys":               sharedKeys,
			"override":                 override,
			"effective":                effective,
			"globalDefault":            s.store.ResolveEffectivePolicy(store.StandaloneNamespace),
			"sidebarChanged":           prevEff.HideSelkiesSidebar != effective.HideSelkiesSidebar,
			"defaultUiModeChanged":     defaultUIModeChanged,
			"immersiveMethodChanged":   immersiveMethodChanged,
			"mobileAutoAdaptChanged":   mobileAutoAdaptChanged,
			"newTabMediaPolicyChanged": newTabMediaPolicyChanged,
			"singleTabModeChanged":     singleTabModeChanged,
			"extensionsChanged":        extensionsChanged,
			"notificationsChanged":     notificationsChanged,
			"scrollbarStyleChanged":    scrollbarStyleChanged,
			"reconciledIdleCount":      reconciledIdle,
			"activeAffectedCount":      activeAffected,
			"chromePolicySynced":       chromePolicySynced,
		})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
	}
}

func (s *Server) handleAdminProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var body probeRequestPayload
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}

	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	s.executeProbeRequest(w, r, store.StandaloneWorkspace(), body, "管理员 Web 会话", ip)
}

func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{
			"settings": s.store.GetSettings(),
			"readonlyEnv": map[string]any{
				"listen":             s.cfg.Listen,
				"tlsListen":          s.cfg.TLSListen,
				"tlsHosts":           s.cfg.TLSHosts,
				"publicUrl":          s.cfg.PublicURL,
				"driver":             s.driverName(),
				"poolEnabled":        s.pool != nil,
				"poolNetwork":        s.cfg.PoolNetwork,
				"targetContainer":    s.cfg.TargetContainer,
				"dataDir":            s.cfg.DataDir,
				"fontsDir":           s.cfg.EffectiveFontsDir(),
				"stateless":          s.store.Stateless(),
				"chromePolicyActive": s.chromePolicyActive(),
			},
		})

	case http.MethodPut:
		var in store.RuntimeSettings
		if err := decodeJSONBody(r, &in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
			return
		}
		prevSettings := s.store.GetSettings()
		ip := auth.ClientIP(r, s.cfg.TrustProxy)
		saved, err := s.store.UpdateSettings(in, ip)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, store.ErrStatelessReadOnly) {
				status = http.StatusConflict
			}
			writeJSON(w, status, map[string]any{"error": "settings_update_failed", "message": err.Error()})
			return
		}
		// Coordinate with the policy recheck and commit in the proxy bind handler.
		if !saved.AllowPrivateURLs && s.proxyBridge != nil {
			s.keyMutationMu.Lock()
			for ns := range s.proxyBridge.ActiveLocalProxies() {
				if !s.effectivePolicy(ns).AllowPrivateURLs {
					s.proxyBridge.DisallowPrivate(ns)
				}
			}
			s.keyMutationMu.Unlock()
		}
		s.applyRuntimeSettings(saved)
		if s.updater != nil {
			s.updater.NotifySettingsChanged(saved.Updates)
		}
		defaultUIModeChanged := store.NormalizeUIModeOrDefault(prevSettings.DefaultUIMode) != store.NormalizeUIModeOrDefault(saved.DefaultUIMode)
		if defaultUIModeChanged {
			s.hotSwitchUIModeWorkspaces(r.Context(), s.store.NamespacesInheritingDefaultUIMode()...)
		}
		if store.NormalizeImmersiveMethod(prevSettings.ImmersiveMethod) != store.NormalizeImmersiveMethod(saved.ImmersiveMethod) {
			s.hotSwitchImmersiveWorkspaces(r.Context(), s.store.NamespacesInheritingImmersiveMethod()...)
		}
		if prevSettings.MobileAutoAdapt != saved.MobileAutoAdapt {
			s.hotSyncMobileAutoAdaptWorkspaces(r.Context(), s.store.NamespacesInheritingMobileAutoAdapt()...)
		}
		if store.NormalizeNewTabMediaPolicy(prevSettings.NewTabMediaPolicy) != store.NormalizeNewTabMediaPolicy(saved.NewTabMediaPolicy) {
			s.hotSyncNewTabMediaPolicyWorkspaces(r.Context(), s.store.NamespacesInheritingNewTabMediaPolicy()...)
		}
		if prevSettings.SingleTabMode != saved.SingleTabMode {
			s.hotSyncSingleTabModeWorkspaces(r.Context(), s.store.NamespacesInheritingSingleTabMode()...)
		}
		scrollbarStyleChanged := store.NormalizeScrollbarStyle(prevSettings.ScrollbarStyle) != store.NormalizeScrollbarStyle(saved.ScrollbarStyle)
		fontLatinFallbackChanged := store.NormalizeFontLatinFallback(prevSettings.FontLatinFallback) != store.NormalizeFontLatinFallback(saved.FontLatinFallback)
		fontMonoFallbackChanged := store.NormalizeFontMonoFallback(prevSettings.FontMonoFallback) != store.NormalizeFontMonoFallback(saved.FontMonoFallback)
		fontFallbackChanged := store.NormalizeFontFallback(prevSettings.FontFallback) != store.NormalizeFontFallback(saved.FontFallback) || fontLatinFallbackChanged || fontMonoFallbackChanged
		reconciledIdle, activeAffected := 0, 0
		if s.pool != nil {
			if fontFallbackChanged {
				reconciledIdle, activeAffected = s.pool.ReconcileRuntimeContainersForNamespaces(r.Context())
			} else if scrollbarStyleChanged {
				reconciledIdle, activeAffected = s.pool.ReconcileRuntimeContainersForNamespaces(r.Context(), s.store.NamespacesInheritingScrollbarStyle()...)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                       true,
			"settings":                 saved,
			"defaultUiModeChanged":     defaultUIModeChanged,
			"scrollbarStyleChanged":    scrollbarStyleChanged,
			"fontFallbackChanged":      fontFallbackChanged,
			"fontLatinFallbackChanged": fontLatinFallbackChanged,
			"fontMonoFallbackChanged":  fontMonoFallbackChanged,
			"reconciledIdleCount":      reconciledIdle,
			"activeAffectedCount":      activeAffected,
		})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
	}
}

func (s *Server) handleAdminChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var body struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}

	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	newVer, err := s.store.ChangeAdminPassword(body.CurrentPassword, body.NewPassword, ip)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidPassword):
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error":   "invalid_current_password",
				"message": "当前管理员口令不正确",
			})
		case errors.Is(err, store.ErrWeakPassword):
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "weak_password",
				"message": "新管理员口令长度须在 8 至 128 位之间",
			})
		default:
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":   "password_change_failed",
				"message": err.Error(),
			})
		}
		return
	}

	_, _ = s.adminSess.IssueCookie(w, r, newVer)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"pwdVer": newVer,
	})
}

func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	cat := r.URL.Query().Get("category")
	limit := store.MaxAuditEntries
	if rawLim := strings.TrimSpace(r.URL.Query().Get("limit")); rawLim != "" {
		if n, err := strconv.Atoi(rawLim); err == nil && n > 0 {
			limit = n
		}
	}
	items := s.store.ListAudit(cat, limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"total": len(items),
	})
}

func extractProxyHostForAllowlist(rawProxy string) string {
	s := strings.TrimSpace(rawProxy)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	host, _, splitErr := net.SplitHostPort(u.Host)
	if splitErr == nil && host != "" {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(u.Host, "[]")
}

func sanitizeAuditURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[invalid URL]"
	}
	u.User = nil
	u.Fragment, u.RawFragment = "", ""
	if u.RawQuery == "" {
		return u.String()
	}
	q := u.Query()
	for k := range q {
		lower := strings.ToLower(k)
		if strings.Contains(lower, "token") ||
			strings.Contains(lower, "key") ||
			strings.Contains(lower, "secret") ||
			strings.Contains(lower, "pass") ||
			strings.Contains(lower, "auth") ||
			strings.Contains(lower, "ticket") || lower == "code" || lower == "sig" || lower == "signature" {
			q.Set(k, "***")
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func ternaryStr(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

func (s *Server) purgeWorkspace(ctx context.Context, wsID store.WorkspaceIdentity, ip, reason string) (int, error) {
	if wsID.WorkspaceKey == store.StandaloneWorkspaceKey || wsID.Namespace == store.StandaloneNamespace {
		return 0, store.ErrCannotDeleteStandalone
	}
	if s.store.Stateless() {
		return 0, store.ErrStatelessReadOnly
	}
	if _, err := s.store.RevokeWorkspaceSessions(wsID); err != nil {
		return 0, err
	}
	closedWS := s.closeWorkspaceWebSockets(wsID.WorkspaceKey)
	var recordErr error
	if s.pool != nil {
		recordErr = s.pool.DeleteWorkspaceAndRecord(ctx, wsID, ip, reason)
		if recordErr != nil && !errors.Is(recordErr, lifecycle.ErrWorkspaceRecordDeleteFailed) {
			return closedWS, recordErr
		}
	} else if _, err := s.store.DeleteWorkspace(wsID.WorkspaceKey, ip, reason); err != nil {
		return closedWS, err
	}
	s.wsTabsMu.Lock()
	reg := s.wsTabs[wsID.WorkspaceKey]
	delete(s.wsTabs, wsID.WorkspaceKey)
	s.wsTabsMu.Unlock()
	if reg != nil {
		reg.mu.Lock()
		for _, tab := range reg.tabs {
			reg.stopCloseTimerLocked(tab)
		}
		clear(reg.tabs)
		reg.mu.Unlock()
	}
	s.wsDevicesMu.Lock()
	delete(s.wsDevices, wsID.WorkspaceKey)
	s.wsDevicesMu.Unlock()
	if recordErr != nil {
		return closedWS, recordErr
	}
	if !s.store.IsNamespaceReferenced(wsID.Namespace) && len(s.store.WorkspacesByNamespace(wsID.Namespace)) == 0 {
		s.clearOrphanNamespace(wsID.Namespace, ip)
	}
	return closedWS, nil
}

func (s *Server) clearOrphanNamespace(ns, ip string) {
	if ns == "" || ns == store.StandaloneNamespace || s.store.IsNamespaceReferenced(ns) {
		return
	}
	if s.proxyBridge != nil && s.proxyBridge.Unbind(ns) {
		_ = s.syncNamespaceChromePolicyAfterProxyChange(ns, "orphan_namespace_purge")
	}
	s.policySyncMu.Lock()
	defer s.policySyncMu.Unlock()
	if policyRoot := strings.TrimSpace(s.cfg.ChromePolicyDir); policyRoot != "" {
		if err := os.RemoveAll(filepath.Join(policyRoot, store.PolicyDirName(ns))); err != nil {
			s.store.RecordAudit("POLICY_CLEANUP_FAILED", store.AuditCategoryControl, "管理员 Web 会话", ip, ns+": "+err.Error(), true)
		} else {
			s.clearPendingProxyPolicySync(ns)
		}
	}
}

func (s *Server) purgeOrphanNamespaceWorkspaces(ctx context.Context, namespace, ip string) (cleaned, failed int) {
	ns := strings.TrimSpace(namespace)
	if ns == "" || ns == store.StandaloneNamespace || s.store.IsNamespaceReferenced(ns) {
		return 0, 0
	}
	if s.proxyBridge != nil && s.proxyBridge.Unbind(ns) {
		_ = s.syncNamespaceChromePolicyAfterProxyChange(ns, "orphan_namespace_purge")
	}
	targets := make(map[string]store.WorkspaceIdentity)
	for _, id := range s.store.WorkspacesByNamespace(ns) {
		targets[id.WorkspaceKey] = id
	}
	if s.pool != nil {
		for _, id := range s.pool.WorkspacesByNamespace(ns) {
			targets[id.WorkspaceKey] = id
		}
	}
	for _, id := range targets {
		if _, err := s.purgeWorkspace(ctx, id, ip, "吊销独占 API Key 自动清理关联工作区"); err != nil {
			failed++
			s.store.RecordAudit("WORKSPACE_DELETE_FAILED", store.AuditCategoryControl, "管理员 Web 会话", ip, id.WorkspaceKey+": "+err.Error(), true)
			continue
		}
		cleaned++
	}
	if len(targets) == 0 {
		s.clearOrphanNamespace(ns, ip)
	}
	return cleaned, failed
}
