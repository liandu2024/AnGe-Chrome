package dockerctl

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ImageInfo summarizes local Docker image metadata returned by InspectImage and ListImages.
type ImageInfo struct {
	ID           string            `json:"id"`
	RepoTags     []string          `json:"repoTags,omitempty"`
	RepoDigests  []string          `json:"repoDigests,omitempty"`
	Created      time.Time         `json:"created"`
	Size         int64             `json:"size"`
	Labels       map[string]string `json:"labels,omitempty"`
	Architecture string            `json:"architecture,omitempty"`
	OS           string            `json:"os,omitempty"`
}

// PullProgress reports streaming progress during POST /images/create.
type PullProgress struct {
	Status  string `json:"status"`
	LayerID string `json:"layerId,omitempty"`
	Current int64  `json:"current,omitempty"`
	Total   int64  `json:"total,omitempty"`
	Percent int    `json:"percent"`
}

// ImageController is an optional capability interface implemented by *Client for local image
// inspection, listing, streaming pulls, and safe old-image pruning (preserving backward
// compatibility with existing Controller and PoolController test doubles).
type ImageController interface {
	InspectImage(ctx context.Context, imageRef string) (ImageInfo, error)
	ListImages(ctx context.Context) ([]ImageInfo, error)
	PullImage(ctx context.Context, imageRef string, onProgress func(PullProgress)) error
	RemoveImage(ctx context.Context, imageID string) error
}

// ValidateImageDigestID enforces the strict ^sha256:[a-f0-9]{64}$ security boundary for RemoveImage.
func ValidateImageDigestID(imageID string) error {
	if !validImageDigestPattern.MatchString(imageID) {
		return fmt.Errorf("%w: %q", ErrInvalidImageDigest, imageID)
	}
	return nil
}

// SplitImagePullRef splits an image reference (e.g. "lscr.io/linuxserver/chrome:latest",
// "localhost:5000/browser:v1", or "repo@sha256:...") into Docker's (fromImage, tag) query parameters.
func SplitImagePullRef(imageRef string) (fromImage, tag string) {
	ref := strings.TrimSpace(imageRef)
	if ref == "" {
		return "", ""
	}
	if atIdx := strings.Index(ref, "@"); atIdx > 0 {
		return ref[:atIdx], ref[atIdx+1:]
	}
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	if lastColon > lastSlash {
		return ref[:lastColon], ref[lastColon+1:]
	}
	return ref, "latest"
}

