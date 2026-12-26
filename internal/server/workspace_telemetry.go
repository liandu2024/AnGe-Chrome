package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/store"
)

const (
	telemetrySSEThrottleInterval  = 300 * time.Millisecond
	telemetrySSEKeepaliveInterval = 15 * time.Second
)

type workspaceTelemetryResponse struct {
	State       lifecycle.State       `json:"state"`
	Seq         uint64                `json:"seq"`
	Reset       bool                  `json:"reset,omitempty"`
	SleepInSec  *int64                `json:"sleepInSec,omitempty"`
	ActiveURL   string                `json:"activeUrl"`
	ActiveTitle string                `json:"activeTitle"`
	Domains     []cdp.DomainTelemetry `json:"domains"`
}

func sanitizeFallbackTabURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "about:") {
		if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
			return trimmed[:idx]
		}
		return trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

func (s *Server) buildWorkspaceTelemetryPayload(
	ctx context.Context,
	rt *workspaceRuntime,
	snap lifecycle.StatusSnapshot,
	sinceSeq uint64,
	forceReset bool,
) (workspaceTelemetryResponse, uint64, uint64) {
	empty := workspaceTelemetryResponse{
		State:       snap.State,
		Seq:         0,
		Reset:       forceReset || sinceSeq == 0,
		SleepInSec:  snap.SleepInSec,
		ActiveURL:   "",
		ActiveTitle: "",
		Domains:     []cdp.DomainTelemetry{},
	}
	if snap.State != lifecycle.StateReady || rt == nil || rt.cdp == nil {
		if rt != nil && rt.cdp != nil {
			if ts, ok := rt.cdp.(cdp.WorkspaceTroubleshooter); ok {
				if tc := ts.ExistingTelemetry(); tc != nil {
					tc.StopAndRelease()
				}
			}
		}
		return empty, 0, 0
	}

	var tel cdp.TelemetrySnapshot
	var clearGen, evictGen uint64
	tel.Domains = []cdp.DomainTelemetry{}
	if ts, ok := rt.cdp.(cdp.WorkspaceTroubleshooter); ok {
		tc := ts.Telemetry()
		startCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		_ = tc.EnsureStarted(startCtx)
		cancel()
		tel, clearGen, evictGen = tc.SnapshotWithMeta(sinceSeq)
	}

	if tel.ActiveURL == "" {
		tabCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
		tabs, err := rt.cdp.ListTabs(tabCtx)
		cancel()
		if err == nil && len(tabs) > 0 {
			chosen := tabs[0]
			for _, tb := range tabs {
				if tb.URL != "" && !strings.EqualFold(tb.URL, "about:blank") {
					chosen = tb
					break
				}
			}
			tel.ActiveURL = sanitizeFallbackTabURL(chosen.URL)
			tel.ActiveTitle = strings.TrimSpace(chosen.Title)
		}
	}
	if tel.Domains == nil {
		tel.Domains = []cdp.DomainTelemetry{}
	}

	return workspaceTelemetryResponse{
		State:       snap.State,
		Seq:         tel.Seq,
		Reset:       forceReset || sinceSeq == 0,
		SleepInSec:  snap.SleepInSec,
		ActiveURL:   tel.ActiveURL,
		ActiveTitle: tel.ActiveTitle,
		Domains:     tel.Domains,
	}, clearGen, evictGen
}

