package dockerctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	LabelManaged        = "ange.chrome.managed"
	LabelWorkspaceKey   = "ange.chrome.workspace"
	LabelNamespace      = "ange.chrome.namespace"
	LabelUserID         = "ange.chrome.user"
	LabelSlug           = "ange.chrome.slug"
	LabelUIMode         = "ange.chrome.ui_mode"
	LabelPolicyDir      = "ange.chrome.policy_dir"
	LabelKioskMode      = "ange.chrome.kiosk_mode"
	LabelScrollbarStyle = "ange.chrome.scrollbar_style"
	LabelFontConfig     = "ange.chrome.font_config"
	LabelInitHash       = "ange.chrome.init_hash"
	LabelExtTemplates   = "ange-chrome.ext-templates"
)

var (
	// ErrContainerNotFound indicates the target container does not exist on the Docker daemon.
	ErrContainerNotFound = errors.New("docker target container not found")

	// ErrImageNotFound indicates the target image does not exist on the local Docker daemon.
	ErrImageNotFound = errors.New("docker target image not found")

	// ErrInvalidImageDigest rejects any RemoveImage call that does not strictly match ^sha256:[a-f0-9]{64}$.
	ErrInvalidImageDigest = errors.New("docker image ID violates digest guard (^sha256:[a-f0-9]{64}$)")

	// ErrUnmanagedContainerName rejects any CreateContainer or RemoveContainer call that does not match ^ange-chrome-u-[a-z0-9-]+$.
	ErrUnmanagedContainerName = errors.New("docker container name violates managed naming guard (^ange-chrome-u-[a-z0-9-]+$)")

	managedContainerPattern = regexp.MustCompile(`^ange-chrome-u-[a-z0-9-]+$`)
	validImageDigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// DialContextFunc matches net.Dialer.DialContext.
type DialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// MountPoint represents a bind/volume mount inspected from a Docker container.
type MountPoint struct {
	Type        string `json:"Type"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	RW          bool   `json:"RW"`
}

// ContainerState represents the subset of Docker ContainerInspect used by AnGe-Chrome.
type ContainerState struct {
	ID        string
	Name      string
	ImageID   string
	ImageRef  string
	Running   bool
	Status    string
	ExitCode  int
	Error     string
	StartedAt time.Time
	Env       []string
	Labels    map[string]string
	Mounts    []MountPoint
}

// ManagedContainer summarizes a managed user browser container returned by ListManagedContainers.
type ManagedContainer struct {
	ID       string
	Name     string
	ImageID  string
	ImageRef string
	State    string
	Status   string
	Labels   map[string]string
}

// CreateContainerSpec specifies configuration for creating a managed user browser container.
type CreateContainerSpec struct {
	Name          string
	Hostname      string
	Image         string
	Env           []string
	Labels        map[string]string
	Binds         []string
	NetworkMode   string
	ShmSize       int64
	Memory        int64
	NanoCPUs      int64
	SecurityOpt   []string
	RestartPolicy string
}

// Controller defines the minimal Docker container lifecycle interface required by lifecycle.Manager.
type Controller interface {
	Ping(ctx context.Context) error
	InspectContainer(ctx context.Context, name string) (ContainerState, error)
	StartContainer(ctx context.Context, name string) error
	StopContainer(ctx context.Context, name string, timeoutSec int) error
}

// PoolController extends Controller with dynamic multi-user container creation, listing, and removal.
type PoolController interface {
	Controller
	ListManagedContainers(ctx context.Context) ([]ManagedContainer, error)
	CreateContainer(ctx context.Context, spec CreateContainerSpec) (string, error)
	RemoveContainer(ctx context.Context, name string, force bool) error
}

// ValidateManagedContainerName enforces the strict ^ange-chrome-u-[a-z0-9-]+$ security boundary.
func ValidateManagedContainerName(name string) error {
	if !managedContainerPattern.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrUnmanagedContainerName, name)
	}
	return nil
}

// Client is a zero-dependency Docker Engine HTTP API client supporting TCP and Unix Domain Sockets.
type Client struct {
	baseURL    string
	apiVersion string
	httpClient *http.Client
	pullClient *http.Client
}

// NewClient constructs a Docker Engine client for unix:///path, /path.sock, http(s)://host:port, tcp://host:port, or host:port.
func NewClient(addr string, apiVersion string) (*Client, error) {
	return NewClientWithDialer(addr, apiVersion, nil)
}

// NewClientWithDialer constructs a Docker Engine client with an optional custom dialer (nil uses net.Dialer).
func NewClientWithDialer(addr string, apiVersion string, customDial DialContextFunc) (*Client, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, errors.New("docker address must not be empty")
	}

	version := strings.Trim(strings.TrimSpace(apiVersion), "/")
	if version != "" && !strings.HasPrefix(version, "v") {
		version = "v" + version
	}

	dialFn := customDial
	if dialFn == nil {
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		dialFn = dialer.DialContext
	}

	transport := &http.Transport{
		MaxIdleConns:          8,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 35 * time.Second,
	}

	var baseURL string
	switch {
	case strings.HasPrefix(addr, "unix://"):
		sockPath := strings.TrimPrefix(addr, "unix://")
		if sockPath == "" {
			return nil, errors.New("empty unix socket path in docker address")
		}
		baseURL = "http://docker"
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialFn(ctx, "unix", sockPath)
		}
	case strings.HasPrefix(addr, "/"):
		sockPath := addr
		baseURL = "http://docker"
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialFn(ctx, "unix", sockPath)
		}
	case strings.HasPrefix(addr, "tcp://"):
		hostPort := strings.TrimRight(strings.TrimPrefix(addr, "tcp://"), "/")
		baseURL = "http://" + hostPort
		transport.DialContext = dialFn
	case strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://"):
		u, err := url.Parse(addr)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("invalid docker HTTP URL %q", addr)
		}
		baseURL = strings.TrimRight(addr, "/")
		transport.DialContext = dialFn
	default:
		baseURL = "http://" + strings.TrimRight(addr, "/")
		transport.DialContext = dialFn
	}

	pullTransport := transport.Clone()
	pullTransport.ResponseHeaderTimeout = 2 * time.Minute

	return &Client{
		baseURL:    baseURL,
		apiVersion: version,
		httpClient: &http.Client{Transport: transport},
		pullClient: &http.Client{Transport: pullTransport},
	}, nil
}

func (c *Client) endpoint(path string) string {
	if c.apiVersion == "" || path == "/_ping" {
		return c.baseURL + path
	}
	return c.baseURL + "/" + c.apiVersion + path
}

// Ping checks connectivity to the Docker daemon or socket-proxy via GET /_ping.
func (c *Client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/_ping", nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("docker ping failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker ping returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// InspectContainer queries GET /v1.xx/containers/{name}/json and extracts runtime State, Config.Labels, and Mounts.
func (c *Client) InspectContainer(ctx context.Context, name string) (ContainerState, error) {
	urlStr := c.endpoint("/containers/" + url.PathEscape(name) + "/json")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return ContainerState{}, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ContainerState{}, fmt.Errorf("docker inspect %q failed: %w", name, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return ContainerState{}, fmt.Errorf("docker inspect read body: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return ContainerState{}, fmt.Errorf("%w: %s", ErrContainerNotFound, name)
	}
	if resp.StatusCode != http.StatusOK {
		return ContainerState{}, fmt.Errorf("docker inspect %q returned HTTP %d: %s", name, resp.StatusCode, sanitizeErrBody(body))
	}

	var payload struct {
		ID    string `json:"Id"`
		Name  string `json:"Name"`
		Image string `json:"Image"`
		State struct {
			Status    string `json:"Status"`
			Running   bool   `json:"Running"`
			ExitCode  int    `json:"ExitCode"`
			Error     string `json:"Error"`
			StartedAt string `json:"StartedAt"`
		} `json:"State"`
		Config struct {
			Image  string            `json:"Image"`
			Env    []string          `json:"Env"`
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		Mounts []MountPoint `json:"Mounts"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ContainerState{}, fmt.Errorf("docker inspect decode JSON: %w", err)
	}
	var startedAt time.Time
	if raw := strings.TrimSpace(payload.State.StartedAt); raw != "" {
		if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil && ts.Year() > 1 {
			startedAt = ts
		}
	}
	labels := make(map[string]string, len(payload.Config.Labels))
	for k, v := range payload.Config.Labels {
		labels[k] = v
	}
	envCopy := make([]string, len(payload.Config.Env))
	copy(envCopy, payload.Config.Env)
	return ContainerState{
		ID:        payload.ID,
		Name:      strings.TrimPrefix(payload.Name, "/"),
		ImageID:   strings.TrimSpace(payload.Image),
		ImageRef:  strings.TrimSpace(payload.Config.Image),
		Running:   payload.State.Running,
		Status:    payload.State.Status,
		ExitCode:  payload.State.ExitCode,
		Error:     payload.State.Error,
		StartedAt: startedAt,
		Env:       envCopy,
		Labels:    labels,
		Mounts:    payload.Mounts,
	}, nil
}

