package dockerctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	dockerMaxAPIVerPattern  = regexp.MustCompile(`(?i)maximum supported api version is\s+v?([0-9]+\.[0-9]+)`)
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

// ContainerNetwork represents a Docker container's endpoint on a specific Docker network.
type ContainerNetwork struct {
	IPAddress           string `json:"IPAddress"`
	IPPrefixLen         int    `json:"IPPrefixLen"`
	GlobalIPv6Address   string `json:"GlobalIPv6Address"`
	GlobalIPv6PrefixLen int    `json:"GlobalIPv6PrefixLen"`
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
	Networks  map[string]ContainerNetwork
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
	baseURL     string
	mu          sync.RWMutex
	apiVersion  string
	cpuCFSOff   atomic.Bool
	memLimitOff atomic.Bool
	seccompOff  atomic.Bool
	httpClient  *http.Client
	pullClient  *http.Client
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

// APIVersion returns the currently active Docker Engine API version prefix (e.g. "v1.45" or negotiated "v1.43").
func (c *Client) APIVersion() string {
	c.mu.RLock()
	v := c.apiVersion
	c.mu.RUnlock()
	return v
}

func (c *Client) endpoint(path string) string {
	ver := c.APIVersion()
	if ver == "" || path == "/_ping" {
		return c.baseURL + path
	}
	return c.baseURL + "/" + ver + path
}

func parseDockerAPIVersion(raw string) (major, minor int, ok bool) {
	s := strings.TrimPrefix(strings.TrimSpace(strings.ToLower(raw)), "v")
	parts := strings.Split(s, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return 0, 0, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || maj < 1 || min < 0 {
		return 0, 0, false
	}
	return maj, min, true
}

// negotiateAPIVersion clamps c.apiVersion down to serverMax when the daemon's maximum supported API
// version is lower than the configured client version (e.g. Synology DSM Docker API 1.41/1.43 vs v1.45).
func (c *Client) negotiateAPIVersion(serverMax string) (bool, string) {
	srvMaj, srvMin, ok := parseDockerAPIVersion(serverMax)
	if !ok || (srvMaj == 1 && srvMin < 24) {
		return false, c.APIVersion()
	}
	target := fmt.Sprintf("v%d.%d", srvMaj, srvMin)

	c.mu.Lock()
	defer c.mu.Unlock()

	prev := c.apiVersion
	if prev != "" {
		curMaj, curMin, curOK := parseDockerAPIVersion(prev)
		if curOK && (curMaj < srvMaj || (curMaj == srvMaj && curMin <= srvMin)) {
			return false, prev
		}
	}
	c.apiVersion = target
	if prev != "" {
		log.Printf("[ange-chrome] negotiated Docker API version %s -> %s (daemon maximum)", prev, target)
	}
	return true, target
}

func extractMaxSupportedAPIVersion(hdr http.Header, body []byte) string {
	if m := dockerMaxAPIVerPattern.FindSubmatch(body); len(m) == 2 {
		return string(m[1])
	}
	lower := strings.ToLower(string(body))
	if strings.Contains(lower, "client version") && strings.Contains(lower, "too new") && hdr != nil {
		if v := strings.TrimSpace(hdr.Get("Api-Version")); v != "" {
			return v
		}
	}
	return ""
}

func isNanoCPUsUnsupportedError(statusCode int, body []byte) bool {
	if statusCode != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(string(body))
	if !strings.Contains(lower, "nanocpus") {
		return false
	}
	return strings.Contains(lower, "cfs") ||
		strings.Contains(lower, "cgroup") ||
		strings.Contains(lower, "can not be set") ||
		strings.Contains(lower, "cannot be set") ||
		strings.Contains(lower, "not supported")
}

func isMemoryLimitUnsupportedError(statusCode int, body []byte) bool {
	if statusCode != http.StatusBadRequest && statusCode != http.StatusInternalServerError {
		return false
	}
	lower := strings.ToLower(string(body))
	if !strings.Contains(lower, "memory") || strings.Contains(lower, "minimum memory limit") {
		return false
	}
	return strings.Contains(lower, "does not support") ||
		strings.Contains(lower, "not supported") ||
		(strings.Contains(lower, "cgroup") && strings.Contains(lower, "not mounted")) ||
		strings.Contains(lower, "can not be set") ||
		strings.Contains(lower, "cannot be set")
}

func isSeccompUnsupportedError(statusCode int, body []byte) bool {
	if statusCode != http.StatusBadRequest && statusCode != http.StatusInternalServerError {
		return false
	}
	lower := strings.ToLower(string(body))
	if !strings.Contains(lower, "seccomp") {
		return false
	}
	return strings.Contains(lower, "not enabled") ||
		strings.Contains(lower, "not supported") ||
		strings.Contains(lower, "unsupported") ||
		strings.Contains(lower, "does not support") ||
		strings.Contains(lower, "not compiled")
}

func filterSeccompOpts(opts []string) (filtered []string, hasSeccomp bool) {
	if len(opts) == 0 {
		return nil, false
	}
	filtered = make([]string, 0, len(opts))
	for _, opt := range opts {
		trimmed := strings.TrimSpace(opt)
		if strings.HasPrefix(strings.ToLower(trimmed), "seccomp") {
			hasSeccomp = true
			continue
		}
		filtered = append(filtered, opt)
	}
	return filtered, hasSeccomp
}

// doAPI executes a Docker Engine API request and automatically downgrades & retries once when
// the daemon rejects the client API version as too new (HTTP 400 "client version ... is too new").
// Non-400 responses (including 200 streaming image pulls) are returned untouched without buffering.
func (c *Client) doAPI(ctx context.Context, httpCli *http.Client, method, path, contentType string, payload []byte) (*http.Response, error) {
	if httpCli == nil {
		httpCli = c.httpClient
	}
	buildReq := func() (*http.Request, error) {
		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.endpoint(path), bodyReader)
		if err != nil {
			return nil, err
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		return req, nil
	}

	req, err := buildReq()
	if err != nil {
		return nil, err
	}
	resp, err := httpCli.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusBadRequest {
		return resp, nil
	}

	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if maxVer := extractMaxSupportedAPIVersion(resp.Header, errBody); maxVer != "" {
		// Another request may already have lowered the shared version while
		// this request was in flight. Retry only if its actual URL changes.
		c.negotiateAPIVersion(maxVer)
		retryReq, rErr := buildReq()
		if rErr != nil {
			_ = resp.Body.Close()
			return nil, rErr
		}
		if retryReq.URL.String() != req.URL.String() {
			_ = resp.Body.Close()
			return httpCli.Do(retryReq)
		}
	}
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(errBody))
	return resp, nil
}

// Ping checks connectivity to the Docker daemon or socket-proxy via GET /_ping and negotiates API version when lower.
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
	if srvVer := strings.TrimSpace(resp.Header.Get("Api-Version")); srvVer != "" {
		c.negotiateAPIVersion(srvVer)
	}
	return nil
}

