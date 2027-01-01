package updater

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultGitHubAPIBase = "https://api.github.com"
	DefaultGitHubRepo    = "liandu2024/AnGe-Chrome"
)

// GatewayReleaseInfo describes the latest upstream GitHub Release for AnGe-Chrome gateway.
type GatewayReleaseInfo struct {
	Repo            string `json:"repo"`
	CurrentVersion  string `json:"currentVersion"`
	LatestVersion   string `json:"latestVersion,omitempty"`
	TagName         string `json:"tagName,omitempty"`
	HTMLURL         string `json:"htmlUrl"`
	PublishedAt     string `json:"publishedAt,omitempty"`
	HasRelease      bool   `json:"hasRelease"`
	UpdateAvailable bool   `json:"updateAvailable"`
}

// NormalizeVersionTag normalizes version strings into canonical "vX.Y.Z" display form.
func NormalizeVersionTag(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "v0.0.0"
	}
	if strings.HasPrefix(s, "V") {
		s = "v" + s[1:]
	}
	if !strings.HasPrefix(s, "v") && len(s) > 0 && s[0] >= '0' && s[0] <= '9' {
		return "v" + s
	}
	return s
}

// CompareSemver compares two semantic version strings (e.g. "0.3.0" vs "v0.4.0"),
// returning -1 if a < b, 0 if a == b, or +1 if a > b.
func CompareSemver(a, b string) int {
	ma, mia, pa, preA := parseSemverParts(a)
	mb, mib, pb, preB := parseSemverParts(b)
	if ma != mb {
		if ma < mb {
			return -1
		}
		return 1
	}
	if mia != mib {
		if mia < mib {
			return -1
		}
		return 1
	}
	if pa != pb {
		if pa < pb {
			return -1
		}
		return 1
	}
	// Stable release > pre-release for the same major.minor.patch
	if preA == "" && preB != "" {
		return 1
	}
	if preA != "" && preB == "" {
		return -1
	}
	// Numeric prerelease identifiers sort before alphanumeric ones. Compare
	// digit counts first so large build numbers need not fit in an int.
	left, right := strings.Split(preA, "."), strings.Split(preB, ".")
	for i := range min(len(left), len(right)) {
		x, y := left[i], right[i]
		if x == y {
			continue
		}
		xNum := strings.Trim(x, "0123456789") == ""
		yNum := strings.Trim(y, "0123456789") == ""
		if xNum && !yNum {
			return -1
		}
		if !xNum && yNum {
			return 1
		}
		if xNum && yNum && len(x) != len(y) {
			return cmp.Compare(len(x), len(y))
		}
		return strings.Compare(x, y)
	}
	return cmp.Compare(len(left), len(right))
}

func parseSemverParts(raw string) (major, minor, patch int, prerelease string) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	if plus := strings.IndexByte(s, '+'); plus >= 0 {
		s = s[:plus]
	}
	if dash := strings.IndexByte(s, '-'); dash >= 0 {
		prerelease = strings.TrimSpace(s[dash+1:])
		s = s[:dash]
	}
	parts := strings.Split(s, ".")
	if len(parts) > 0 {
		major, _ = strconv.Atoi(parts[0])
	}
	if len(parts) > 1 {
		minor, _ = strconv.Atoi(parts[1])
	}
	if len(parts) > 2 {
		patch, _ = strconv.Atoi(parts[2])
	}
	return major, minor, patch, prerelease
}

// FetchLatestRelease queries GitHub Releases API (/repos/{repo}/releases/latest).
// When the repository has no published formal release yet (HTTP 404), it returns HasRelease=false without error.
func FetchLatestRelease(ctx context.Context, client *http.Client, apiBase, repo, currentVer string) (GatewayReleaseInfo, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	cleanBase := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if cleanBase == "" {
		cleanBase = DefaultGitHubAPIBase
	}
	cleanRepo := strings.Trim(strings.TrimSpace(repo), "/")
	if cleanRepo == "" {
		cleanRepo = DefaultGitHubRepo
	}
	curNorm := NormalizeVersionTag(currentVer)
	defaultHTMLURL := "https://github.com/" + cleanRepo + "/releases"

	reqURL := fmt.Sprintf("%s/repos/%s/releases/latest", cleanBase, cleanRepo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return GatewayReleaseInfo{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "AnGe-Chrome/"+strings.TrimPrefix(curNorm, "v"))

	resp, err := client.Do(req)
	if err != nil {
		return GatewayReleaseInfo{}, fmt.Errorf("fetch github latest release: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode == http.StatusNotFound {
		return GatewayReleaseInfo{
			Repo:            cleanRepo,
			CurrentVersion:  curNorm,
			HTMLURL:         defaultHTMLURL,
			HasRelease:      false,
			UpdateAvailable: false,
		}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return GatewayReleaseInfo{}, fmt.Errorf("github releases API returned HTTP %d", resp.StatusCode)
	}

	var doc struct {
		TagName     string `json:"tag_name"`
		HTMLURL     string `json:"html_url"`
		PublishedAt string `json:"published_at"`
		Draft       bool   `json:"draft"`
		Prerelease  bool   `json:"prerelease"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return GatewayReleaseInfo{}, fmt.Errorf("decode github release JSON: %w", err)
	}

	tag := strings.TrimSpace(doc.TagName)
	if tag == "" || doc.Draft {
		return GatewayReleaseInfo{
			Repo:            cleanRepo,
			CurrentVersion:  curNorm,
			HTMLURL:         defaultHTMLURL,
			HasRelease:      false,
			UpdateAvailable: false,
		}, nil
	}

	htmlURL := strings.TrimSpace(doc.HTMLURL)
	if htmlURL == "" || !strings.HasPrefix(strings.ToLower(htmlURL), "https://") {
		htmlURL = defaultHTMLURL
	}
	latestNorm := NormalizeVersionTag(tag)
	updateAvail := !doc.Prerelease && CompareSemver(curNorm, latestNorm) < 0

	return GatewayReleaseInfo{
		Repo:            cleanRepo,
		CurrentVersion:  curNorm,
		LatestVersion:   latestNorm,
		TagName:         tag,
		HTMLURL:         htmlURL,
		PublishedAt:     strings.TrimSpace(doc.PublishedAt),
		HasRelease:      true,
		UpdateAvailable: updateAvail,
	}, nil
}