// InspectImage queries GET /v1.xx/images/{url.PathEscape(imageRef)}/json.
func (c *Client) InspectImage(ctx context.Context, imageRef string) (ImageInfo, error) {
	cleanRef := strings.TrimSpace(imageRef)
	if cleanRef == "" {
		return ImageInfo{}, errors.New("docker image reference must not be empty")
	}
	urlStr := c.endpoint("/images/" + url.PathEscape(cleanRef) + "/json")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return ImageInfo{}, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ImageInfo{}, fmt.Errorf("docker inspect image %q failed: %w", cleanRef, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return ImageInfo{}, fmt.Errorf("docker inspect image read body: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return ImageInfo{}, fmt.Errorf("%w: %s", ErrImageNotFound, cleanRef)
	}
	if resp.StatusCode != http.StatusOK {
		return ImageInfo{}, fmt.Errorf("docker inspect image %q returned HTTP %d: %s", cleanRef, resp.StatusCode, sanitizeErrBody(body))
	}

	var payload struct {
		ID           string            `json:"Id"`
		RepoTags     []string          `json:"RepoTags"`
		RepoDigests  []string          `json:"RepoDigests"`
		Created      string            `json:"Created"`
		Size         int64             `json:"Size"`
		Architecture string            `json:"Architecture"`
		OS           string            `json:"Os"`
		Labels       map[string]string `json:"Labels"`
		Config       struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ImageInfo{}, fmt.Errorf("docker inspect image decode JSON: %w", err)
	}

	var createdAt time.Time
	if raw := strings.TrimSpace(payload.Created); raw != "" {
		if ts, pErr := time.Parse(time.RFC3339Nano, raw); pErr == nil && ts.Year() > 1 {
			createdAt = ts
		} else if ts2, pErr2 := time.Parse(time.RFC3339, raw); pErr2 == nil && ts2.Year() > 1 {
			createdAt = ts2
		}
	}

	labels := make(map[string]string, len(payload.Labels)+len(payload.Config.Labels))
	for k, v := range payload.Labels {
		labels[k] = v
	}
	for k, v := range payload.Config.Labels {
		labels[k] = v
	}

	return ImageInfo{
		ID:           strings.TrimSpace(payload.ID),
		RepoTags:     append([]string(nil), payload.RepoTags...),
		RepoDigests:  append([]string(nil), payload.RepoDigests...),
		Created:      createdAt,
		Size:         payload.Size,
		Labels:       labels,
		Architecture: strings.TrimSpace(payload.Architecture),
		OS:           strings.TrimSpace(payload.OS),
	}, nil
}

// ListImages queries GET /v1.xx/images/json.
func (c *Client) ListImages(ctx context.Context) ([]ImageInfo, error) {
	urlStr := c.endpoint("/images/json")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker list images failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, fmt.Errorf("docker list images read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker list images returned HTTP %d: %s", resp.StatusCode, sanitizeErrBody(body))
	}

	var items []struct {
		ID          string            `json:"Id"`
		RepoTags    []string          `json:"RepoTags"`
		RepoDigests []string          `json:"RepoDigests"`
		Created     int64             `json:"Created"`
		Size        int64             `json:"Size"`
		Labels      map[string]string `json:"Labels"`
	}
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("docker list images decode JSON: %w", err)
	}

	out := make([]ImageInfo, 0, len(items))
	for _, it := range items {
		var createdAt time.Time
		if it.Created > 0 {
			createdAt = time.Unix(it.Created, 0).UTC()
		}
		var labels map[string]string
		if len(it.Labels) > 0 {
			labels = make(map[string]string, len(it.Labels))
			for k, v := range it.Labels {
				labels[k] = v
			}
		}
		out = append(out, ImageInfo{
			ID:          strings.TrimSpace(it.ID),
			RepoTags:    append([]string(nil), it.RepoTags...),
			RepoDigests: append([]string(nil), it.RepoDigests...),
			Created:     createdAt,
			Size:        it.Size,
			Labels:      labels,
		})
	}
	return out, nil
}

