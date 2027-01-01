package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/store"
	"ange-chrome/internal/updater"
)

func (s *Server) handleAdminUpdates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	snap := s.updater.Snapshot(r.Context())
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleAdminUpdatesSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		upd := store.NormalizeUpdateSettings(s.store.GetSettings().Updates)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"settings": upd,
		})
	case http.MethodPut:
		// Decode over the saved policy so explicit false/zero values take effect
		// without resetting unrelated fields. The store's JSON migration decoder
		// treats omitted fields as legacy state and is inappropriate for edits.
		type updateInput store.UpdateSettings
		in := updateInput(store.NormalizeUpdateSettings(s.store.GetSettings().Updates))
		if err := decodeJSONBody(r, &in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":      false,
				"error":   "invalid_json",
				"message": err.Error(),
			})
			return
		}
		ip := auth.ClientIP(r, s.cfg.TrustProxy)
		saved, err := s.store.UpdateUpdateSettings(store.UpdateSettings(in), ip)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, store.ErrStatelessReadOnly) {
				status = http.StatusConflict
			}
			writeJSON(w, status, map[string]any{
				"ok":      false,
				"error":   "update_settings_failed",
				"message": err.Error(),
			})
			return
		}
		if s.updater != nil {
			s.updater.NotifySettingsChanged(saved)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"settings": saved,
		})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
	}
}

func (s *Server) handleAdminUpdatesCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var body struct {
		Target string `json:"target"`
	}
	if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}
	target := strings.ToLower(strings.TrimSpace(body.Target))
	if target == "" {
		target = updater.TargetAll
	}
	switch target {
	case updater.TargetAll, updater.TargetChrome, updater.TargetGateway:
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "invalid_target",
			"message": "target must be one of \"all\", \"chrome\", or \"gateway\"",
		})
		return
	}

	checkCtx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	snap, err := s.updater.CheckNowWithActor(checkCtx, target, "管理员 Web 会话", ip)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":       false,
			"error":    "update_check_failed",
			"message":  err.Error(),
			"snapshot": snap,
		})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleAdminUpdatesChromeApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	if err := s.updater.StartChromeUpdateWithActor(updater.TriggerManual, "管理员 Web 会话", ip); err != nil {
		switch {
		case errors.Is(err, updater.ErrAlreadyUpToDate):
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":       false,
				"error":    "already_up_to_date",
				"message":  "当前已是最新版本，无需更新",
				"snapshot": s.updater.Snapshot(r.Context()),
			})
		case errors.Is(err, updater.ErrUpdateInProgress):
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":       false,
				"error":    "update_in_progress",
				"message":  err.Error(),
				"snapshot": s.updater.Snapshot(r.Context()),
			})
		case errors.Is(err, updater.ErrImageControlUnavailable):
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ok":       false,
				"error":    "image_control_unavailable",
				"message":  err.Error(),
				"snapshot": s.updater.Snapshot(r.Context()),
			})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"ok":      false,
				"error":   "update_start_failed",
				"message": err.Error(),
			})
		}
		return
	}
	writeJSON(w, http.StatusOK, s.updater.Snapshot(r.Context()))
}
