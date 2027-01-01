package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"time"

	"ange-chrome/internal/dockerctl"
)

const (
	mediaTypeOCIIndex           = "application/vnd.oci.image.index.v1+json"
	mediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	mediaTypeOCIManifest        = "application/vnd.oci.image.manifest.v1+json"
	mediaTypeDockerManifestV2   = "application/vnd.docker.distribution.manifest.v2+json"
)

var (
	buildVersionTokenRe = regexp.MustCompile(`([0-9]+\.[0-9]+\.[0-9]+(?:\.[0-9]+)?(?:-[A-Za-z0-9._-]+)?)`)
	bearerParamRe       = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="([^"]*)"`)
)

// RemoteImageMeta holds upstream OCI/Docker registry metadata fetched without pulling image layers.
type RemoteImageMeta struct {
	ImageRef       string            `json:"imageRef"`
	Registry       string            `json:"registry"`
	Repository     string            `json:"repository"`
	Tag            string            `json:"tag"`
	Version        string            `json:"version"`
	BuildVersion   string            `json:"buildVersion,omitempty"`
	Created        string            `json:"created,omitempty"`
	IndexDigest    string            `json:"indexDigest,omitempty"`
	PlatformDigest string            `json:"platformDigest,omitempty"`
	ConfigDigest   string            `json:"configDigest,omitempty"`
	Architecture   string            `json:"architecture,omitempty"`
	OS             string            `json:"os,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
}

// ParseImageRef parses an OCI/Docker image reference into (registry, repository, tag).
// Bare Docker Hub images normalize to ("registry-1.docker.io", "library/<name>", "<tag>").
func ParseImageRef(ref string) (registry, repo, tag string) {
	s := strings.TrimSpace(ref)
	if s == "" {
		s = "lscr.io/linuxserver/chrome:latest"
	}
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")

	var digestSuffix string
	if at := strings.Index(s, "@"); at > 0 {
		digestSuffix = strings.TrimSpace(s[at+1:])
		s = s[:at]
	}

	firstSlash := strings.Index(s, "/")
	var repoAndTag string
	if firstSlash < 0 {
		registry = "registry-1.docker.io"
		repoAndTag = "library/" + s
	} else {
		first := s[:firstSlash]
		rest := s[firstSlash+1:]
		if strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost" {
			registry = first
			repoAndTag = rest
		} else {
			registry = "registry-1.docker.io"
			repoAndTag = s
		}
	}

	if registry == "docker.io" || registry == "index.docker.io" {
		registry = "registry-1.docker.io"
	}
	if registry == "registry-1.docker.io" && !strings.Contains(repoAndTag, "/") {
		repoAndTag = "library/" + repoAndTag
	}

	lastSlash := strings.LastIndex(repoAndTag, "/")
	lastColon := strings.LastIndex(repoAndTag, ":")
	if lastColon > lastSlash {
		repo = repoAndTag[:lastColon]
		tag = repoAndTag[lastColon+1:]
	} else {
		repo = repoAndTag
		tag = "latest"
	}
	if digestSuffix != "" {
		tag = digestSuffix
	}
	return registry, repo, tag
}

// ExtractImageVersion extracts the full human-readable browser image version (preserving -ls... build suffixes)
// from OCI / LinuxServer image labels.
func ExtractImageVersion(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	if v := strings.TrimSpace(labels["org.opencontainers.image.version"]); v != "" {
		return v
	}
	if bv := strings.TrimSpace(labels["build_version"]); bv != "" {
		if m := buildVersionTokenRe.FindStringSubmatch(bv); len(m) >= 2 {
			return strings.TrimRight(strings.TrimSpace(m[1]), "-._")
		}
		return bv
	}
	return ""
}

func registryBaseURL(registry string) string {
	low := strings.ToLower(strings.TrimSpace(registry))
	if strings.HasPrefix(low, "127.0.0.1:") || low == "127.0.0.1" ||
		strings.HasPrefix(low, "localhost:") || low == "localhost" ||
		strings.HasPrefix(low, "[::1]:") || low == "[::1]" {
		return "http://" + registry
	}
	return "https://" + registry
}

func parseBearerChallenge(headerVal string) (realm, service, scope string, ok bool) {
	trimmed := strings.TrimSpace(headerVal)
	if len(trimmed) < 7 || !strings.EqualFold(trimmed[:7], "Bearer ") {
		return "", "", "", false
	}
	matches := bearerParamRe.FindAllStringSubmatch(trimmed[7:], -1)
	for _, m := range matches {
		switch strings.ToLower(m[1]) {
		case "realm":
			realm = m[2]
		case "service":
			service = m[2]
		case "scope":
			scope = m[2]
		}
	}
	if strings.TrimSpace(realm) == "" {
		return "", "", "", false
	}
	return realm, service, scope, true
}

func fetchAnonymousBearerToken(ctx context.Context, client *http.Client, realm, service, scope, defaultRepo string) (string, error) {
	u, err := url.Parse(realm)
	if err != nil {
		return "", fmt.Errorf("invalid bearer realm URL %q: %w", realm, err)
	}
	q := u.Query()
	if service != "" && q.Get("service") == "" {
		q.Set("service", service)
	}
	if scope == "" && defaultRepo != "" {
		scope = "repository:" + defaultRepo + ":pull"
	}
	if scope != "" && q.Get("scope") == "" {
		q.Set("scope", scope)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "AnGe-Chrome-Updater/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch registry bearer token: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry token endpoint returned HTTP %d", resp.StatusCode)
	}

	var tokDoc struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tokDoc); err != nil {
		return "", fmt.Errorf("decode registry token JSON: %w", err)
	}
	tok := strings.TrimSpace(tokDoc.Token)
	if tok == "" {
		tok = strings.TrimSpace(tokDoc.AccessToken)
	}
	if tok == "" {
		return "", errors.New("registry token response contained empty token")
	}
	return tok, nil
}

// FetchRemoteImageMeta queries an OCI/Docker v2 registry for imageRef's current manifest and config blob
// (without downloading image layers), extracting version labels and digests for targetOS/targetArch.
func FetchRemoteImageMeta(ctx context.Context, client *http.Client, imageRef, targetOS, targetArch string) (RemoteImageMeta, error) {
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	if strings.TrimSpace(targetOS) == "" {
		targetOS = "linux"
	}
	if strings.TrimSpace(targetArch) == "" {
		targetArch = runtime.GOARCH
	}

	registry, repo, tag := ParseImageRef(imageRef)
	baseURL := registryBaseURL(registry)
	var cachedToken string

	doRegistryGET := func(reqURL string, acceptHeaders []string, maxBytes int64) ([]byte, http.Header, error) {
		for attempt := 0; attempt < 2; attempt++ {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
			if err != nil {
				return nil, nil, err
			}
			req.Header.Set("User-Agent", "AnGe-Chrome-Updater/1.0")
			for _, acc := range acceptHeaders {
				req.Header.Add("Accept", acc)
			}
			if cachedToken != "" {
				req.Header.Set("Authorization", "Bearer "+cachedToken)
			}

			resp, err := client.Do(req)
			if err != nil {
				return nil, nil, err
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
			_ = resp.Body.Close()
			if readErr != nil {
				return nil, nil, readErr
			}

			if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
				realm, service, scope, ok := parseBearerChallenge(resp.Header.Get("WWW-Authenticate"))
				if !ok {
					return nil, nil, errors.New("registry returned HTTP 401 without valid Bearer challenge")
				}
				tok, tokErr := fetchAnonymousBearerToken(ctx, client, realm, service, scope, repo)
				if tokErr != nil {
					return nil, nil, tokErr
				}
				cachedToken = tok
				continue
			}

			if resp.StatusCode != http.StatusOK {
				return nil, nil, fmt.Errorf("registry GET %s returned HTTP %d", reqURL, resp.StatusCode)
			}
			if int64(len(body)) > maxBytes {
				return nil, nil, fmt.Errorf("registry response exceeds %d bytes", maxBytes)
			}
			return body, resp.Header, nil
		}
		return nil, nil, errors.New("registry authentication retry exhausted")
	}

	manifestAccept := []string{
		mediaTypeOCIIndex,
		mediaTypeDockerManifestList,
		mediaTypeOCIManifest,
		mediaTypeDockerManifestV2,
	}
	topURL := fmt.Sprintf("%s/v2/%s/manifests/%s", baseURL, repo, tag)
	topBytes, topHdr, err := doRegistryGET(topURL, manifestAccept, 1024*1024)
	if err != nil {
		return RemoteImageMeta{}, fmt.Errorf("fetch manifest for %q: %w", imageRef, err)
	}

	pin := ""
	if strings.Contains(imageRef, "@") {
		pin = tag
	}
	topDigest, err := verifyContentDigest(topBytes, topHdr, pin)
	if err != nil {
		return RemoteImageMeta{}, fmt.Errorf("verify manifest: %w", err)
	}

	type platformSpec struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
		Variant      string `json:"variant"`
	}
	type descriptor struct {
		MediaType   string            `json:"mediaType"`
		Digest      string            `json:"digest"`
		Size        int64             `json:"size"`
		Platform    platformSpec      `json:"platform"`
		Annotations map[string]string `json:"annotations"`
	}
	var topDoc struct {
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		Manifests     []descriptor `json:"manifests"`
		Config        descriptor   `json:"config"`
	}
	if err := json.Unmarshal(topBytes, &topDoc); err != nil {
		return RemoteImageMeta{}, fmt.Errorf("decode manifest JSON: %w", err)
	}

	meta := RemoteImageMeta{
		ImageRef:     strings.TrimSpace(imageRef),
		Registry:     registry,
		Repository:   repo,
		Tag:          tag,
		Architecture: targetArch,
		OS:           targetOS,
	}
	if meta.ImageRef == "" {
		meta.ImageRef = "lscr.io/linuxserver/chrome:latest"
	}

	var configDigest string
	if len(topDoc.Manifests) > 0 {
		meta.IndexDigest = topDigest
		var chosen *descriptor
		for i := range topDoc.Manifests {
			m := &topDoc.Manifests[i]
			if m.Annotations["vnd.docker.reference.type"] == "attestation-manifest" {
				continue
			}
			if !strings.EqualFold(m.Platform.OS, targetOS) || !strings.EqualFold(m.Platform.Architecture, targetArch) {
				continue
			}
			chosen = m
			// Prefer empty variant or standard v8 on arm64
			if m.Platform.Variant == "" || (targetArch == "arm64" && m.Platform.Variant == "v8") {
				break
			}
		}
		if chosen == nil {
			return RemoteImageMeta{}, fmt.Errorf("no manifest in index matches platform %s/%s", targetOS, targetArch)
		}
		meta.PlatformDigest = strings.TrimSpace(chosen.Digest)
		if err := dockerctl.ValidateImageDigestID(meta.PlatformDigest); err != nil {
			return RemoteImageMeta{}, fmt.Errorf("invalid platform descriptor: %w", err)
		}

		platURL := fmt.Sprintf("%s/v2/%s/manifests/%s", baseURL, repo, meta.PlatformDigest)
		platBytes, platHdr, pErr := doRegistryGET(platURL, []string{mediaTypeOCIManifest, mediaTypeDockerManifestV2}, 1024*1024)
		if pErr != nil {
			return RemoteImageMeta{}, fmt.Errorf("fetch platform manifest %s: %w", meta.PlatformDigest, pErr)
		}
		if _, err := verifyContentDigest(platBytes, platHdr, meta.PlatformDigest); err != nil {
			return RemoteImageMeta{}, fmt.Errorf("verify platform manifest: %w", err)
		}
		var platDoc struct {
			Config descriptor `json:"config"`
		}
		if err := json.Unmarshal(platBytes, &platDoc); err != nil {
			return RemoteImageMeta{}, fmt.Errorf("decode platform manifest JSON: %w", err)
		}
		configDigest = strings.TrimSpace(platDoc.Config.Digest)
	} else {
		meta.PlatformDigest = topDigest
		configDigest = strings.TrimSpace(topDoc.Config.Digest)
	}

	if dockerctl.ValidateImageDigestID(configDigest) != nil {
		return RemoteImageMeta{}, fmt.Errorf("manifest missing valid sha256 config digest (got %q)", configDigest)
	}
	meta.ConfigDigest = configDigest

	blobURL := fmt.Sprintf("%s/v2/%s/blobs/%s", baseURL, repo, configDigest)
	blobBytes, blobHdr, bErr := doRegistryGET(blobURL, []string{"application/vnd.oci.image.config.v1+json", "application/json"}, 2*1024*1024)
	if bErr != nil {
		return RemoteImageMeta{}, fmt.Errorf("fetch config blob %s: %w", configDigest, bErr)
	}
	if _, err := verifyContentDigest(blobBytes, blobHdr, configDigest); err != nil {
		return RemoteImageMeta{}, fmt.Errorf("verify config blob: %w", err)
	}

	var cfgBlob struct {
		Created      string `json:"created"`
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
		Config       struct {
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
	}
	if err := json.Unmarshal(blobBytes, &cfgBlob); err != nil {
		return RemoteImageMeta{}, fmt.Errorf("decode config blob JSON: %w", err)
	}

	labels := make(map[string]string, len(cfgBlob.Config.Labels))
	for k, v := range cfgBlob.Config.Labels {
		labels[k] = v
	}
	meta.Labels = labels
	meta.BuildVersion = strings.TrimSpace(labels["build_version"])
	meta.Version = ExtractImageVersion(labels)
	meta.Created = strings.TrimSpace(labels["org.opencontainers.image.created"])
	if meta.Created == "" {
		meta.Created = strings.TrimSpace(cfgBlob.Created)
	}
	if arch := strings.TrimSpace(cfgBlob.Architecture); arch != "" {
		meta.Architecture = arch
	}
	if osName := strings.TrimSpace(cfgBlob.OS); osName != "" {
		meta.OS = osName
	}
	if !strings.EqualFold(meta.OS, targetOS) || !strings.EqualFold(meta.Architecture, targetArch) {
		return RemoteImageMeta{}, fmt.Errorf("image platform %s/%s does not match %s/%s", meta.OS, meta.Architecture, targetOS, targetArch)
	}
	return meta, nil
}

// Verify the bytes actually decoded, including registries that omit the digest
// header on redirected blob downloads. A tag has no pinned digest.
func verifyContentDigest(raw []byte, headers http.Header, expected string) (string, error) {
	sum := sha256.Sum256(raw)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if expected != "" && expected != digest {
		return "", errors.New("content digest does not match descriptor")
	}
	if h := strings.TrimSpace(headers.Get("Docker-Content-Digest")); h != "" && !strings.EqualFold(h, digest) {
		return "", errors.New("content digest does not match registry header")
	}
	return digest, nil
}

// CompareLocalAndRemote reports whether local already matches remote (true = up to date, false = update available or local missing).
func CompareLocalAndRemote(local dockerctl.ImageInfo, remote RemoteImageMeta) bool {
	localID := strings.ToLower(strings.TrimSpace(local.ID))
	remoteCfg := strings.ToLower(strings.TrimSpace(remote.ConfigDigest))
	if localID != "" && remoteCfg != "" && localID == remoteCfg {
		return true
	}

	idxDig := strings.ToLower(strings.TrimSpace(remote.IndexDigest))
	platDig := strings.ToLower(strings.TrimSpace(remote.PlatformDigest))
	if idxDig == "" && platDig == "" {
		return false
	}

	for _, rd := range local.RepoDigests {
		clean := strings.ToLower(strings.TrimSpace(rd))
		if clean == "" {
			continue
		}
		dig := clean
		if at := strings.LastIndex(clean, "@"); at >= 0 {
			dig = clean[at+1:]
		}
		if (idxDig != "" && dig == idxDig) || (platDig != "" && dig == platDig) {
			return true
		}
	}
	return false
}