// ListManagedContainers queries GET /v1.xx/containers/json?all=1&filters=... for containers labeled ange.chrome.managed=true.
func (c *Client) ListManagedContainers(ctx context.Context) ([]ManagedContainer, error) {
	filterJSON := `{"label":["` + LabelManaged + `=true"]}`
	urlStr := c.endpoint("/containers/json?all=1&filters=" + url.QueryEscape(filterJSON))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker list managed containers failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, fmt.Errorf("docker list managed containers read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker list managed containers returned HTTP %d: %s", resp.StatusCode, sanitizeErrBody(body))
	}

	var items []struct {
		ID      string            `json:"Id"`
		Names   []string          `json:"Names"`
		Image   string            `json:"Image"`
		ImageID string            `json:"ImageID"`
		State   string            `json:"State"`
		Status  string            `json:"Status"`
		Labels  map[string]string `json:"Labels"`
	}
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("docker list managed containers decode JSON: %w", err)
	}

	out := make([]ManagedContainer, 0, len(items))
	for _, it := range items {
		if it.Labels[LabelManaged] != "true" {
			continue
		}
		var cname string
		for _, n := range it.Names {
			trimmed := strings.TrimPrefix(n, "/")
			if managedContainerPattern.MatchString(trimmed) {
				cname = trimmed
				break
			}
		}
		if cname == "" {
			continue
		}
		labels := make(map[string]string, len(it.Labels))
		for k, v := range it.Labels {
			labels[k] = v
		}
		out = append(out, ManagedContainer{
			ID:       it.ID,
			Name:     cname,
			ImageID:  strings.TrimSpace(it.ImageID),
			ImageRef: strings.TrimSpace(it.Image),
			State:    it.State,
			Status:   it.Status,
			Labels:   labels,
		})
	}
	return out, nil
}

