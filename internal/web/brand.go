package web

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
)

// Canonical Single-Source-of-Truth (SSOT) brand constants for AnGe-Chrome.
const (
	BrandName     = "AnGe-Chrome"
	BrandLogoPath = "/brand/logo.svg"
)

//go:embed brand/logo.svg
var brandLogoSVGBytes []byte

var (
	brandLogoDataURI = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(brandLogoSVGBytes)
	brandLogoETag    = computeBrandLogoETag(brandLogoSVGBytes)
)

func computeBrandLogoETag(raw []byte) string {
	sum := sha256.Sum256(raw)
	return fmt.Sprintf(`"%x"`, sum[:8])
}

// BrandLogoSVG returns a defensive copy of the canonical AnGe-Chrome brand SVG bytes.
func BrandLogoSVG() []byte {
	out := make([]byte, len(brandLogoSVGBytes))
	copy(out, brandLogoSVGBytes)
	return out
}

// BrandLogoDataURI returns the base64-encoded data:image/svg+xml URI of the canonical brand SVG.
func BrandLogoDataURI() string {
	return brandLogoDataURI
}

// BrandLogoETag returns the quoted 16-hex-char SHA-256 ETag of the canonical brand SVG.
func BrandLogoETag() string {
	return brandLogoETag
}

func etagMatches(ifNoneMatchHeader, targetETag string) bool {
	raw := strings.TrimSpace(ifNoneMatchHeader)
	if raw == "" {
		return false
	}
	if raw == "*" {
		return true
	}
	for _, part := range strings.Split(raw, ",") {
		cand := strings.TrimSpace(part)
		cand = strings.TrimPrefix(cand, "W/")
		if cand == targetETag {
			return true
		}
	}
	return false
}

// ServeBrandLogo serves GET/HEAD /brand/logo.svg publicly with ETag validation and sandboxed CSP headers.
func ServeBrandLogo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "image/svg+xml")
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "public, max-age=0, must-revalidate")
	h.Set("ETag", brandLogoETag)
	if etagMatches(r.Header.Get("If-None-Match"), brandLogoETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(brandLogoSVGBytes)
	}
}