func (s *Server) handleAPIWorkspacesTelemetry(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawUserID := firstNonEmptyString(q.Get("userId"), q.Get("operatorId"))

	var sinceSeq uint64
	if rawSince := strings.TrimSpace(q.Get("sinceSeq")); rawSince != "" {
		parsed, err := strconv.ParseUint(rawSince, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_since_seq",
				"message": "sinceSeq must be an unsigned integer",
			})
			return
		}
		sinceSeq = parsed
	}

	vk := verifiedCallerFromCtx(r.Context())
	rt, snap, err := s.primaryStatusForCaller(vk, rawUserID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "invalid_user_id",
			"message": err.Error(),
		})
		return
	}

	streamParam := strings.TrimSpace(q.Get("stream"))
	isSSE := streamParam == "1" ||
		strings.EqualFold(streamParam, "true") ||
		strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")

	if !isSSE {
		payload, _, _ := s.buildWorkspaceTelemetryPayload(r.Context(), rt, snap, sinceSeq, sinceSeq == 0)
		writeJSON(w, http.StatusOK, payload)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ns := vk.EffectiveNamespace()
	if rt != nil && rt.id.Namespace != "" {
		ns = rt.id.Namespace
	}
	if s.proxyBridge != nil && snap.State == lifecycle.StateReady {
		s.proxyBridge.Touch(ns)
	}

	initial, lastClearGen, lastEvictGen := s.buildWorkspaceTelemetryPayload(r.Context(), rt, snap, sinceSeq, true)
	if err := writeTelemetrySSEFrame(w, initial); err != nil {
		return
	}
	flusher.Flush()

	cursorSeq := initial.Seq
	lastState := initial.State
	lastURL := initial.ActiveURL
	lastTitle := initial.ActiveTitle
	lastSleepBucket := int64(-1)
	if initial.SleepInSec != nil {
		lastSleepBucket = *initial.SleepInSec / 10
	}

	throttleTicker := time.NewTicker(telemetrySSEThrottleInterval)
	defer throttleTicker.Stop()

	keepaliveTicker := time.NewTicker(telemetrySSEKeepaliveInterval)
	defer keepaliveTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return

		case <-keepaliveTicker.C:
			if s.proxyBridge != nil && lastState == lifecycle.StateReady {
				s.proxyBridge.Touch(ns)
			}
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()

		case <-throttleTicker.C:
			if !s.store.ActiveIssuer(vk.ID, ns) {
				return
			}
			curRT, curSnap, stErr := s.primaryStatusForCaller(vk, rawUserID)
			if stErr != nil {
				continue
			}
			if curSnap.State != lifecycle.StateReady {
				if curSnap.State != lastState {
					frame, cg, eg := s.buildWorkspaceTelemetryPayload(r.Context(), curRT, curSnap, 0, true)
					if err := writeTelemetrySSEFrame(w, frame); err != nil {
						return
					}
					flusher.Flush()
					if curSnap.State == lifecycle.StateSleeping {
						s.cleanupNamespaceProxyIfIdle(ns)
					}
					lastState = curSnap.State
					cursorSeq = 0
					lastClearGen = cg
					lastEvictGen = eg
					lastURL = ""
					lastTitle = ""
					lastSleepBucket = -1
				}
				continue
			}

			querySince := cursorSeq
			forceReset := lastState != lifecycle.StateReady
			if forceReset {
				querySince = 0
			}
			cur, curClearGen, curEvictGen := s.buildWorkspaceTelemetryPayload(r.Context(), curRT, curSnap, querySince, forceReset)
			// Atomic Clear/Evict detection: if clearGen or evictGen changed since last frame and we queried incrementally,
			// immediately re-snapshot from sinceSeq=0 with Reset=true so consumers stay exact.
			if !forceReset && (curClearGen != lastClearGen || curEvictGen != lastEvictGen) {
				forceReset = true
				cur, curClearGen, curEvictGen = s.buildWorkspaceTelemetryPayload(r.Context(), curRT, curSnap, 0, true)
			}
			curSleepBucket := int64(-1)
			if cur.SleepInSec != nil {
				curSleepBucket = *cur.SleepInSec / 10
			}
			if curSnap.State != lastState ||
				curClearGen != lastClearGen ||
				curEvictGen != lastEvictGen ||
				cur.Seq != cursorSeq ||
				cur.ActiveURL != lastURL ||
				cur.ActiveTitle != lastTitle ||
				curSleepBucket != lastSleepBucket ||
				len(cur.Domains) > 0 {
				if s.proxyBridge != nil {
					s.proxyBridge.Touch(ns)
				}
				if err := writeTelemetrySSEFrame(w, cur); err != nil {
					return
				}
				flusher.Flush()
				lastState = curSnap.State
				cursorSeq = cur.Seq
				lastClearGen = curClearGen
				lastEvictGen = curEvictGen
				lastURL = cur.ActiveURL
				lastTitle = cur.ActiveTitle
				lastSleepBucket = curSleepBucket
			}
		}
	}
}

