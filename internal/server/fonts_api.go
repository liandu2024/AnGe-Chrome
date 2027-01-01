package server

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/fonts"
	"ange-chrome/internal/store"
)

const maxFontsUploadPartsPerRequest = 16

func (s *Server) handleAdminFonts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}

	fontsDir := s.cfg.EffectiveFontsDir()
	s.fontsMu.Lock()
	inv := fonts.ScanInventory(fontsDir)
	rt := s.store.GetSettings()
	s.fontsMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                      true,
		"fontsDir":                inv.FontsDir,
		"writable":                inv.Writable,
		"stateless":               s.store.Stateless(),
		"fingerprint":             inv.Fingerprint,
		"builtinReadyCount":       inv.BuiltinReadyCount,
		"builtinTotalCount":       inv.BuiltinTotalCount,
		"customFileCount":         inv.CustomFileCount,
		"builtin":                 inv.Builtin,
		"proprietaryRefs":         inv.ProprietaryRefs,
		"customFiles":             inv.CustomFiles,
		"availableFallbacks":      inv.AvailableFallbacks,
		"availableLatinFallbacks": inv.AvailableLatinFallbacks,
		"availableMonoFallbacks":  inv.AvailableMonoFallbacks,
		"fontFallback":            store.NormalizeFontFallback(rt.FontFallback),
		"fontLatinFallback":       store.NormalizeFontLatinFallback(rt.FontLatinFallback),
		"fontMonoFallback":        store.NormalizeFontMonoFallback(rt.FontMonoFallback),
		"scrollbarStyle":          store.NormalizeScrollbarStyle(rt.ScrollbarStyle),
		"fontRevision":            rt.FontRevision,
		"maxFileBytes":            fonts.MaxFontFileBytes,
		"inventory":               inv,
	})
}

// Both deletion and replacing a file on upload can remove a selected family.
// Compare against the settings before the revision was saved for either action.
type fontChange struct {
	inventory                                           fonts.Inventory
	settings                                            store.RuntimeSettings
	fallbackReset, latinFallbackReset, monoFallbackReset bool
}

func (s *Server) saveFontChange(change *fontChange, dir, action, ip, detail string) error {
	change.inventory = fonts.ScanInventory(dir)
	prev := s.store.GetSettings()
	saved, err := s.store.BumpFontRevisionWithAllFallbacks(
		store.DefaultFontFallback,
		change.inventory.AvailableFallbacks,
		change.inventory.AvailableLatinFallbacks,
		change.inventory.AvailableMonoFallbacks,
		action, ip, detail,
	)
	if err != nil {
		return err
	}
	change.settings = saved
	change.fallbackReset = store.NormalizeFontFallback(prev.FontFallback) != saved.FontFallback
	change.latinFallbackReset = store.NormalizeFontLatinFallback(prev.FontLatinFallback) != saved.FontLatinFallback
	change.monoFallbackReset = store.NormalizeFontMonoFallback(prev.FontMonoFallback) != saved.FontMonoFallback
	return nil
}

