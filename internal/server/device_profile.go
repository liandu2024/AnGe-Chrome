package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/store"
)

const maxDeviceReportUALen = 300

type workspaceDeviceState struct {
	reportedProfile cdp.DeviceProfile
	hasReported     bool
	lang            string
}

func canonicalWorkspaceStateKey(raw string) string {
	k := strings.TrimSpace(raw)
	if k == "" {
		return store.StandaloneWorkspaceKey
	}
	return k
}

func truncateUTF8Safe(s string, maxChars int) string {
	s = strings.TrimSpace(s)
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return string(runes[:maxChars])
}

func (s *Server) recordWorkspaceLanguage(workspaceKey, lang string) {
	clean := sanitizeShellLang(lang)
	if clean == "" {
		return
	}
	key := canonicalWorkspaceStateKey(workspaceKey)
	s.wsDevicesMu.Lock()
	st, ok := s.wsDevices[key]
	if !ok {
		st = &workspaceDeviceState{reportedProfile: cdp.DeviceProfileDesktop}
		s.wsDevices[key] = st
	}
	st.lang = clean
	s.wsDevicesMu.Unlock()
}

func (s *Server) recordWorkspaceDeviceReport(workspaceKey string, reported cdp.DeviceProfile, lang string) (cdp.DeviceProfile, string) {
	key := canonicalWorkspaceStateKey(workspaceKey)
	cleanLang := sanitizeShellLang(lang)

	s.wsDevicesMu.Lock()
	defer s.wsDevicesMu.Unlock()

	st, ok := s.wsDevices[key]
	if !ok {
		st = &workspaceDeviceState{reportedProfile: cdp.DeviceProfileDesktop}
		s.wsDevices[key] = st
	}
	st.reportedProfile = reported
	st.hasReported = true
	if cleanLang != "" {
		st.lang = cleanLang
	}
	return st.reportedProfile, st.lang
}

func (s *Server) snapshotWorkspaceDeviceState(workspaceKey string) (cdp.DeviceProfile, string) {
	key := canonicalWorkspaceStateKey(workspaceKey)
	s.wsDevicesMu.Lock()
	defer s.wsDevicesMu.Unlock()
	st, ok := s.wsDevices[key]
	if !ok || st.reportedProfile == "" {
		var lang string
		if ok {
			lang = st.lang
		}
		return cdp.DeviceProfileDesktop, lang
	}
	return st.reportedProfile, st.lang
}

func (s *Server) syncWorkspaceInitialLanguage(rt *workspaceRuntime, lang string) {
	cleanLang := sanitizeShellLang(lang)
	if cleanLang == "" || rt == nil {
		return
	}
	s.recordWorkspaceLanguage(rt.id.WorkspaceKey, cleanLang)
	dpc, ok := rt.cdp.(cdp.DeviceProfileController)
	if !ok {
		return
	}
	reported, _ := s.snapshotWorkspaceDeviceState(rt.id.WorkspaceKey)
	effProf := reported
	if !s.effectivePolicy(rt.id.Namespace).MobileAutoAdapt {
		effProf = cdp.DeviceProfileDesktop
	}
	if rt.mgr != nil && rt.mgr.State() == lifecycle.StateReady {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = dpc.ApplyDeviceEmulation(ctx, effProf, cleanLang)
		cancel()
		return
	}
	dpc.SetDesiredDeviceEmulationOffline(effProf, cleanLang)
}