func writeTelemetrySSEFrame(w io.Writer, frame workspaceTelemetryResponse) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: telemetry\ndata: %s\n\n", raw)
	return err
}

func (s *Server) handleAPIWorkspacesTelemetryClear(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID     string `json:"userId"`
		OperatorID string `json:"operatorId"`
		Reload     bool   `json:"reload"`
	}
	if err := decodeOptionalControlBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json", "message": err.Error()})
		return
	}

	vk := verifiedCallerFromCtx(r.Context())
	rt, snap, err := s.primaryStatusForCaller(vk, firstNonEmptyString(body.UserID, body.OperatorID))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_user_id", "message": err.Error()})
		return
	}

	var newSeq uint64
	if rt != nil && rt.cdp != nil {
		if ts, ok := rt.cdp.(cdp.WorkspaceTroubleshooter); ok {
			if snap.State == lifecycle.StateReady {
				newSeq = ts.Telemetry().Clear()
			} else if tc := ts.ExistingTelemetry(); tc != nil {
				newSeq = tc.Clear()
			}
		}
	}

	if body.Reload && snap.State == lifecycle.StateReady && rt != nil && rt.cdp != nil {
		opCtx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		_ = reloadWorkspaceCDP(opCtx, rt.cdp, cdp.ReloadOptions{
			IgnoreCache: true,
			Action:      "reload",
		})
		cancel()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":  true,
		"seq": newSeq,
	})
}

func (s *Server) handleAPIWorkspacesReload(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID            string `json:"userId"`
		OperatorID        string `json:"operatorId"`
		TargetID          string `json:"targetId"`
		IgnoreCache       *bool  `json:"ignoreCache"`
		ClearBrowserCache bool   `json:"clearBrowserCache"`
		Action            string `json:"action"`
	}
	if err := decodeOptionalControlBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json", "message": err.Error()})
		return
	}

	action := strings.ToLower(strings.TrimSpace(body.Action))
	if action == "" {
		action = "reload"
	}
	if action != "reload" && action != "back" && action != "forward" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":      false,
			"error":   "invalid_action",
			"message": `action must be "reload", "back", or "forward"`,
		})
		return
	}

	ignoreCache := true
	if body.IgnoreCache != nil {
		ignoreCache = *body.IgnoreCache
	}

	vk := verifiedCallerFromCtx(r.Context())
	rt, snap, err := s.primaryStatusForCaller(vk, firstNonEmptyString(body.UserID, body.OperatorID))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_user_id", "message": err.Error()})
		return
	}
	if snap.State != lifecycle.StateReady || rt == nil || rt.cdp == nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":    false,
			"error": "workspace_not_ready",
			"state": snap.State,
		})
		return
	}

	opCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := reloadWorkspaceCDP(opCtx, rt.cdp, cdp.ReloadOptions{
		TargetID:          strings.TrimSpace(body.TargetID),
		IgnoreCache:       ignoreCache,
		ClearBrowserCache: body.ClearBrowserCache,
		Action:            action,
	}); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":      false,
			"error":   "cdp_reload_failed",
			"message": err.Error(),
		})
		return
	}

	if s.proxyBridge != nil {
		ns := vk.EffectiveNamespace()
		if rt.id.Namespace != "" {
			ns = rt.id.Namespace
		}
		s.proxyBridge.Touch(ns)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
	})
}

func reloadWorkspaceCDP(ctx context.Context, insp cdp.Inspector, opts cdp.ReloadOptions) error {
	if ts, ok := insp.(cdp.WorkspaceTroubleshooter); ok {
		return ts.ReloadWorkspace(ctx, opts)
	}
	if opts.ClearBrowserCache {
		if flusher, ok := insp.(cdpNetworkCacheFlusher); ok {
			_ = flusher.FlushNetworkCacheBestEffort(ctx)
		}
	}
	tc, ok := insp.(cdp.TabController)
	if !ok {
		return nil
	}
	tabID := opts.TargetID
	if tabID == "" {
		tabs, err := insp.ListTabs(ctx)
		if err != nil || len(tabs) == 0 {
			return err
		}
		tabID = tabs[0].ID
	}
	switch opts.Action {
	case "back":
		return tc.HistoryDelta(ctx, tabID, -1)
	case "forward":
		return tc.HistoryDelta(ctx, tabID, 1)
	default:
		return tc.ReloadTab(ctx, tabID)
	}
}