// InspectContainer queries GET /v1.xx/containers/{name}/json and extracts runtime State, Config.Labels, and Mounts.
func (c *Client) InspectContainer(ctx context.Context, name string) (ContainerState, error) {
	resp, err := c.doAPI(ctx, c.httpClient, http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", "", nil)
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
		Mounts          []MountPoint `json:"Mounts"`
		NetworkSettings struct {
			Networks map[string]ContainerNetwork `json:"Networks"`
		} `json:"NetworkSettings"`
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
	var networks map[string]ContainerNetwork
	if len(payload.NetworkSettings.Networks) > 0 {
		networks = make(map[string]ContainerNetwork, len(payload.NetworkSettings.Networks))
		for k, v := range payload.NetworkSettings.Networks {
			networks[k] = v
		}
	}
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
		Networks:  networks,
	}, nil
}

// ListManagedContainers queries GET /v1.xx/containers/json?all=1&filters=... for containers labeled ange.chrome.managed=true.
func (c *Client) ListManagedContainers(ctx context.Context) ([]ManagedContainer, error) {
	filterJSON := `{"label":["` + LabelManaged + `=true"]}`
	resp, err := c.doAPI(ctx, c.httpClient, http.MethodGet, "/containers/json?all=1&filters="+url.QueryEscape(filterJSON), "", nil)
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

	secOpts := append([]string(nil), spec.SecurityOpt...)
	filteredNonSeccomp, hasSeccompOpt := filterSeccompOpts(secOpts)
	sentSeccomp := false
	if c.seccompOff.Load() && hasSeccompOpt {
		secOpts = filteredNonSeccomp
	} else if hasSeccompOpt {
		sentSeccomp = true
	}

	hostCfg := map[string]any{
		"Binds":         append([]string(nil), spec.Binds...),
		"RestartPolicy": map[string]any{"Name": restartPolicy},
	}
	if len(secOpts) > 0 || !c.seccompOff.Load() {
		hostCfg["SecurityOpt"] = secOpts
	}
	if spec.NetworkMode != "" {
		hostCfg["NetworkMode"] = spec.NetworkMode
	}
	if spec.ShmSize > 0 {
		hostCfg["ShmSize"] = spec.ShmSize
	}
	sentMemory := false
	if spec.Memory > 0 && !c.memLimitOff.Load() {
		hostCfg["Memory"] = spec.Memory
		sentMemory = true
	}
	sentNanoCPUs := false
	if spec.NanoCPUs > 0 && !c.cpuCFSOff.Load() {
		hostCfg["NanoCPUs"] = spec.NanoCPUs
		sentNanoCPUs = true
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

	createPath := "/containers/create?name=" + url.QueryEscape(spec.Name)
	doCreate := func() (*http.Response, []byte, error) {
		rawJSON, mErr := json.Marshal(payload)
		if mErr != nil {
			return nil, nil, fmt.Errorf("marshal create container payload: %w", mErr)
		}
		resp, rErr := c.doAPI(ctx, c.httpClient, http.MethodPost, createPath, "application/json", rawJSON)
		if rErr != nil {
			return nil, nil, fmt.Errorf("docker create %q failed: %w", spec.Name, rErr)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
		return resp, body, nil
	}

	var (
		resp *http.Response
		body []byte
		err  error
	)
	for attempt := 0; attempt < 4; attempt++ {
		resp, body, err = doCreate()
		if err != nil {
			return "", err
		}
		if resp.StatusCode == http.StatusCreated {
			break
		}
		switch {
		case sentNanoCPUs && isNanoCPUsUnsupportedError(resp.StatusCode, body):
			c.cpuCFSOff.Store(true)
			sentNanoCPUs = false
			delete(hostCfg, "NanoCPUs")
			log.Printf("[ange-chrome] docker host kernel does not support CPU CFS quota (NanoCPUs); retrying container %q without CPU limit", spec.Name)
			continue
		case sentMemory && isMemoryLimitUnsupportedError(resp.StatusCode, body):
			c.memLimitOff.Store(true)
			sentMemory = false
			delete(hostCfg, "Memory")
			log.Printf("[ange-chrome] docker host kernel does not support memory cgroup limit; retrying container %q without Memory limit", spec.Name)
			continue
		case sentSeccomp && isSeccompUnsupportedError(resp.StatusCode, body):
			c.seccompOff.Store(true)
			sentSeccomp = false
			if len(filteredNonSeccomp) > 0 {
				hostCfg["SecurityOpt"] = filteredNonSeccomp
			} else {
				delete(hostCfg, "SecurityOpt")
			}
			log.Printf("[ange-chrome] docker host kernel does not support seccomp SecurityOpt; retrying container %q without seccomp option", spec.Name)
			continue
		}
		break
	}
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("docker create %q returned HTTP %d: %s", spec.Name, resp.StatusCode, sanitizeErrBody(body))
	}

	var created struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		return "", fmt.Errorf("docker create %q decode response: %w", spec.Name, err)
	}
	if strings.TrimSpace(created.ID) == "" {
		return "", fmt.Errorf("docker create %q missing container ID", spec.Name)
	}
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
	resp, err := c.doAPI(ctx, c.httpClient, http.MethodDelete, "/containers/"+url.PathEscape(name)+q, "", nil)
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
	resp, err := c.doAPI(ctx, c.httpClient, http.MethodPost, "/containers/"+url.PathEscape(name)+"/start", "", nil)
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
	resp, err := c.doAPI(ctx, c.httpClient, http.MethodPost, "/containers/"+url.PathEscape(name)+"/stop?t="+strconv.Itoa(timeoutSec), "", nil)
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