// handleShellDevice implements POST /shell/api/device for both immersive (/@ + /_s/) and standard (/) browser sessions.
// Follows "last reporter wins" per workspace, enforces MobileAutoAdapt policy, and skips CDP calls when already synced.
func (s *Server) handleShellDevice(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	claims, err := s.verifyBrowserSession(w, r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "session_required"})
		return
	}
	if !verifyShellMutationRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "csrf_required"})
		return
	}
	rt, err := s.runtimeForSession(claims)
	if err != nil || rt == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "session_required"})
		return
	}

	var body struct {
		Profile        string  `json:"profile"`
		DPR            float64 `json:"dpr"`
		UA             string  `json:"ua"`
		Lang           string  `json:"lang"`
		Platform       string  `json:"platform"`
		MaxTouchPoints int     `json:"maxTouchPoints"`
		UADataMobile   *bool   `json:"uaDataMobile"`
	}
	if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}

	rawUA := truncateUTF8Safe(body.UA, maxDeviceReportUALen)
	if rawUA == "" {
		rawUA = truncateUTF8Safe(r.UserAgent(), maxDeviceReportUALen)
	}

	var reportedProfile cdp.DeviceProfile
	if strings.TrimSpace(body.Profile) == "" {
		uaMobile := body.UADataMobile
		if uaMobile == nil && strings.TrimSpace(r.Header.Get("Sec-CH-UA-Mobile")) == "?1" {
			t := true
			uaMobile = &t
		}
		reportedProfile = cdp.ClassifyDeviceProfile(rawUA, uaMobile, body.Platform, body.MaxTouchPoints)
	} else {
		var ok bool
		reportedProfile, ok = cdp.NormalizeDeviceProfile(body.Profile)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_device_profile",
				"message": "profile must be mobile, tablet, or desktop",
			})
			return
		}
	}

	effectiveLang := resolveEffectiveShellLang(r, body.Lang)
	_, storedLang := s.recordWorkspaceDeviceReport(rt.id.WorkspaceKey, reportedProfile, effectiveLang)
	if effectiveLang == "" {
		effectiveLang = storedLang
	}

	ns := rt.id.Namespace
	if ns == "" {
		ns = store.StandaloneNamespace
	}
	pol := s.effectivePolicy(ns)
	effectiveProfile := reportedProfile
	if !pol.MobileAutoAdapt {
		effectiveProfile = cdp.DeviceProfileDesktop
	}

	if rt.mgr != nil {
		rt.mgr.TouchHTTP()
	}

	dpc, hasDPC := rt.cdp.(cdp.DeviceProfileController)
	if !hasDPC {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"profile":         effectiveProfile,
			"reportedProfile": reportedProfile,
			"mobileAutoAdapt": pol.MobileAutoAdapt,
			"changed":         false,
		})
		return
	}

	if rt.mgr != nil && rt.mgr.State() != lifecycle.StateReady {
		dpc.SetDesiredDeviceEmulationOffline(effectiveProfile, effectiveLang)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"profile":         effectiveProfile,
			"reportedProfile": reportedProfile,
			"mobileAutoAdapt": pol.MobileAutoAdapt,
			"changed":         false,
			"queued":          true,
		})
		return
	}

	if dpc.IsDeviceEmulationSynced(effectiveProfile, effectiveLang) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"profile":         effectiveProfile,
			"reportedProfile": reportedProfile,
			"mobileAutoAdapt": pol.MobileAutoAdapt,
			"changed":         false,
		})
		return
	}

	opCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	changed, applyErr := dpc.ApplyDeviceEmulation(opCtx, effectiveProfile, effectiveLang)
	if applyErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "device_emulation_failed",
			"message": applyErr.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"profile":         effectiveProfile,
		"reportedProfile": reportedProfile,
		"mobileAutoAdapt": pol.MobileAutoAdapt,
		"changed":         changed,
	})
}