// CreateContainer calls POST /v1.xx/containers/create?name=<spec.Name> after enforcing ^ange-chrome-u-[a-z0-9-]+$.
func (c *Client) CreateContainer(ctx context.Context, spec CreateContainerSpec) (string, error) {
	if err := ValidateManagedContainerName(spec.Name); err != nil {
		return "", err
	}
	if strings.TrimSpace(spec.Image) == "" {
		return "", errors.New("container image must not be empty")
	}

	labels := make(map[string]string, len(spec.Labels)+1)
	for k, v := range spec.Labels {
		labels[k] = v
	}
	labels[LabelManaged] = "true"

	hostname := strings.TrimSpace(spec.Hostname)
	if hostname == "" {
		hostname = spec.Name
	}
	restartPolicy := strings.TrimSpace(spec.RestartPolicy)
	if restartPolicy == "" {
		restartPolicy = "no"
	}

	hostCfg := map[string]any{
		"Binds":         append([]string(nil), spec.Binds...),
		"SecurityOpt":   append([]string(nil), spec.SecurityOpt...),
		"RestartPolicy": map[string]any{"Name": restartPolicy},
	}
	if spec.NetworkMode != "" {
		hostCfg["NetworkMode"] = spec.NetworkMode
	}
	if spec.ShmSize > 0 {
		hostCfg["ShmSize"] = spec.ShmSize
	}
	if spec.Memory > 0 {
		hostCfg["Memory"] = spec.Memory
	}
	if spec.NanoCPUs > 0 {
		hostCfg["NanoCPUs"] = spec.NanoCPUs
	}

	payload := map[string]any{
		"Hostname":   hostname,
		"Image":      spec.Image,
		"Env":        append([]string(nil), spec.Env...),
		"Labels":     labels,
		"HostConfig": hostCfg,
	}
	if netName := strings.TrimSpace(spec.NetworkMode); netName != "" &&
		netName != "bridge" && netName != "host" && netName != "none" && !strings.HasPrefix(netName, "container:") {
		payload["NetworkingConfig"] = map[string]any{
			"EndpointsConfig": map[string]any{
				netName: map[string]any{
					"Aliases": []string{spec.Name},
				},
			},
		}
	}

	rawJSON, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal create container payload: %w", err)
	}

	urlStr := c.endpoint("/containers/create?name=" + url.QueryEscape(spec.Name))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, urlStr, bytes.NewReader(rawJSON))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("docker create %q failed: %w", spec.Name, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("docker create %q returned HTTP %d: %s", spec.Name, resp.StatusCode, sanitizeErrBody(body))
	}

	var created struct {
		ID string `json:"Id"`
	}
	_ = json.Unmarshal(body, &created)
	return created.ID, nil
}