func (s *Server) handleAPIWorkspacesReset(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID     string `json:"userId"`
		OperatorID string `json:"operatorId"`
	}
	if err := decodeOptionalControlBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_json", "message": err.Error()})
		return
	}

	vk := verifiedCallerFromCtx(r.Context())
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	rawUserID := firstNonEmptyString(body.UserID, body.OperatorID)

	if s.pool == nil && rawUserID == "" {
		if s.mgr.State() == lifecycle.StateReady && s.cdp != nil {
			resetCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			resetWorkspaceCDP(resetCtx, s.cdp)
			cancel()
		} else if s.cdp != nil {
			stopTelemetryIfPresent(s.cdp)
		}
		st, err := s.mgr.SleepNow(r.Context())
		if err != nil {
			s.store.RecordAudit("WORKSPACE_RESET", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 清痕并休眠失败: "+err.Error(), false)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "state": st, "error": err.Error()})
			return
		}
		s.cleanupNamespaceProxyIfIdle(vk.EffectiveNamespace())
		s.store.RecordAudit("WORKSPACE_RESET", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 清空排错痕迹并休眠工作区", false)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": st})
		return
	}

	wsID, err := s.resolveCallerWorkspace(vk, body.UserID, body.OperatorID, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_user_id", "message": err.Error()})
		return
	}

	// If in dynamic pool mode the workspace has not been instantiated yet, skip creating a manager/container.
	if s.pool != nil {
		if _, exists := s.pool.Get(wsID.WorkspaceKey); !exists {
			s.cleanupNamespaceProxyIfIdle(wsID.Namespace)
			s.store.RecordAudit("WORKSPACE_RESET", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 重置未唤醒工作区 "+wsID.WorkspaceKey, false)
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":           true,
				"state":        lifecycle.StateSleeping,
				"workspaceKey": wsID.WorkspaceKey,
			})
			return
		}
	}

	rt, err := s.resolveWorkspaceRuntime(wsID, "")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "workspace_init_failed", "message": err.Error()})
		return
	}

	if rt.mgr.State() == lifecycle.StateReady && rt.cdp != nil {
		resetCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		resetWorkspaceCDP(resetCtx, rt.cdp)
		cancel()
	} else if rt.cdp != nil {
		stopTelemetryIfPresent(rt.cdp)
	}

	st, err := rt.mgr.SleepNow(r.Context())
	if err != nil {
		s.store.RecordAudit("WORKSPACE_RESET", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 清痕并休眠失败: "+err.Error(), false)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "state": st, "error": err.Error()})
		return
	}

	s.cleanupNamespaceProxyIfIdle(wsID.Namespace)
	s.store.RecordAudit("WORKSPACE_RESET", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 清空排错痕迹并休眠工作区 "+wsID.WorkspaceKey, false)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"state":        st,
		"workspaceKey": wsID.WorkspaceKey,
	})
}

func resetWorkspaceCDP(ctx context.Context, insp cdp.Inspector) {
	if ts, ok := insp.(cdp.WorkspaceTroubleshooter); ok {
		_ = ts.ResetWorkspaceSession(ctx)
		return
	}
	if flusher, ok := insp.(cdpNetworkCacheFlusher); ok {
		_ = flusher.FlushNetworkCacheBestEffort(ctx)
	}
}

func stopTelemetryIfPresent(insp cdp.Inspector) {
	if ts, ok := insp.(cdp.WorkspaceTroubleshooter); ok {
		if tc := ts.ExistingTelemetry(); tc != nil {
			tc.StopAndRelease()
		}
	}
}