// hotSyncMobileAutoAdaptWorkspaces immediately reconciles running workspaces in namespaces when
// MobileAutoAdapt is toggled (forcing desktop when disabled, or restoring last reported device profile when enabled).
func (s *Server) hotSyncMobileAutoAdaptWorkspaces(ctx context.Context, namespaces ...string) {
	if len(namespaces) == 0 {
		return
	}
	targetNS := make(map[string]bool, len(namespaces))
	for _, raw := range namespaces {
		ns := strings.ToLower(strings.TrimSpace(raw))
		if ns == "" {
			ns = store.StandaloneNamespace
		}
		targetNS[ns] = true
	}

	reconcileOne := func(wsKey, ns string, inspector cdp.Inspector, mgr *lifecycle.Manager) {
		dpc, ok := inspector.(cdp.DeviceProfileController)
		if !ok {
			return
		}
		reported, lang := s.snapshotWorkspaceDeviceState(wsKey)
		effProf := reported
		if !s.effectivePolicy(ns).MobileAutoAdapt {
			effProf = cdp.DeviceProfileDesktop
		}
		if mgr != nil && mgr.State() != lifecycle.StateReady {
			dpc.SetDesiredDeviceEmulationOffline(effProf, lang)
			return
		}
		if dpc.IsDeviceEmulationSynced(effProf, lang) {
			return
		}
		opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, _ = dpc.ApplyDeviceEmulation(opCtx, effProf, lang)
		cancel()
	}

	if s.pool != nil {
		for _, inst := range s.pool.RunningInstances() {
			ns := strings.ToLower(strings.TrimSpace(inst.Identity.Namespace))
			if ns == "" {
				ns = store.StandaloneNamespace
			}
			if !targetNS[ns] {
				continue
			}
			reconcileOne(inst.Identity.WorkspaceKey, ns, inst.CDP, inst.Manager)
		}
		return
	}

	s.wsDevicesMu.Lock()
	keys := make([]string, 0, len(s.wsDevices)+1)
	for k := range s.wsDevices {
		keys = append(keys, k)
	}
	s.wsDevicesMu.Unlock()

	if len(keys) == 0 && targetNS[store.StandaloneNamespace] {
		reconcileOne(store.StandaloneWorkspaceKey, store.StandaloneNamespace, s.cdp, s.mgr)
		return
	}
	for _, wsKey := range keys {
		ns := store.StandaloneNamespace
		if wsKey != store.StandaloneWorkspaceKey {
			if idx := strings.IndexByte(wsKey, '/'); idx > 0 {
				ns = strings.ToLower(wsKey[:idx])
			}
		}
		if !targetNS[ns] {
			continue
		}
		reconcileOne(wsKey, ns, s.cdp, s.mgr)
	}
}

// buildDeviceReporterAndTouchGuardJS injects device profile detection (mobile / tablet / desktop),
// anti-system-gesture CSS on mobile/tablet, and deduplicated POST /shell/api/device reporting on load & visibilitychange.
func buildDeviceReporterAndTouchGuardJS() string {
	return `try{` +
		`var agDetectProfile=function(){` +
		`var ua=String(navigator.userAgent||'');` +
		`var uaMob=Boolean(navigator.userAgentData&&navigator.userAgentData.mobile===true);` +
		`var plat=String(navigator.platform||'');` +
		`var tp=Number(navigator.maxTouchPoints||0);` +
		`var isAnd=ua.indexOf('Android')!==-1;` +
		`var isMob=ua.indexOf('Mobile')!==-1;` +
		`if(uaMob||ua.indexOf('iPhone')!==-1||ua.indexOf('iPod')!==-1||(isAnd&&isMob))return 'mobile';` +
		`if(ua.indexOf('iPad')!==-1||(plat==='MacIntel'&&tp>1)||(isAnd&&!isMob))return 'tablet';` +
		`return 'desktop';` +
		`};` +
		`var agInitProf=agDetectProfile();` +
		`if(agInitProf==='mobile'||agInitProf==='tablet'){` +
		`var ts=document.createElement('style');` +
		`ts.id='ange-touch-guard';` +
		`ts.textContent='html,body,#app,.video-container,canvas,#overlayInput{touch-action:none;overscroll-behavior:none;-webkit-user-select:none;-webkit-touch-callout:none}';` +
		`(document.head||document.documentElement).appendChild(ts);` +
		`}` +
		`var agSentProf='';` +
		`var agReportDevice=function(){` +
		`var p=agDetectProfile();` +
		`if(p===agSentProf)return;` +
		`agSentProf=p;` +
		`var dpr=Number(window.devicePixelRatio||1);` +
		`if(!isFinite(dpr)||dpr<=0)dpr=1;` +
		`fetch('/shell/api/device',{` +
		`method:'POST',` +
		`credentials:'same-origin',` +
		`headers:{'Content-Type':'application/json','X-AnGe-Shell':'1'},` +
		`body:JSON.stringify({profile:p,dpr:dpr,ua:String(navigator.userAgent||'').slice(0,300)})` +
		`}).catch(function(){agSentProf='';});` +
		`};` +
		`if(document.readyState==='loading'){document.addEventListener('DOMContentLoaded',agReportDevice,{once:true});}else{agReportDevice();}` +
		`document.addEventListener('visibilitychange',function(){if(document.visibilityState==='visible'){agReportDevice();}});` +
		`}catch(e){}`
}