func (s *Server) handleAdminFontsUpload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	if s.store.Stateless() {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "stateless_mode",
			"message": "无状态模式不支持上传持久化字体文件，请挂载 /data 与 /fonts 卷",
		})
		return
	}

	fontsDir := s.cfg.EffectiveFontsDir()
	if strings.TrimSpace(fontsDir) == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error":   "fonts_dir_unconfigured",
			"message": "未配置共享字体目录",
		})
		return
	}

	// Anti-OOM invariant (mem_limit: 96m): NEVER call r.ParseMultipartForm.
	// Stream directly via r.MultipartReader() + fonts.SaveCustomFont's fixed 32 KiB buffer.
	r.Body = http.MaxBytesReader(w, r.Body, int64(maxFontsUploadPartsPerRequest)*fonts.MaxFontFileBytes+(2<<20))
	mr, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "invalid_multipart",
			"message": "请使用 multipart/form-data 格式上传字体文件",
		})
		return
	}

	batch, err := fonts.NewUploadBatch(fontsDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "font_save_failed", "message": err.Error()})
		return
	}
	defer batch.Close()
	uploaded := make([]fonts.CustomFontFile, 0, 2)
	for {
		part, partErr := mr.NextPart()
		if errors.Is(partErr, io.EOF) {
			break
		}
		if partErr != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(partErr, &maxBytesErr) {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
					"error":   "font_too_large",
					"message": "上传内容超过最大体积限制（单文件最大 128 MB）",
				})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "multipart_read_failed",
				"message": partErr.Error(),
			})
			return
		}

		// Part.FileName strips directory components. Validate the original name
		// so "subdir/current.ttf" cannot silently replace "current.ttf".
		_, params, dispositionErr := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if dispositionErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_multipart", "message": "无效的上传字段"})
			return
		}
		rawFileName := strings.TrimSpace(params["filename"])
		if rawFileName == "" {
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 4096))
			_ = part.Close()
			continue
		}
		if len(uploaded) >= maxFontsUploadPartsPerRequest {
			_ = part.Close()
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "too_many_files",
				"message": fmt.Sprintf("单次最多同时上传 %d 个字体文件", maxFontsUploadPartsPerRequest),
			})
			return
		}

		savedFile, saveErr := batch.Add(rawFileName, part)
		_ = part.Close()
		if saveErr != nil {
			var maxBytesErr *http.MaxBytesError
			switch {
			case errors.Is(saveErr, fonts.ErrFontFileTooLarge) || errors.As(saveErr, &maxBytesErr):
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
					"error":   "font_too_large",
					"message": "单个字体文件不能超过 128 MB",
				})
			case errors.Is(saveErr, fonts.ErrInvalidFontFilename):
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error":   "invalid_font_filename",
					"message": "文件名不合法或扩展名不受支持（仅支持 .ttf / .otf / .ttc / .otc）",
				})
			case errors.Is(saveErr, fonts.ErrEmptyFontFile):
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error":   "empty_font_file",
					"message": "上传的字体文件为空",
				})
			case errors.Is(saveErr, fonts.ErrInvalidFontFormat):
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error":   "invalid_font_format",
					"message": "文件不是有效的 OpenType / TrueType (.ttf/.otf/.ttc/.otc) 字体",
				})
			default:
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"error":   "font_save_failed",
					"message": saveErr.Error(),
				})
			}
			return
		}
		uploaded = append(uploaded, savedFile)
	}

	if len(uploaded) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "no_font_file",
			"message": "未检测到要上传的字体文件",
		})
		return
	}

	var change fontChange
	ip := auth.ClientIP(r, s.cfg.TrustProxy)

	fileNames := make([]string, 0, len(uploaded))
	familyNames := make([]string, 0, len(uploaded)*2)
	seenFam := make(map[string]bool)
	for _, uf := range uploaded {
		fileNames = append(fileNames, uf.Filename)
		for _, fam := range uf.Families {
			k := strings.ToLower(fam)
			if !seenFam[k] {
				seenFam[k] = true
				familyNames = append(familyNames, fam)
			}
		}
	}
	detail := fmt.Sprintf("上传自备字体 %s（识别族名: %s）", strings.Join(fileNames, ", "), strings.Join(familyNames, ", "))
	errorCode := "font_save_failed"
	s.fontsMu.Lock()
	err = batch.Commit(func() error {
		errorCode = "font_revision_update_failed"
		return s.saveFontChange(&change, fontsDir, "font_uploaded", ip, detail)
	})
	s.fontsMu.Unlock()
	if err != nil {
		if errors.Is(err, fonts.ErrInvalidFontFilename) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_font_filename", "message": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error":   errorCode,
			"message": err.Error(),
		})
		return
	}

	reconciledIdle, activeAffected := 0, 0
	if s.pool != nil {
		reconciledIdle, activeAffected = s.pool.ReconcileRuntimeContainersForNamespaces(r.Context())
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"file":                uploaded[0],
		"uploaded":            uploaded,
		"fallbackReset":       change.fallbackReset,
		"latinFallbackReset":  change.latinFallbackReset,
		"monoFallbackReset":   change.monoFallbackReset,
		"inventory":           change.inventory,
		"settings":            change.settings,
		"reconciledIdleCount": reconciledIdle,
		"activeAffectedCount": activeAffected,
	})
}

func (s *Server) handleAdminFontsCustomDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	if s.store.Stateless() {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "stateless_mode",
			"message": "无状态模式不支持修改持久化字体目录",
		})
		return
	}

	fontsDir := s.cfg.EffectiveFontsDir()
	if strings.TrimSpace(fontsDir) == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error":   "fonts_dir_unconfigured",
			"message": "未配置共享字体目录",
		})
		return
	}

	targetName := strings.TrimSpace(r.URL.Query().Get("name"))
	if targetName == "" {
		var body struct {
			Filename string `json:"filename"`
			Name     string `json:"name"`
		}
		if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_json",
				"message": err.Error(),
			})
			return
		}
		if strings.TrimSpace(body.Filename) != "" {
			targetName = strings.TrimSpace(body.Filename)
		} else {
			targetName = strings.TrimSpace(body.Name)
		}
	}

	if targetName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "missing_font_filename",
			"message": "请指定要删除的自备字体文件名",
		})
		return
	}

	var change fontChange
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	errorCode := "font_delete_failed"
	s.fontsMu.Lock()
	err := fonts.DeleteCustomFontWithRevision(fontsDir, targetName, func() error {
		errorCode = "font_revision_update_failed"
		return s.saveFontChange(&change, fontsDir, "font_deleted", ip, fmt.Sprintf("删除自备字体 %s", targetName))
	})
	s.fontsMu.Unlock()
	if err != nil {
		switch {
		case errors.Is(err, fonts.ErrInvalidFontFilename):
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_font_filename",
				"message": "仅允许删除 custom 目录下的合法字体文件名",
			})
		case errors.Is(err, fonts.ErrFontNotFound):
			writeJSON(w, http.StatusNotFound, map[string]any{
				"error":   "font_not_found",
				"message": "未找到指定的自备字体文件",
			})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error":   errorCode,
				"message": err.Error(),
			})
		}
		return
	}

	reconciledIdle, activeAffected := 0, 0
	if s.pool != nil {
		reconciledIdle, activeAffected = s.pool.ReconcileRuntimeContainersForNamespaces(r.Context())
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"deleted":             targetName,
		"fallbackReset":       change.fallbackReset,
		"latinFallbackReset":  change.latinFallbackReset,
		"monoFallbackReset":   change.monoFallbackReset,
		"inventory":           change.inventory,
		"settings":            change.settings,
		"reconciledIdleCount": reconciledIdle,
		"activeAffectedCount": activeAffected,
	})
}