// PullImage calls POST /v1.xx/images/create?fromImage=...&tag=... and streams NDJSON lines via bufio.Scanner
// (constant memory footprint safe for mem_limit: 96m), computing smooth 0..100 progress across layers.
func (c *Client) PullImage(ctx context.Context, imageRef string, onProgress func(PullProgress)) error {
	fromImage, tag := SplitImagePullRef(imageRef)
	if fromImage == "" {
		return errors.New("docker pull image reference must not be empty")
	}

	q := url.Values{}
	q.Set("fromImage", fromImage)
	if tag != "" {
		q.Set("tag", tag)
	}
	urlStr := c.endpoint("/images/create?" + q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, urlStr, nil)
	if err != nil {
		return err
	}

	httpCli := c.pullClient
	if httpCli == nil {
		httpCli = c.httpClient
	}
	resp, err := httpCli.Do(req)
	if err != nil {
		return fmt.Errorf("docker pull %q failed: %w", imageRef, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
		return fmt.Errorf("docker pull %q returned HTTP %d: %s", imageRef, resp.StatusCode, sanitizeErrBody(body))
	}

	type layerState struct {
		dlCur int64
		dlTot int64
		exCur int64
		exTot int64
		done  bool
	}
	layers := make(map[string]*layerState)
	maxPct := 0

	calcPercent := func() int {
		if len(layers) == 0 {
			return maxPct
		}
		var weightedCur float64
		var weightedTot float64
		for _, ls := range layers {
			switch {
			case ls.done:
				unit := float64(ls.dlTot)
				if unit <= 0 {
					unit = float64(ls.exTot)
				}
				if unit <= 0 {
					unit = 1024 * 1024
				}
				weightedCur += unit
				weightedTot += unit
			case ls.dlTot > 0 || ls.exTot > 0:
				unit := float64(ls.dlTot)
				if float64(ls.exTot) > unit {
					unit = float64(ls.exTot)
				}
				dlRatio := 0.0
				if ls.dlTot > 0 {
					dlRatio = float64(ls.dlCur) / float64(ls.dlTot)
					if dlRatio > 1 {
						dlRatio = 1
					}
				}
				exRatio := 0.0
				if ls.exTot > 0 {
					exRatio = float64(ls.exCur) / float64(ls.exTot)
					if exRatio > 1 {
						exRatio = 1
					}
				} else if ls.dlTot > 0 && ls.dlCur >= ls.dlTot {
					dlRatio = 1
				}
				weightedCur += unit * (0.65*dlRatio + 0.35*exRatio)
				weightedTot += unit
			default:
				weightedTot += 1024 * 1024
			}
		}
		if weightedTot <= 0 {
			return maxPct
		}
		pct := int((weightedCur / weightedTot) * 99.0)
		if pct < 1 && weightedCur > 0 {
			pct = 1
		}
		if pct > 99 {
			pct = 99
		}
		if pct > maxPct {
			maxPct = pct
		}
		return maxPct
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 32*1024), 512*1024)
	lastStatus := "Pulling image"

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var evt struct {
			Status      string `json:"status"`
			ID          string `json:"id"`
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
			ProgressDetail struct {
				Current int64 `json:"current"`
				Total   int64 `json:"total"`
			} `json:"progressDetail"`
		}
		if jErr := json.Unmarshal([]byte(line), &evt); jErr != nil {
			continue
		}
		errMsg := strings.TrimSpace(evt.ErrorDetail.Message)
		if errMsg == "" {
			errMsg = strings.TrimSpace(evt.Error)
		}
		if errMsg != "" {
			return fmt.Errorf("docker pull %q stream error: %s", imageRef, errMsg)
		}

		status := strings.TrimSpace(evt.Status)
		if status != "" {
			lastStatus = status
		}
		layerID := strings.TrimSpace(evt.ID)
		if layerID != "" {
			ls, ok := layers[layerID]
			if !ok {
				ls = &layerState{}
				layers[layerID] = ls
			}
			lowStatus := strings.ToLower(status)
			switch {
			case strings.Contains(lowStatus, "pull complete") || strings.Contains(lowStatus, "already exists"):
				ls.done = true
			case strings.Contains(lowStatus, "download complete"):
				if ls.dlTot > 0 {
					ls.dlCur = ls.dlTot
				}
			case strings.Contains(lowStatus, "downloading"):
				if evt.ProgressDetail.Total > 0 {
					ls.dlTot = evt.ProgressDetail.Total
				}
				if evt.ProgressDetail.Current > 0 {
					ls.dlCur = evt.ProgressDetail.Current
				}
			case strings.Contains(lowStatus, "extracting"):
				if ls.dlTot > 0 {
					ls.dlCur = ls.dlTot
				}
				if evt.ProgressDetail.Total > 0 {
					ls.exTot = evt.ProgressDetail.Total
				}
				if evt.ProgressDetail.Current > 0 {
					ls.exCur = evt.ProgressDetail.Current
				}
			}
		}

		pct := calcPercent()
		lowAll := strings.ToLower(status)
		if strings.HasPrefix(lowAll, "status: downloaded newer image") || strings.HasPrefix(lowAll, "status: image is up to date") {
			pct = 100
			maxPct = 100
		}

		if onProgress != nil {
			onProgress(PullProgress{
				Status:  status,
				LayerID: layerID,
				Current: evt.ProgressDetail.Current,
				Total:   evt.ProgressDetail.Total,
				Percent: pct,
			})
		}
	}

	if sErr := scanner.Err(); sErr != nil {
		return fmt.Errorf("docker pull %q read stream: %w", imageRef, sErr)
	}
	if onProgress != nil && maxPct < 100 {
		onProgress(PullProgress{
			Status:  lastStatus,
			Percent: 100,
		})
	}
	return nil
}

// RemoveImage calls DELETE /v1.xx/images/{imageID}?force=false after strictly validating ^sha256:[a-f0-9]{64}$.
// Never sets force=true so images still referenced by any container or tag are safely protected by Docker.
func (c *Client) RemoveImage(ctx context.Context, imageID string) error {
	cleanID := strings.TrimSpace(imageID)
	if err := ValidateImageDigestID(cleanID); err != nil {
		return err
	}
	urlStr := c.endpoint("/images/" + cleanID + "?force=false")
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, urlStr, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("docker remove image %q failed: %w", cleanID, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %s", ErrImageNotFound, cleanID)
	}
	return fmt.Errorf("docker remove image %q returned HTTP %d: %s", cleanID, resp.StatusCode, sanitizeErrBody(body))
}