// RemoveContainer calls DELETE /v1.xx/containers/{name}?force=1 after enforcing ^ange-chrome-u-[a-z0-9-]+$.
func (c *Client) RemoveContainer(ctx context.Context, name string, force bool) error {
	if err := ValidateManagedContainerName(name); err != nil {
		return err
	}
	q := ""
	if force {
		q = "?force=1"
	}
	urlStr := c.endpoint("/containers/" + url.PathEscape(name) + q)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, urlStr, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("docker remove %q failed: %w", name, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("docker remove %q returned HTTP %d: %s", name, resp.StatusCode, sanitizeErrBody(body))
}

// StartContainer calls POST /v1.xx/containers/{name}/start; HTTP 204 and 304 are both treated as success.
func (c *Client) StartContainer(ctx context.Context, name string) error {
	urlStr := c.endpoint("/containers/" + url.PathEscape(name) + "/start")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, urlStr, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("docker start %q failed: %w", name, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		return nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %s", ErrContainerNotFound, name)
	}
	return fmt.Errorf("docker start %q returned HTTP %d: %s", name, resp.StatusCode, sanitizeErrBody(body))
}

// StopContainer calls POST /v1.xx/containers/{name}/stop?t=<timeoutSec>; HTTP 204 and 304 are both treated as success.
func (c *Client) StopContainer(ctx context.Context, name string, timeoutSec int) error {
	if timeoutSec <= 0 {
		timeoutSec = 20
	}
	urlStr := c.endpoint("/containers/" + url.PathEscape(name) + "/stop?t=" + strconv.Itoa(timeoutSec))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, urlStr, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("docker stop %q failed: %w", name, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		return nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %s", ErrContainerNotFound, name)
	}
	return fmt.Errorf("docker stop %q returned HTTP %d: %s", name, resp.StatusCode, sanitizeErrBody(body))
}

func sanitizeErrBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}
