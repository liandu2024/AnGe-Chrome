package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/initscripts"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
)

// CapacityReachedError is returned when active browser containers reach maxActiveBrowsers
// and all occupied slots are protected or still transitioning.
type CapacityReachedError struct {
	Active    int `json:"active"`
	MaxActive int `json:"maxActive"`
}

func (e *CapacityReachedError) Error() string {
	return fmt.Sprintf("当前并发云浏览器席位已满（%d/%d），请稍后重试或在控制台调高上限", e.Active, e.MaxActive)
}

// WorkspaceSnapshot aggregates persistent workspace metadata and live container status for /admin.
type WorkspaceSnapshot struct {
	WorkspaceKey    string         `json:"workspaceKey"`
	Namespace       string         `json:"namespace"`
	UserID          string         `json:"userId"`
	UserName        string         `json:"userName,omitempty"`
	SourceName      string         `json:"sourceName,omitempty"`
	Slug            string         `json:"slug"`
	ContainerName   string         `json:"containerName"`
	UIMode          string         `json:"uiMode"`
	ContainerExists bool           `json:"containerExists"`
	RevokedBefore   int64          `json:"revokedBefore,omitempty"`
	CreatedAt       int64          `json:"createdAt"`
	Status          StatusSnapshot `json:"status"`
}

// PoolSummary summarizes global concurrency pool metrics for /admin overview.
type PoolSummary struct {
	Enabled           bool   `json:"enabled"`
	ActiveBrowsers    int    `json:"activeBrowsers"`
	MaxActiveBrowsers int    `json:"maxActiveBrowsers"`
	TotalWorkspaces   int    `json:"totalWorkspaces"`
	TotalActiveWS     int64  `json:"totalActiveWs"`
	DefaultUIMode     string `json:"defaultUiMode"`
	Network           string `json:"network,omitempty"`
	HostDataDir       string `json:"hostDataDir,omitempty"`
}

// WorkspaceInstance encapsulates an isolated per-workspace Manager, reverse proxy, driver, and CDP client.
type WorkspaceInstance struct {
	Identity store.WorkspaceIdentity
	Driver   driver.BrowserDriver
	CDP      cdp.Inspector
	Manager  *Manager
	Proxy    *proxy.Handler

	mu               sync.RWMutex
	targetUIMode     string
	containerUIMode  string
	containerExists  bool
	appLauncherPort  int
	appLauncherToken string
}

// UIMode returns the target UI mode ("standard" or "immersive") configured for this workspace.
func (w *WorkspaceInstance) UIMode() string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.targetUIMode == store.UIModeImmersive {
		return store.UIModeImmersive
	}
	return store.UIModeStandard
}

func (w *WorkspaceInstance) setTargetUIMode(mode string) {
	w.mu.Lock()
	w.targetUIMode = mode
	w.mu.Unlock()
}

func (w *WorkspaceInstance) setContainerMeta(exists bool, uiMode string) {
	w.mu.Lock()
	w.containerExists = exists
	if uiMode != "" {
		w.containerUIMode = uiMode
	}
	w.mu.Unlock()
}

func (w *WorkspaceInstance) containerMeta() (exists bool, uiMode string) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.containerExists, w.containerUIMode
}

func (w *WorkspaceInstance) setAppLauncher(port int, token string) {
	tok := strings.TrimSpace(token)
	if port <= 0 {
		port = config.DefaultAppLauncherPort
	}
	w.mu.Lock()
	if tok == "" {
		w.appLauncherPort = 0
		w.appLauncherToken = ""
	} else {
		w.appLauncherPort = port
		w.appLauncherToken = tok
	}
	w.mu.Unlock()
	if cfgSetter, ok := w.CDP.(cdp.AppLauncherConfigurer); ok {
		if tok == "" {
			cfgSetter.SetAppLauncher("", "")
		} else {
			cfgSetter.SetAppLauncher(net.JoinHostPort(w.Identity.ContainerName, strconv.Itoa(port)), tok)
		}
	}
}

// AppLauncherConfig returns the per-container app window launcher port and secret token bound to this workspace.
func (w *WorkspaceInstance) AppLauncherConfig() (port int, token string) {
	w.mu.RLock()
	port, token = w.appLauncherPort, w.appLauncherToken
	w.mu.RUnlock()
	return port, token
}

// PoolOptions configures PoolManager.
type PoolOptions struct {
	Config          *config.Config
	Docker          dockerctl.PoolController
	Store           *store.Store
	ProbeInterval   time.Duration
	IdleCheckTick   time.Duration
	Now             func() time.Time
	Dial            func(ctx context.Context, network, addr string) (net.Conn, error)
	NewDriver       func(containerName, upstreamAddr, cdpAddr string) (driver.BrowserDriver, error)
	NewCDP          func(containerName, cdpAddr string, allowPrivate bool) cdp.Inspector
	HTMLHeadSnippet func(r *http.Request) string
}

// PoolManager orchestrates isolated per-workspace browser containers, mode-switch container self-healing,
// host mount auto-discovery, and maxActiveBrowsers LRU idle eviction.
type PoolManager struct {
	cfg    *config.Config
	docker dockerctl.PoolController
	store  *store.Store
	opts   PoolOptions

	slotMu sync.Mutex

	mu                  sync.RWMutex
	instances           map[string]*WorkspaceInstance
	idleTimeout         time.Duration
	disconnectGrace     time.Duration
	keepAliveMaxMin     int
	allowPrivate        bool
	maxActive           int
	defaultUIMode       string
	hostDataDir         string
	hostGatewayDataDir  string
	hostFontsDir        string
	hostInitDir         string
	hostInitExplicit    bool
	hostPolicyDir       string
	targetImageID       string
	gatewayPoolAddrs    []netip.Addr
	gatewayPoolPrefixes []netip.Prefix
	gatewayNetResolved  bool
	snippetFn           func(r *http.Request) string
	proxyLookupFn       func(namespace string) string
	policySyncFn        func(namespace string) error
	onNamespaceSleepFn  func(namespace string)
}

// NewPoolManager initializes a dynamic multi-user browser container pool.
func NewPoolManager(opts PoolOptions) (*PoolManager, error) {
	if opts.Config == nil || opts.Docker == nil || opts.Store == nil {
		return nil, errors.New("pool manager requires Config, Docker, and Store")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	rt := opts.Store.GetSettings()
	maxAct := rt.MaxActiveBrowsers
	if maxAct < store.MinMaxActiveBrowsers {
		maxAct = store.DefaultMaxActiveBrowsers
	}
	if maxAct > store.MaxMaxActiveBrowsers {
		maxAct = store.MaxMaxActiveBrowsers
	}
	defMode, _ := store.NormalizeUIMode(rt.DefaultUIMode, store.UIModeImmersive)
	if rt.ImmersiveShellDisabled && defMode == store.UIModeImmersive {
		defMode = store.UIModeStandard
	}

	p := &PoolManager{
		cfg:              opts.Config,
		docker:           opts.Docker,
		store:            opts.Store,
		opts:             opts,
		instances:        make(map[string]*WorkspaceInstance),
		idleTimeout:      time.Duration(rt.IdleTimeoutMin) * time.Minute,
		disconnectGrace:  time.Duration(rt.DisconnectGraceSec) * time.Second,
		keepAliveMaxMin:  rt.KeepAliveMaxMin,
		allowPrivate:     rt.AllowPrivateURLs,
		maxActive:        maxAct,
		defaultUIMode:    defMode,
		hostDataDir:      strings.TrimSpace(opts.Config.HostDataDir),
		hostFontsDir:     strings.TrimSpace(opts.Config.HostFontsDir),
		hostInitDir:      strings.TrimSpace(opts.Config.HostInitDir),
		hostInitExplicit: strings.TrimSpace(opts.Config.HostInitDir) != "",
		hostPolicyDir:    strings.TrimSpace(opts.Config.HostPolicyDir),
		snippetFn:        opts.HTMLHeadSnippet,
	}
	return p, nil
}

// Close shuts down background idle watchers and severs open WebSockets across all workspace instances.
func (p *PoolManager) Close() {
	p.mu.RLock()
	list := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		list = append(list, inst)
	}
	p.mu.RUnlock()

	for _, inst := range list {
		inst.Proxy.CloseAllWS()
		inst.Manager.Close()
	}
}

// SetHTMLHeadSnippet wires the Selkies HTML <head> quality/theme/sidebar injection callback onto all current and future proxies.
func (p *PoolManager) SetHTMLHeadSnippet(fn func(r *http.Request) string) {
	p.mu.Lock()
	p.snippetFn = fn
	list := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		list = append(list, inst)
	}
	p.mu.Unlock()

	for _, inst := range list {
		inst.Proxy.SetHTMLHeadSnippet(fn)
	}
}

// SetNamespaceProxyLookup wires an optional callback returning any active local SOCKS5 proxy URL for namespace
// so container provisioning preserves live ProxySettings in ange-chrome.json.
func (p *PoolManager) SetNamespaceProxyLookup(fn func(namespace string) string) {
	p.mu.Lock()
	p.proxyLookupFn = fn
	p.mu.Unlock()
}

// SetNamespacePolicySync wires the server's serialized namespace Chrome policy sync callback so container
// provisioning cannot race with proxy unbind/expiry policy cleanup.
func (p *PoolManager) SetNamespacePolicySync(fn func(namespace string) error) {
	p.mu.Lock()
	p.policySyncFn = fn
	p.mu.Unlock()
}

// SetNamespaceSleepHook wires an optional callback invoked whenever a workspace container transitions to SLEEPING.
func (p *PoolManager) SetNamespaceSleepHook(fn func(namespace string)) {
	p.mu.Lock()
	p.onNamespaceSleepFn = fn
	list := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		list = append(list, inst)
	}
	p.mu.Unlock()

	for _, inst := range list {
		ns := inst.Identity.Namespace
		if fn == nil {
			inst.Manager.SetOnSleep(nil)
		} else {
			inst.Manager.SetOnSleep(func() {
				p.notifyNamespaceSleep(ns)
			})
		}
	}
}

func (p *PoolManager) notifyNamespaceSleep(namespace string) {
	p.mu.RLock()
	fn := p.onNamespaceSleepFn
	p.mu.RUnlock()
	if fn != nil {
		fn(namespace)
	}
}

// GatewayPoolNetworkAddrs returns the gateway container's discovered IP addresses and subnets on PoolNetwork.
func (p *PoolManager) GatewayPoolNetworkAddrs() ([]netip.Addr, []netip.Prefix) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	addrs := make([]netip.Addr, len(p.gatewayPoolAddrs))
	copy(addrs, p.gatewayPoolAddrs)
	prefixes := make([]netip.Prefix, len(p.gatewayPoolPrefixes))
	copy(prefixes, p.gatewayPoolPrefixes)
	return addrs, prefixes
}

// ReadyCDPInspectorsByNamespace returns CDP inspectors for all currently READY workspaces in namespace.
func (p *PoolManager) ReadyCDPInspectorsByNamespace(namespace string) []cdp.Inspector {
	ns := strings.ToLower(strings.TrimSpace(namespace))
	if ns == "" {
		ns = store.StandaloneNamespace
	}
	p.mu.RLock()
	list := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		if strings.EqualFold(inst.Identity.Namespace, ns) {
			list = append(list, inst)
		}
	}
	p.mu.RUnlock()

	var ready []cdp.Inspector
	for _, inst := range list {
		if inst.Manager != nil && inst.CDP != nil && inst.Manager.State() == StateReady {
			ready = append(ready, inst.CDP)
		}
	}
	return ready
}

// NamespaceHasActiveWS reports whether any workspace belonging to namespace currently has an open desktop WebSocket stream.
func (p *PoolManager) NamespaceHasActiveWS(namespace string) bool {
	ns := strings.ToLower(strings.TrimSpace(namespace))
	if ns == "" {
		ns = store.StandaloneNamespace
	}
	p.mu.RLock()
	list := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		if strings.EqualFold(inst.Identity.Namespace, ns) {
			list = append(list, inst)
		}
	}
	p.mu.RUnlock()
	for _, inst := range list {
		if inst.Manager != nil && inst.Manager.Status().ActiveWS > 0 {
			return true
		}
	}
	return false
}

// NamespaceHasActiveWorkspaces reports whether any workspace belonging to namespace is currently READY, WAKING, or DRAINING.
func (p *PoolManager) NamespaceHasActiveWorkspaces(namespace string) bool {
	ns := strings.ToLower(strings.TrimSpace(namespace))
	if ns == "" {
		ns = store.StandaloneNamespace
	}
	p.mu.RLock()
	list := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		if strings.EqualFold(inst.Identity.Namespace, ns) {
			list = append(list, inst)
		}
	}
	p.mu.RUnlock()
	for _, inst := range list {
		if inst.Manager == nil {
			continue
		}
		st := inst.Manager.State()
		if st == StateReady || st == StateWaking || st == StateDraining {
			return true
		}
	}
	return false
}

// UpdateRuntimeSettings hot-applies global baseline runtime settings across all managed workspace instances,
// while preserving per-namespace AppPolicy overrides.
func (p *PoolManager) UpdateRuntimeSettings(rt store.RuntimeSettings) {
	idle := time.Duration(rt.IdleTimeoutMin) * time.Minute
	grace := time.Duration(rt.DisconnectGraceSec) * time.Second
	maxAct := rt.MaxActiveBrowsers
	if maxAct < store.MinMaxActiveBrowsers {
		maxAct = store.DefaultMaxActiveBrowsers
	}
	if maxAct > store.MaxMaxActiveBrowsers {
		maxAct = store.MaxMaxActiveBrowsers
	}
	defMode, _ := store.NormalizeUIMode(rt.DefaultUIMode, store.UIModeImmersive)
	if rt.ImmersiveShellDisabled && defMode == store.UIModeImmersive {
		defMode = store.UIModeStandard
	}

	p.mu.Lock()
	p.idleTimeout = idle
	p.disconnectGrace = grace
	p.keepAliveMaxMin = rt.KeepAliveMaxMin
	p.allowPrivate = rt.AllowPrivateURLs
	p.maxActive = maxAct
	p.defaultUIMode = defMode
	list := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		list = append(list, inst)
	}
	p.mu.Unlock()

	for _, inst := range list {
		eff := p.store.ResolveEffectivePolicy(inst.Identity.Namespace)
		effIdle := time.Duration(eff.IdleTimeoutMin) * time.Minute
		inst.Manager.UpdateRuntimeConfig(effIdle, grace, eff.KeepAliveMaxMin)
		if setter, ok := inst.CDP.(interface{ SetAllowPrivate(bool) }); ok {
			setter.SetAllowPrivate(eff.AllowPrivateURLs)
		}
	}
}

// UpdateNamespacePolicy hot-applies per-namespace IdleTimeoutMin, KeepAliveMaxMin, and AllowPrivateURLs
// strictly to workspaces belonging to namespace without affecting any other application namespace.
func (p *PoolManager) UpdateNamespacePolicy(namespace string) {
	ns := strings.ToLower(strings.TrimSpace(namespace))
	if ns == "" {
		return
	}
	eff := p.store.ResolveEffectivePolicy(ns)
	effIdle := time.Duration(eff.IdleTimeoutMin) * time.Minute

	p.mu.RLock()
	grace := p.disconnectGrace
	matched := make([]*WorkspaceInstance, 0)
	for _, inst := range p.instances {
		if strings.EqualFold(inst.Identity.Namespace, ns) {
			matched = append(matched, inst)
		}
	}
	p.mu.RUnlock()

	for _, inst := range matched {
		inst.Manager.UpdateRuntimeConfig(effIdle, grace, eff.KeepAliveMaxMin)
		if setter, ok := inst.CDP.(interface{ SetAllowPrivate(bool) }); ok {
			setter.SetAllowPrivate(eff.AllowPrivateURLs)
		}
	}
}

// ResolveHostMounts inspects the gateway container's own mounts when ANGE_CHROME_HOST_DATA_DIR / HOST_FONTS_DIR /
// HOST_INIT_DIR / HOST_POLICY_DIR are not explicitly configured, deriving exact host paths so `docker compose up -d` works zero-config.
// It also captures the gateway container's endpoint IP(s) and subnet(s) on PoolNetwork for pool-mode proxybridge binding.
func (p *PoolManager) ResolveHostMounts(ctx context.Context) error {
	p.mu.RLock()
	needData := p.hostDataDir == ""
	needFonts := p.hostFontsDir == "" && strings.TrimSpace(p.cfg.FontsDir) != ""
	needInit := !p.hostInitExplicit && (p.hostInitDir == "" || p.hostGatewayDataDir == "")
	needPolicy := p.hostPolicyDir == "" && strings.TrimSpace(p.cfg.ChromePolicyDir) != ""
	needMounts := needData || needFonts || needInit || needPolicy
	needNetwork := !p.gatewayNetResolved && strings.TrimSpace(p.cfg.GatewayContainer) != ""
	p.mu.RUnlock()

	if !needMounts && !needNetwork {
		p.mu.Lock()
		if p.hostFontsDir == "" && p.hostDataDir != "" {
			p.hostFontsDir = filepath.Join(p.hostDataDir, "fonts")
		}
		p.refreshEmbeddedHostInitLocked()
		p.mu.Unlock()
		return nil
	}

	gateway := strings.TrimSpace(p.cfg.GatewayContainer)
	var candidates []string
	if gateway != "" {
		candidates = append(candidates, gateway)
		if hn, err := os.Hostname(); err == nil {
			if hn = strings.TrimSpace(hn); hn != "" && hn != gateway {
				candidates = append(candidates, hn)
			}
		}
	}

	var inspected *dockerctl.ContainerState
	var lastErr error
	for _, name := range candidates {
		st, err := p.docker.InspectContainer(ctx, name)
		if err == nil {
			inspected = &st
			break
		}
		lastErr = err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if inspected != nil {
		p.recordGatewayPoolNetworkLocked(inspected.Networks)
	} else if !needMounts {
		// Host mounts were already explicitly configured; gateway inspect for network discovery is best-effort.
		p.gatewayNetResolved = true
		if p.hostFontsDir == "" && p.hostDataDir != "" {
			p.hostFontsDir = filepath.Join(p.hostDataDir, "fonts")
		}
		p.refreshEmbeddedHostInitLocked()
		return nil
	}

	if !needMounts {
		if p.hostFontsDir == "" && p.hostDataDir != "" {
			p.hostFontsDir = filepath.Join(p.hostDataDir, "fonts")
		}
		p.refreshEmbeddedHostInitLocked()
		return nil
	}

	if inspected == nil && lastErr != nil {
		return fmt.Errorf("inspect gateway mounts: %w", lastErr)
	}
	if inspected != nil {
		cleanDataDst := filepath.Clean(strings.TrimSpace(p.cfg.DataDir))
		cleanInitDst := filepath.Clean(strings.TrimSpace(p.cfg.InitScriptsDir))
		cleanFontsDst := ""
		if strings.TrimSpace(p.cfg.FontsDir) != "" {
			cleanFontsDst = filepath.Clean(strings.TrimSpace(p.cfg.FontsDir))
		}
		cleanPolicyDst := ""
		if strings.TrimSpace(p.cfg.ChromePolicyDir) != "" {
			cleanPolicyDst = filepath.Clean(strings.TrimSpace(p.cfg.ChromePolicyDir))
		}

		for _, m := range inspected.Mounts {
			dst := filepath.Clean(strings.TrimSpace(m.Destination))
			src := strings.TrimSpace(m.Source)
			if src == "" {
				continue
			}
			switch {
			case cleanDataDst != "" && dst == cleanDataDst:
				// ./data/gateway:/data -> hostGatewayDataDir=<deployDir>/data/gateway, hostDataDir=<deployDir>/data
				cleanSrc := filepath.Clean(src)
				if p.hostGatewayDataDir == "" {
					p.hostGatewayDataDir = cleanSrc
				}
				if p.hostDataDir == "" {
					if filepath.Base(cleanSrc) == "gateway" {
						p.hostDataDir = filepath.Dir(cleanSrc)
					} else {
						p.hostDataDir = cleanSrc
					}
				}
			case p.hostFontsDir == "" && cleanFontsDst != "" && dst == cleanFontsDst:
				p.hostFontsDir = filepath.Clean(src)
			case !p.hostInitExplicit && p.hostInitDir == "" && cleanInitDst != "" && dst == cleanInitDst:
				p.hostInitDir = filepath.Clean(src)
			case p.hostPolicyDir == "" && cleanPolicyDst != "" && dst == cleanPolicyDst:
				p.hostPolicyDir = filepath.Clean(src)
			}
		}
	}

	// A gateway path such as /data is not a Docker host path. Do not cache
	// local fallbacks after failed discovery in a container deployment.
	if p.hostDataDir == "" && gateway != "" {
		return fmt.Errorf("gateway data mount %q not found, set ANGE_CHROME_HOST_DATA_DIR", p.cfg.DataDir)
	}

	// Local/non-container fallback when DataDir is a local filesystem path
	if strings.TrimSpace(p.cfg.DataDir) != "" {
		cleanLocal := filepath.Clean(p.cfg.DataDir)
		if p.hostGatewayDataDir == "" {
			p.hostGatewayDataDir = cleanLocal
		}
		if p.hostDataDir == "" {
			if filepath.Base(cleanLocal) == "gateway" {
				p.hostDataDir = filepath.Dir(cleanLocal)
			} else {
				p.hostDataDir = cleanLocal
			}
		}
	}
	// Fallback derivations if policy or fonts dirs weren't explicitly matched
	if p.hostPolicyDir == "" && p.hostDataDir != "" && strings.TrimSpace(p.cfg.ChromePolicyDir) != "" {
		p.hostPolicyDir = filepath.Join(p.hostDataDir, "chrome-policy")
	}
	if p.hostFontsDir == "" && p.hostDataDir != "" {
		p.hostFontsDir = filepath.Join(p.hostDataDir, "fonts")
	}
	p.refreshEmbeddedHostInitLocked()
	return nil
}

func (p *PoolManager) recordGatewayPoolNetworkLocked(networks map[string]dockerctl.ContainerNetwork) {
	p.gatewayNetResolved = true
	if len(networks) == 0 {
		return
	}
	poolNet := strings.TrimSpace(p.cfg.PoolNetwork)
	if poolNet == "" {
		poolNet = "ange-chrome-net"
	}

	var matched []dockerctl.ContainerNetwork
	if ep, ok := networks[poolNet]; ok {
		matched = append(matched, ep)
	} else {
		var suffixMatches []string
		for name := range networks {
			if strings.EqualFold(name, poolNet) || strings.HasSuffix(strings.ToLower(name), "_"+strings.ToLower(poolNet)) {
				suffixMatches = append(suffixMatches, name)
			}
		}
		sort.Strings(suffixMatches)
		for _, name := range suffixMatches {
			matched = append(matched, networks[name])
		}
	}

	var addrs []netip.Addr
	var prefixes []netip.Prefix
	seenAddr := make(map[netip.Addr]struct{})
	seenPref := make(map[netip.Prefix]struct{})
	addEndpoint := func(rawIP string, prefixLen int) {
		raw := strings.TrimSpace(rawIP)
		if raw == "" {
			return
		}
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			return
		}
		ip = ip.Unmap()
		if !ip.IsValid() || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
			return
		}
		if _, dup := seenAddr[ip]; !dup {
			seenAddr[ip] = struct{}{}
			addrs = append(addrs, ip)
		}
		if prefixLen > 0 {
			if pref := netip.PrefixFrom(ip, prefixLen); pref.IsValid() {
				masked := pref.Masked()
				if _, dup := seenPref[masked]; !dup {
					seenPref[masked] = struct{}{}
					prefixes = append(prefixes, masked)
				}
			}
		}
	}
	for _, ep := range matched {
		addEndpoint(ep.IPAddress, ep.IPPrefixLen)
		addEndpoint(ep.GlobalIPv6Address, ep.GlobalIPv6PrefixLen)
	}
	if len(addrs) > 0 {
		p.gatewayPoolAddrs = addrs
		p.gatewayPoolPrefixes = prefixes
	}
}

// Reconcile discovers existing managed containers (ange.chrome.managed=true) and persisted workspace records on startup.
func (p *PoolManager) Reconcile(ctx context.Context) error {
	if err := p.ResolveHostMounts(ctx); err != nil {
		return err
	}
	_ = p.RefreshTargetBrowserImageID(ctx)

	// 1. Restore persisted workspace records so /admin overview immediately lists known workspaces.
	for _, rec := range p.store.ListWorkspaces() {
		id, err := store.DeriveWorkspaceIdentity(rec.Namespace, rec.UserID)
		if err != nil {
			continue
		}
		if _, err := p.GetOrCreate(id, rec.UIMode); err != nil {
			continue
		}
	}

	// 2. Discover live/exited managed Docker containers and sync their runtime states.
	managed, err := p.docker.ListManagedContainers(ctx)
	if err != nil {
		return err
	}

	var failures []error
	for _, mc := range managed {
		ns := strings.TrimSpace(mc.Labels[dockerctl.LabelNamespace])
		uid := strings.TrimSpace(mc.Labels[dockerctl.LabelUserID])
		mode := strings.TrimSpace(mc.Labels[dockerctl.LabelUIMode])

		var id store.WorkspaceIdentity
		var idErr error
		if mc.Name == store.StandaloneContainerName || (ns == store.StandaloneNamespace && uid == store.StandaloneUserID) {
			id = store.StandaloneWorkspace()
		} else if ns != "" && uid != "" {
			id, idErr = store.DeriveWorkspaceIdentity(ns, uid)
		}
		if idErr != nil || id.WorkspaceKey == "" || id.ContainerName != mc.Name {
			continue
		}

		eff := p.store.ResolveEffectivePolicy(id.Namespace)
		persistedMode := mode
		if rec, exists := p.store.GetWorkspace(id.WorkspaceKey); exists && strings.TrimSpace(rec.UIMode) != "" {
			persistedMode = rec.UIMode
		}
		cleanMode, _ := store.NormalizeUIMode(persistedMode, eff.DefaultUIMode)
		if _, err := p.store.EnsureWorkspace(id, cleanMode); err != nil {
			return err
		}
		inst, err := p.GetOrCreate(id, cleanMode)
		if err != nil {
			continue
		}

		if err := p.reconcileContainer(ctx, inst, cleanMode); err != nil {
			inst.Manager.recordSyncError(err)
			failures = append(failures, fmt.Errorf("reconcile %s: %w", id.ContainerName, err))
			continue
		}
		if err := inst.Manager.SyncState(ctx); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Only a fresh inspection can confirm a legacy spec and whether a graceful stop is needed.
func (p *PoolManager) reconcileContainer(ctx context.Context, inst *WorkspaceInstance, mode string) error {
	id := inst.Identity
	st, err := p.docker.InspectContainer(ctx, id.ContainerName)
	if errors.Is(err, dockerctl.ErrContainerNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Labels[dockerctl.LabelManaged] != "true" {
		return errors.New("container no longer managed")
	}
	port, token := extractAppLauncherEnv(st.Env, p.configuredAppLauncherPort())
	inst.setAppLauncher(port, token)
	inst.setContainerMeta(true, mode)
	checkImageID := st.ImageID
	if st.Running {
		checkImageID = ""
	}
	if p.ensureContainerMatchesSpec(id, mode, st.Labels, st.Env, checkImageID, false) {
		return nil
	}
	p.ensureNamespacePolicyFileBestEffort(id.Namespace)
	if err := p.recreateContainer(ctx, inst, mode, st.Running); err != nil {
		return err
	}
	if st.Running {
		return p.docker.StartContainer(ctx, id.ContainerName)
	}
	return nil
}

// DefaultUIMode returns the current default UI mode ("standard" or "immersive").
func (p *PoolManager) DefaultUIMode() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.defaultUIMode == store.UIModeImmersive {
		return store.UIModeImmersive
	}
	return store.UIModeStandard
}

// MaxActiveBrowsers returns the current maximum concurrent active browser containers (1..16).
func (p *PoolManager) MaxActiveBrowsers() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.maxActive
}

// HostDataDir returns the resolved host base data directory (when known).
func (p *PoolManager) HostDataDir() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.hostDataDir
}

// HostFontsDir returns the resolved host shared fonts directory (when known).
func (p *PoolManager) HostFontsDir() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.hostFontsDir
}

// Get returns an initialized WorkspaceInstance if one already exists in memory.
func (p *PoolManager) Get(workspaceKey string) (*WorkspaceInstance, bool) {
	p.mu.RLock()
	inst, ok := p.instances[strings.TrimSpace(workspaceKey)]
	p.mu.RUnlock()
	return inst, ok
}

// RunningInstances returns all initialized workspace instances currently in StateReady.
func (p *PoolManager) RunningInstances() []*WorkspaceInstance {
	p.mu.RLock()
	all := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		all = append(all, inst)
	}
	p.mu.RUnlock()

	out := make([]*WorkspaceInstance, 0, len(all))
	for _, inst := range all {
		if inst.Manager != nil && inst.Manager.State() == StateReady {
			out = append(out, inst)
		}
	}
	return out
}

// InstancesByNamespace returns all initialized workspace instances belonging to the given namespace
// without creating or mutating any instance.
func (p *PoolManager) InstancesByNamespace(namespace string) []*WorkspaceInstance {
	ns := strings.TrimSpace(namespace)
	p.mu.RLock()
	out := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		if inst != nil && inst.Identity.Namespace == ns {
			out = append(out, inst)
		}
	}
	p.mu.RUnlock()
	return out
}

// GetOrCreate returns the isolated WorkspaceInstance for id, creating its in-memory Manager/Proxy/CDP if needed
// (without starting any Docker container yet).
func (p *PoolManager) GetOrCreate(id store.WorkspaceIdentity, requestedUIMode string) (*WorkspaceInstance, error) {
	if id.WorkspaceKey == "" || !store.IsValidManagedContainerName(id.ContainerName) {
		return nil, fmt.Errorf("invalid workspace identity %+v", id)
	}

	eff := p.store.ResolveEffectivePolicy(id.Namespace)

	p.mu.RLock()
	existing, ok := p.instances[id.WorkspaceKey]
	p.mu.RUnlock()

	if ok {
		if strings.TrimSpace(requestedUIMode) != "" {
			if m, err := store.NormalizeUIMode(requestedUIMode, eff.DefaultUIMode); err == nil {
				existing.setTargetUIMode(m)
			}
		}
		return existing, nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if existing, ok := p.instances[id.WorkspaceKey]; ok {
		if strings.TrimSpace(requestedUIMode) != "" {
			if m, err := store.NormalizeUIMode(requestedUIMode, eff.DefaultUIMode); err == nil {
				existing.setTargetUIMode(m)
			}
		}
		return existing, nil
	}

	uiMode := strings.TrimSpace(requestedUIMode)
	if uiMode == "" {
		if rec, exists := p.store.GetWorkspace(id.WorkspaceKey); exists && rec.UIMode != "" {
			uiMode = rec.UIMode
		}
	}
	cleanMode, err := store.NormalizeUIMode(uiMode, eff.DefaultUIMode)
	if err != nil {
		cleanMode = eff.DefaultUIMode
	}

	streamPort := "3000"
	if p.cfg.Driver == config.DriverKasmVNC {
		streamPort = "6901"
	}
	cdpPort := p.cfg.CDPProxyPort
	if cdpPort <= 0 {
		cdpPort = config.DefaultCDPProxyPort
	}
	upstreamAddr := net.JoinHostPort(id.ContainerName, streamPort)
	cdpAddr := net.JoinHostPort(id.ContainerName, strconv.Itoa(cdpPort))

	var drv driver.BrowserDriver
	if p.opts.NewDriver != nil {
		drv, err = p.opts.NewDriver(id.ContainerName, upstreamAddr, cdpAddr)
	} else {
		drv, err = driver.NewForEndpoint(p.cfg.Driver, upstreamAddr, cdpAddr, p.cfg.UpstreamUser, p.cfg.UpstreamPass, p.opts.Dial)
	}
	if err != nil {
		return nil, err
	}

	var cdpInspector cdp.Inspector
	if p.opts.NewCDP != nil {
		cdpInspector = p.opts.NewCDP(id.ContainerName, cdpAddr, eff.AllowPrivateURLs)
	} else {
		cdpInspector = cdp.NewClientWithDialer(cdpAddr, eff.AllowPrivateURLs, p.opts.Dial)
	}

	inst := &WorkspaceInstance{
		Identity:     id,
		Driver:       drv,
		CDP:          cdpInspector,
		targetUIMode: cleanMode,
	}

	effIdle := time.Duration(eff.IdleTimeoutMin) * time.Minute
	ns := id.Namespace
	mgr := NewManager(p.docker, drv, cdpInspector, Options{
		TargetContainer:       id.ContainerName,
		AllowMissingContainer: true,
		IdleTimeout:           effIdle,
		DisableAutoSleep:      eff.IdleTimeoutMin == 0,
		DisconnectGrace:       p.disconnectGrace,
		StopTimeout:           p.cfg.StopTimeout,
		WakingTimeout:         p.cfg.WakingTimeout,
		KeepAliveMaxMin:       eff.KeepAliveMaxMin,
		ProbeInterval:         p.opts.ProbeInterval,
		IdleCheckTick:         p.opts.IdleCheckTick,
		Now:                   p.opts.Now,
		BeforeStart: func(ctx context.Context) error {
			return p.ensureWorkspaceContainerProvisioned(ctx, inst)
		},
		OnSleep: func() {
			p.notifyNamespaceSleep(ns)
		},
	})

	wsKey := id.WorkspaceKey
	px, err := proxy.New(drv, proxy.Hooks{
		OnWSOpen: func() {
			mgr.OnWSOpen()
			p.store.TouchWorkspace(wsKey)
		},
		OnWSClose: func() {
			mgr.OnWSClose()
			p.store.TouchWorkspace(wsKey)
		},
		OnHTTP: func() {
			mgr.TouchHTTP()
			p.store.TouchWorkspace(wsKey)
		},
		Dial:            p.opts.Dial,
		HTMLHeadSnippet: p.snippetFn,
	})
	if err != nil {
		mgr.Close()
		return nil, err
	}
	mgr.SetCloseAllWS(px.CloseAllWS)

	inst.Manager = mgr
	inst.Proxy = px
	p.instances[wsKey] = inst
	return inst, nil
}

// TriggerWake reserves a concurrency slot (evicting an idle LRU browser if needed), handles live uiMode switches,
// persists workspace metadata, and triggers an asynchronous wake on the isolated workspace container.
func (p *PoolManager) TriggerWake(ctx context.Context, id store.WorkspaceIdentity, requestedUIMode, reqID, targetURL string) (*WorkspaceInstance, string, State, error) {
	p.slotMu.Lock()
	defer p.slotMu.Unlock()

	inst, err := p.prepareSlotLocked(ctx, id, requestedUIMode)
	if err != nil {
		return nil, "", StateSleeping, err
	}
	outReqID, st := inst.Manager.TriggerWake(reqID, targetURL)
	return inst, outReqID, st, nil
}

// EnsureAwake reserves a concurrency slot (evicting an idle LRU browser if needed), handles live uiMode switches,
// and synchronously wakes the isolated workspace container and navigates to targetURL if non-empty.
func (p *PoolManager) EnsureAwake(ctx context.Context, id store.WorkspaceIdentity, requestedUIMode, reqID, targetURL string) (*WorkspaceInstance, error) {
	p.slotMu.Lock()
	inst, err := p.prepareSlotLocked(ctx, id, requestedUIMode)
	if err != nil {
		p.slotMu.Unlock()
		return nil, err
	}
	if reqID == "" {
		reqID = NewReqID()
	}
	release := inst.Manager.beginWakeRequest()
	defer release()
	var fl *wakeFlight
	if inst.Manager.State() != StateReady {
		fl = inst.Manager.reserveWake(reqID)
	}
	p.slotMu.Unlock()

	if err := inst.Manager.finishWakeRequest(ctx, reqID, targetURL, fl); err != nil {
		return inst, err
	}
	return inst, nil
}

func (p *PoolManager) prepareSlotLocked(ctx context.Context, id store.WorkspaceIdentity, requestedUIMode string) (*WorkspaceInstance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	eff := p.store.ResolveEffectivePolicy(id.Namespace)
	cleanMode, err := store.NormalizeUIMode(requestedUIMode, eff.DefaultUIMode)
	if err != nil {
		return nil, err
	}
	if _, err := p.store.EnsureWorkspace(id, cleanMode); err != nil {
		return nil, err
	}

	inst, err := p.GetOrCreate(id, cleanMode)
	if err != nil {
		return nil, err
	}
	inst.setTargetUIMode(cleanMode)

	if err := p.ResolveHostMounts(ctx); err != nil {
		return nil, err
	}

	// If this workspace is already running/READY, check if its policy_dir mount, kiosk_mode, scrollbar_style, font_config, and app launcher token match.
	// Switching between standard, immersive+fullscreen, immersive+crop, and immersive+app keeps kiosk_mode=false (zero recreate
	// on modern containers with APP_LAUNCHER_TOKEN); spec mismatches gracefully flush cookies via SleepNow and recreate preserving /config.
	if inst.Manager.State() != StateSleeping {
		needRecreate, modeChange := false, false
		if st, inspErr := p.docker.InspectContainer(ctx, id.ContainerName); inspErr == nil {
			lPort, lTok := extractAppLauncherEnv(st.Env, p.configuredAppLauncherPort())
			inst.setContainerMeta(true, cleanMode)
			// Apply explicit kiosk transitions, but defer image and style updates
			// until the active session has ended.
			modeChange = normalizeKioskLabel(st.Labels[dockerctl.LabelKioskMode]) != p.expectedKioskLabel(id.Namespace, cleanMode) ||
				(p.wantAppLauncherForMode(id.Namespace, cleanMode) && lTok == "")
			if modeChange || (!inst.Manager.inUse() && !p.ensureContainerMatchesSpec(id, cleanMode, st.Labels, st.Env, st.ImageID, true)) {
				needRecreate = true
			} else {
				inst.setAppLauncher(lPort, lTok)
				if !st.Running && inst.Manager.State() == StateError {
					inst.Manager.ResetSleeping()
				}
			}
		} else if errors.Is(inspErr, dockerctl.ErrContainerNotFound) {
			inst.setAppLauncher(0, "")
			inst.setContainerMeta(false, "")
			if inst.Manager.State() == StateError {
				inst.Manager.ResetSleeping()
			}
		}
		if needRecreate {
			if _, err := inst.Manager.sleep(ctx, !modeChange); err != nil && !errors.Is(err, errWorkspaceBusy) {
				return nil, err
			}
		}
	}

	// Fast-path: workspace already occupies an active slot (READY or WAKING).
	if cur := inst.Manager.State(); cur == StateReady || cur == StateWaking {
		return inst, nil
	}

	// Enforce maxActiveBrowsers capacity with LRU idle eviction.
	p.mu.RLock()
	maxAct := p.maxActive
	others := make([]*WorkspaceInstance, 0, len(p.instances))
	for key, item := range p.instances {
		if key == id.WorkspaceKey {
			continue
		}
		others = append(others, item)
	}
	p.mu.RUnlock()

	for {
		activeList := make([]*WorkspaceInstance, 0, len(others))
		var idleCandidates []*WorkspaceInstance

		for _, other := range others {
			st := other.Manager.slotState()
			if st == StateSleeping {
				continue
			}
			if st == StateError {
				// Reconcile dead error containers so a previous failed start does not leak an active seat.
				cSt, iErr := p.docker.InspectContainer(ctx, other.Identity.ContainerName)
				if errors.Is(iErr, dockerctl.ErrContainerNotFound) || (iErr == nil && !cSt.Running) {
					other.Manager.ResetSleeping()
					continue
				}
			}
			activeList = append(activeList, other)
			if st == StateReady && !other.Manager.inUse() {
				idleCandidates = append(idleCandidates, other)
			}
		}

		if len(activeList) < maxAct {
			return inst, nil
		}

		if len(idleCandidates) == 0 {
			return nil, &CapacityReachedError{
				Active:    len(activeList),
				MaxActive: maxAct,
			}
		}

		// Pick the oldest unprotected workspace.
		sort.Slice(idleCandidates, func(i, j int) bool {
			ti := idleCandidates[i].Manager.LastActiveTime()
			tj := idleCandidates[j].Manager.LastActiveTime()
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
			return idleCandidates[i].Identity.WorkspaceKey < idleCandidates[j].Identity.WorkspaceKey
		})
		victim := idleCandidates[0]
		if _, err := victim.Manager.sleep(ctx, true); err != nil {
			if errors.Is(err, errWorkspaceBusy) {
				continue
			}
			return nil, fmt.Errorf("LRU evict idle workspace %s failed: %w", victim.Identity.WorkspaceKey, err)
		}
	}
}

func normalizeKioskLabel(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "true") {
		return "true"
	}
	return "false"
}

func (p *PoolManager) configuredAppLauncherPort() int {
	if p.cfg != nil && p.cfg.AppLauncherPort >= 1024 && p.cfg.AppLauncherPort <= 65535 {
		return p.cfg.AppLauncherPort
	}
	return config.DefaultAppLauncherPort
}

func generateAppLauncherToken() string {
	var rnd [32]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Sprintf("%064x", time.Now().UnixNano())
	}
	return hex.EncodeToString(rnd[:])
}

func extractAppLauncherEnv(env []string, defaultPort int) (port int, token string) {
	port = defaultPort
	if port <= 0 {
		port = config.DefaultAppLauncherPort
	}
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "APP_LAUNCHER_PORT="):
			if pVal, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(kv, "APP_LAUNCHER_PORT="))); err == nil && pVal >= 1024 && pVal <= 65535 {
				port = pVal
			}
		case strings.HasPrefix(kv, "APP_LAUNCHER_TOKEN="):
			token = strings.TrimSpace(strings.TrimPrefix(kv, "APP_LAUNCHER_TOKEN="))
		}
	}
	return port, token
}

func (p *PoolManager) wantKioskForMode(namespace, uiMode string) bool {
	if uiMode != store.UIModeImmersive {
		return false
	}
	eff := p.store.ResolveEffectivePolicy(namespace)
	return store.NormalizeImmersiveMethod(eff.ImmersiveMethod) == store.ImmersiveMethodKiosk
}

func (p *PoolManager) wantAppLauncherForMode(namespace, uiMode string) bool {
	if uiMode != store.UIModeImmersive {
		return false
	}
	eff := p.store.ResolveEffectivePolicy(namespace)
	return store.NormalizeImmersiveMethod(eff.ImmersiveMethod) == store.ImmersiveMethodApp
}

func (p *PoolManager) expectedKioskLabel(namespace, uiMode string) string {
	if p.wantKioskForMode(namespace, uiMode) {
		return "true"
	}
	return "false"
}

// ContainerNeedsKioskSwitch reports whether an initialized workspace's live Docker container
// has an ange.chrome.kiosk_mode label (missing treated as "false") that differs from its target
// (uiMode, effective ImmersiveMethod) requirement.
func (p *PoolManager) ContainerNeedsKioskSwitch(ctx context.Context, inst *WorkspaceInstance) bool {
	if inst == nil {
		return false
	}
	wantLabel := p.expectedKioskLabel(inst.Identity.Namespace, inst.UIMode())
	st, err := p.docker.InspectContainer(ctx, inst.Identity.ContainerName)
	if err != nil {
		return false
	}
	return normalizeKioskLabel(st.Labels[dockerctl.LabelKioskMode]) != wantLabel
}

// ContainerNeedsAppLauncherUpgrade reports whether an initialized workspace targets immersive+app
// while its live Docker container lacks APP_LAUNCHER_TOKEN (legacy container created before app mode).
func (p *PoolManager) ContainerNeedsAppLauncherUpgrade(ctx context.Context, inst *WorkspaceInstance) bool {
	if inst == nil || !p.wantAppLauncherForMode(inst.Identity.Namespace, inst.UIMode()) {
		return false
	}
	st, err := p.docker.InspectContainer(ctx, inst.Identity.ContainerName)
	if err != nil {
		return false
	}
	_, tok := extractAppLauncherEnv(st.Env, p.configuredAppLauncherPort())
	return tok == ""
}

// ContainerNeedsImmersiveRecreate reports whether a workspace container requires a smooth
// /config-preserving container recreate (entering/leaving kiosk mode, or upgrading a legacy
// token-less container into immersive+app mode).
func (p *PoolManager) ContainerNeedsImmersiveRecreate(ctx context.Context, inst *WorkspaceInstance) bool {
	return p.ContainerNeedsKioskSwitch(ctx, inst) || p.ContainerNeedsAppLauncherUpgrade(ctx, inst)
}

// SyncTargetUIModeForNamespaces updates in-memory targetUIMode across all initialized workspaces
// belonging to namespaces (including sleeping ones, without waking them) to match their effective policy DefaultUIMode.
func (p *PoolManager) SyncTargetUIModeForNamespaces(namespaces ...string) {
	allowAll := len(namespaces) == 0
	allowNS := make(map[string]bool, len(namespaces))
	for _, ns := range namespaces {
		if clean := strings.ToLower(strings.TrimSpace(ns)); clean != "" {
			allowNS[clean] = true
		}
	}

	p.mu.RLock()
	matched := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		ns := strings.ToLower(strings.TrimSpace(inst.Identity.Namespace))
		if ns == "" {
			ns = store.StandaloneNamespace
		}
		if allowAll || allowNS[ns] {
			matched = append(matched, inst)
		}
	}
	p.mu.RUnlock()

	for _, inst := range matched {
		eff := p.store.ResolveEffectivePolicy(inst.Identity.Namespace)
		inst.setTargetUIMode(eff.DefaultUIMode)
	}
}

// HotSwitchKioskForUIMode sets targetUIMode on inst, persists its WorkspaceRecord UIMode, and
// smoothly recreates + asynchronously re-wakes a running container (preserving /config) whenever
// entering/leaving kiosk mode or upgrading a legacy token-less container into immersive+app mode.
func (p *PoolManager) HotSwitchKioskForUIMode(ctx context.Context, inst *WorkspaceInstance, targetMode string) (bool, error) {
	if inst == nil {
		return false, nil
	}
	eff := p.store.ResolveEffectivePolicy(inst.Identity.Namespace)
	cleanMode, err := store.NormalizeUIMode(targetMode, eff.DefaultUIMode)
	if err != nil {
		return false, err
	}
	if _, err := p.store.EnsureWorkspace(inst.Identity, cleanMode); err != nil {
		return false, err
	}
	inst.setTargetUIMode(cleanMode)

	if inst.Manager == nil {
		return false, nil
	}
	st := inst.Manager.State()
	if st != StateReady && st != StateWaking {
		return false, nil
	}
	if !p.ContainerNeedsImmersiveRecreate(ctx, inst) {
		return false, nil
	}
	timeout := p.cfg.StopTimeout + p.cfg.WakingTimeout + 15*time.Second
	if timeout < 30*time.Second {
		timeout = 30 * time.Second
	}
	wakeCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, _, _, err = p.TriggerWake(wakeCtx, inst.Identity, cleanMode, "", "")
	return true, err
}

// HotSwitchImmersiveKiosk gracefully stops, recreates (preserving /config), and asynchronously re-wakes
// a running immersive workspace container when its desired kiosk state differs from its live container label
// or when a legacy token-less container is switched into immersive+app mode.
func (p *PoolManager) HotSwitchImmersiveKiosk(ctx context.Context, inst *WorkspaceInstance) (bool, error) {
	if inst == nil || inst.UIMode() != store.UIModeImmersive {
		return false, nil
	}
	return p.HotSwitchKioskForUIMode(ctx, inst, store.UIModeImmersive)
}

func (p *PoolManager) expectedPolicyDirLabel(id store.WorkspaceIdentity) string {
	p.mu.RLock()
	hostPolicy := p.hostPolicyDir
	p.mu.RUnlock()
	if hostPolicy == "" {
		return ""
	}
	return store.PolicyDirName(id.Namespace)
}

func (p *PoolManager) effectiveHostDataDir() string {
	p.mu.RLock()
	hostData := p.hostDataDir
	p.mu.RUnlock()
	if hostData == "" && p.cfg != nil {
		hostData = strings.TrimSpace(p.cfg.DataDir)
	}
	return strings.TrimSpace(hostData)
}

// needStandaloneExtTemplatesUpgrade reports whether an existing standalone container lacks
// the RW /ange-ext-templates source mount label and should be smoothly recreated (preserving /config).
// Non-standalone user containers are intentionally NOT force-recreated.
func (p *PoolManager) needStandaloneExtTemplatesUpgrade(id store.WorkspaceIdentity, labels map[string]string) bool {
	if id.Namespace != store.StandaloneNamespace {
		return false
	}
	if p.effectiveHostDataDir() == "" {
		return false
	}
	return strings.TrimSpace(labels[dockerctl.LabelExtTemplates]) != "source"
}

func (p *PoolManager) ensureNamespacePolicyFileBestEffort(namespace string) {
	p.mu.RLock()
	syncFn := p.policySyncFn
	lookup := p.proxyLookupFn
	p.mu.RUnlock()
	if syncFn != nil {
		_ = syncFn(namespace)
		return
	}
	baseDir := strings.TrimSpace(p.cfg.ChromePolicyDir)
	if baseDir == "" {
		return
	}
	localProxy := ""
	if lookup != nil {
		localProxy = lookup(namespace)
	}
	eff := p.store.ResolveEffectivePolicy(namespace)
	dirName := store.PolicyDirName(namespace)
	_ = store.WriteChromeManagedPolicyFileWithProxy(filepath.Join(baseDir, dirName), store.ChromeManagedPolicyFileName, eff.ChromeSync, eff.ChromeExtensions, eff.AllowNotifications, localProxy)
}

func formatFontConfigLabel(fontFallback, fontLatinFallback, fontMonoFallback string, rev int64) string {
	cleanCJK := store.NormalizeFontFallback(fontFallback)
	cleanLatin := store.NormalizeFontLatinFallback(fontLatinFallback)
	cleanMono := store.NormalizeFontMonoFallback(fontMonoFallback)
	if rev < 0 {
		rev = 0
	}
	switch {
	case cleanLatin == "" && cleanMono == "":
		return fmt.Sprintf("%s|%d", cleanCJK, rev)
	case cleanMono == "":
		return fmt.Sprintf("%s|%s|%d", cleanCJK, cleanLatin, rev)
	default:
		return fmt.Sprintf("%s|%s|%s|%d", cleanCJK, cleanLatin, cleanMono, rev)
	}
}

func (p *PoolManager) expectedScrollbarAndFontLabels(namespace string) (string, string) {
	rt := p.store.GetSettings()
	eff := p.store.ResolveEffectivePolicy(namespace)
	wantScrollbar := store.NormalizeScrollbarStyle(eff.ScrollbarStyle)
	return wantScrollbar, formatFontConfigLabel(eff.FontFallback, eff.FontLatinFallback, eff.FontMonoFallback, rt.FontRevision)
}

func (p *PoolManager) ensureContainerMatchesSpec(id store.WorkspaceIdentity, targetMode string, labels map[string]string, env []string, containerImageID string, upgradeMissingFontScrollbar bool) bool {
	if targetImg := p.TargetBrowserImageID(); targetImg != "" && strings.TrimSpace(containerImageID) != "" && strings.TrimSpace(containerImageID) != targetImg {
		return false
	}
	wantInitHash := initscripts.CombinedHash()
	curInitHash := strings.TrimSpace(labels[dockerctl.LabelInitHash])
	if curInitHash != "" && curInitHash != wantInitHash {
		return false
	}
	if upgradeMissingFontScrollbar && curInitHash == "" && p.hasInitMount() {
		return false
	}
	wantPolicyDir := p.expectedPolicyDirLabel(id)
	if wantPolicyDir != "" && strings.TrimSpace(labels[dockerctl.LabelPolicyDir]) != wantPolicyDir {
		return false
	}
	if normalizeKioskLabel(labels[dockerctl.LabelKioskMode]) != p.expectedKioskLabel(id.Namespace, targetMode) {
		return false
	}
	_, lTok := extractAppLauncherEnv(env, p.configuredAppLauncherPort())
	if p.wantAppLauncherForMode(id.Namespace, targetMode) && lTok == "" {
		return false
	}
	if p.needStandaloneExtTemplatesUpgrade(id, labels) {
		return false
	}
	wantScrollbar, wantFontCfg := p.expectedScrollbarAndFontLabels(id.Namespace)
	curScrollbar := strings.TrimSpace(labels[dockerctl.LabelScrollbarStyle])
	curFontCfg := strings.TrimSpace(labels[dockerctl.LabelFontConfig])
	if upgradeMissingFontScrollbar {
		if curScrollbar != wantScrollbar || curFontCfg != wantFontCfg {
			return false
		}
	} else {
		if (curScrollbar != "" && curScrollbar != wantScrollbar) || (curScrollbar == "" && wantScrollbar != store.ScrollbarStyleOverlay) {
			return false
		}
		if (curFontCfg != "" && curFontCfg != wantFontCfg) || (curFontCfg == "" && wantFontCfg != store.DefaultFontFallback+"|0") {
			return false
		}
	}
	return true
}

// ReconcileRuntimeContainersForNamespaces checks initialized workspaces belonging to namespaces
// (or all namespaces if empty) against current scrollbarStyle / fontFallback / fontRevision specs:
//   - Idle, unprotected running containers whose spec changed are gracefully stopped & removed
//     (flushing cookies via CDP.CloseBrowser and preserving /config) so next launch provisions fresh.
//   - Browsers in use by streams, tasks or keepalive are counted in activeAffected and deferred.
//   - Sleeping exited containers will automatically recreate on next wake via ensureWorkspaceContainerProvisioned.
func (p *PoolManager) ReconcileRuntimeContainersForNamespaces(ctx context.Context, namespaces ...string) (reconciledIdle int, activeAffected int) {
	allowAll := len(namespaces) == 0
	allowNS := make(map[string]bool, len(namespaces))
	for _, ns := range namespaces {
		if clean := strings.ToLower(strings.TrimSpace(ns)); clean != "" {
			allowNS[clean] = true
		}
	}

	p.mu.RLock()
	candidates := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		ns := strings.ToLower(strings.TrimSpace(inst.Identity.Namespace))
		if allowAll || allowNS[ns] {
			candidates = append(candidates, inst)
		}
	}
	p.mu.RUnlock()

	for _, inst := range candidates {
		if removed, err := p.reconcileRuntimeContainer(ctx, inst); removed {
			reconciledIdle++
		} else if errors.Is(err, errWorkspaceBusy) {
			activeAffected++
		}
	}
	return reconciledIdle, activeAffected
}

func (p *PoolManager) reconcileRuntimeContainer(ctx context.Context, inst *WorkspaceInstance) (bool, error) {
	p.slotMu.Lock()
	defer p.slotMu.Unlock()
	if current, ok := p.Get(inst.Identity.WorkspaceKey); !ok || current != inst {
		return false, nil
	}
	st, err := p.docker.InspectContainer(ctx, inst.Identity.ContainerName)
	if err != nil {
		return false, err
	}
	if (!st.Running && inst.Manager.State() == StateSleeping) ||
		p.ensureContainerMatchesSpec(inst.Identity, inst.UIMode(), st.Labels, st.Env, st.ImageID, true) {
		return false, nil
	}
	err = p.cleanupWorkspaceContainerLocked(ctx, inst.Identity, true)
	return err == nil, err
}

func (p *PoolManager) ensureWorkspaceContainerProvisioned(ctx context.Context, inst *WorkspaceInstance) error {
	if err := p.ResolveHostMounts(ctx); err != nil {
		return err
	}
	p.ensureNamespacePolicyFileBestEffort(inst.Identity.Namespace)

	targetMode := inst.UIMode()
	cname := inst.Identity.ContainerName
	st, err := p.docker.InspectContainer(ctx, cname)
	if errors.Is(err, dockerctl.ErrContainerNotFound) {
		return p.createContainer(ctx, inst, targetMode)
	}
	if err != nil {
		return err
	}
	if !p.ensureContainerMatchesSpec(inst.Identity, targetMode, st.Labels, st.Env, st.ImageID, true) {
		return p.recreateContainer(ctx, inst, targetMode, st.Running)
	}
	lPort, lTok := extractAppLauncherEnv(st.Env, p.configuredAppLauncherPort())
	inst.setAppLauncher(lPort, lTok)
	inst.setContainerMeta(true, targetMode)
	return nil
}

// Smooth container recreate when policy_dir, kiosk_mode, legacy missing APP_LAUNCHER_TOKEN,
// or standalone missing LabelExtTemplates=source changes:
// flush cookies via CDP.CloseBrowser -> StopContainer -> RemoveContainer -> CreateContainer preserving /config.
func (p *PoolManager) recreateContainer(ctx context.Context, inst *WorkspaceInstance, mode string, running bool) error {
	cname := inst.Identity.ContainerName
	if running {
		_ = inst.CDP.CloseBrowser(ctx)
		if err := p.stopContainer(ctx, cname); err != nil {
			return fmt.Errorf("stop container %q for recreate failed: %w", cname, err)
		}
	}
	if err := p.removeStoppedContainer(ctx, cname, inst); err != nil {
		return fmt.Errorf("remove container %q for recreate failed: %w", cname, err)
	}
	if err := p.createContainer(ctx, inst, mode); err != nil {
		return fmt.Errorf("recreate container %q (policy_dir=%s, kiosk_mode=%s) failed: %w", cname, p.expectedPolicyDirLabel(inst.Identity), p.expectedKioskLabel(inst.Identity.Namespace, mode), err)
	}
	return nil
}

func (p *PoolManager) createContainer(ctx context.Context, inst *WorkspaceInstance, mode string) error {
	spec := p.buildContainerSpec(inst.Identity, mode)
	if _, err := p.docker.CreateContainer(ctx, spec); err != nil {
		return err
	}
	port, token := extractAppLauncherEnv(spec.Env, p.configuredAppLauncherPort())
	inst.setAppLauncher(port, token)
	inst.setContainerMeta(true, mode)
	return nil
}

// BuildContainerSpec exposes deterministic container creation parameters (also used by unit tests).
func (p *PoolManager) BuildContainerSpec(id store.WorkspaceIdentity, uiMode string) dockerctl.CreateContainerSpec {
	return p.buildContainerSpec(id, uiMode)
}

// Merge with the existing feature list; a second --enable-features switch
// can shadow unrelated browser features. Respect explicit feature overrides.
func withOverlayScrollbar(extra string) string {
	args := strings.Fields(extra)
	enabled := -1
	for i, arg := range args {
		key, list, ok := strings.Cut(arg, "=")
		if !ok || (key != "--enable-features" && key != "--disable-features") {
			continue
		}
		for _, feature := range strings.Split(list, ",") {
			if j := strings.IndexAny(feature, "<:"); j >= 0 {
				feature = feature[:j]
			}
			if feature == "OverlayScrollbar" {
				return extra
			}
		}
		if key == "--enable-features" {
			enabled = i
		}
	}
	if enabled < 0 {
		return strings.TrimSpace(extra + " --enable-features=OverlayScrollbar")
	}
	if !strings.HasSuffix(args[enabled], "=") && !strings.HasSuffix(args[enabled], ",") {
		args[enabled] += ","
	}
	args[enabled] += "OverlayScrollbar"
	return strings.Join(args, " ")
}

func (p *PoolManager) buildContainerSpec(id store.WorkspaceIdentity, uiMode string) dockerctl.CreateContainerSpec {
	p.mu.RLock()
	hostData := p.hostDataDir
	hostFonts := p.hostFontsDir
	hostInit := p.hostInitDir
	hostPolicy := p.hostPolicyDir
	p.mu.RUnlock()

	if hostData == "" {
		hostData = p.cfg.DataDir
	}
	if hostFonts == "" && strings.TrimSpace(hostData) != "" {
		hostFonts = filepath.Join(hostData, "fonts")
	}

	tpl := p.cfg.BrowserTemplate
	if tpl.Image == "" {
		tpl = config.DefaultBrowserTemplateConfig()
	}

	rt := p.store.GetSettings()
	eff := p.store.ResolveEffectivePolicy(id.Namespace)
	cleanMode, modeErr := store.NormalizeUIMode(uiMode, eff.DefaultUIMode)
	if modeErr != nil {
		cleanMode = eff.DefaultUIMode
		if cleanMode != store.UIModeStandard && cleanMode != store.UIModeImmersive {
			cleanMode = store.UIModeImmersive
		}
	}
	wantKiosk := cleanMode == store.UIModeImmersive && store.NormalizeImmersiveMethod(eff.ImmersiveMethod) == store.ImmersiveMethodKiosk
	kioskEnv := "false"
	kioskLabel := "false"
	if wantKiosk {
		kioskEnv = "strict"
		kioskLabel = "true"
	}

	scrollbarStyle := store.NormalizeScrollbarStyle(eff.ScrollbarStyle)
	fontFallback := store.NormalizeFontFallback(eff.FontFallback)
	fontLatinFallback := store.NormalizeFontLatinFallback(eff.FontLatinFallback)
	fontMonoFallback := store.NormalizeFontMonoFallback(eff.FontMonoFallback)
	fontRev := rt.FontRevision
	if fontRev < 0 {
		fontRev = 0
	}
	fontConfigLabel := formatFontConfigLabel(fontFallback, fontLatinFallback, fontMonoFallback, fontRev)

	cdpPort := p.cfg.CDPProxyPort
	if cdpPort <= 0 {
		cdpPort = config.DefaultCDPProxyPort
	}
	launcherPort := p.configuredAppLauncherPort()
	launcherToken := generateAppLauncherToken()

	chromeCLI := "--user-data-dir=/config/chrome-profile --remote-debugging-port=9222 --lang=zh-CN --no-first-run --no-default-browser-check --autoplay-policy=no-user-gesture-required"
	extra := strings.TrimSpace(tpl.ExtraChromeFlags)
	if scrollbarStyle == store.ScrollbarStyleOverlay {
		extra = withOverlayScrollbar(extra)
	}
	if extra != "" {
		chromeCLI += " " + extra
	}

	upstreamUser := strings.TrimSpace(p.cfg.UpstreamUser)
	if upstreamUser == "" {
		upstreamUser = "ange"
	}

	env := []string{
		"PUID=" + firstNonEmptyStr(tpl.PUID, "1000"),
		"PGID=" + firstNonEmptyStr(tpl.PGID, "1000"),
		"TZ=" + firstNonEmptyStr(tpl.TZ, "Asia/Shanghai"),
		"CUSTOM_USER=" + upstreamUser,
		"PASSWORD=" + p.cfg.UpstreamPass,
		"CHROME_CLI=" + chromeCLI,
		"BROWSER_KIOSK=" + kioskEnv,
		"ANGE_FONT_FALLBACK=" + fontFallback,
		"ANGE_FONT_LATIN_FALLBACK=" + fontLatinFallback,
		"ANGE_FONT_MONO_FALLBACK=" + fontMonoFallback,
		"ANGE_FONT_REV=" + strconv.FormatInt(fontRev, 10),
		"CDP_PROXY_PORT=" + strconv.Itoa(cdpPort),
		"APP_LAUNCHER_PORT=" + strconv.Itoa(launcherPort),
		"APP_LAUNCHER_TOKEN=" + launcherToken,
		"BROWSER_LANG=" + firstNonEmptyStr(tpl.Lang, "zh_CN:zh"),
		"BROWSER_UI_FONT_SIZE=" + firstNonEmptyStr(tpl.UIFontSize, "9"),
		"DOCKER_MODS=" + tpl.DockerMods,
		"INSTALL_PACKAGES=" + tpl.InstallPackages,
		"DISABLE_SUDO=true",
		"DISABLE_TERMINALS=true",
		"DISABLE_OPEN_TOOLS=true",
		"HARDEN_KEYBINDS=true",
		"NO_DECOR=true",
		"SELKIES_ENABLE_SHARING=false",
		"SELKIES_ENABLE_COLLAB=false",
		"SELKIES_FRAMERATE=" + firstNonEmptyStr(tpl.SelkiesFramerate, "30,8-60"),
		"SELKIES_USE_CSS_SCALING=" + firstNonEmptyStr(tpl.SelkiesUseCSSScaling, "false"),
		"SELKIES_VIDEO_FULLCOLOR=" + firstNonEmptyStr(tpl.SelkiesVideoFullcolor, "false"),
		"SELKIES_VIDEO_CRF=" + firstNonEmptyStr(tpl.SelkiesVideoCRF, "22,5-50"),
		"SELKIES_VIDEO_PAINTOVER_CRF=" + firstNonEmptyStr(tpl.SelkiesVideoPaintoverCRF, "14,5-50"),
		"SELKIES_USE_PAINT_OVER_QUALITY=" + firstNonEmptyStr(tpl.SelkiesUsePaintOverQuality, "true"),
		"SELKIES_VIDEO_BITRATE=" + firstNonEmptyStr(tpl.SelkiesVideoBitrate, "15000,100-1000000"),
		"SELKIES_AUDIO_ON_START=" + firstNonEmptyStr(tpl.SelkiesAudioOnStart, "true"),
		"SELKIES_AUDIO_FRAME_DURATION_MS=" + firstNonEmptyStr(tpl.SelkiesAudioFrameDurationMs, "10"),
		"SELKIES_AUDIO_REDUNDANCY=" + firstNonEmptyStr(tpl.SelkiesAudioRedundancy, "false"),
		"SELKIES_JPEG_QUALITY=" + firstNonEmptyStr(tpl.SelkiesJPEGQuality, "90,1-100"),
		"SELKIES_PAINT_OVER_JPEG_QUALITY=" + firstNonEmptyStr(tpl.SelkiesPaintOverJPEGQuality, "98,1-100"),
		"SELKIES_CPU_ENCODE_THREADING=" + firstNonEmptyStr(tpl.SelkiesCPUEncodeThreading, "true"),
		"SELKIES_UI_TITLE=" + firstNonEmptyStr(tpl.SelkiesUITitle, "AnGe-Chrome"),
	}

	hostConfigDir := store.HostConfigDir(hostData, id)
	binds := []string{
		hostConfigDir + ":/config",
	}
	if strings.TrimSpace(hostFonts) != "" {
		binds = append(binds, hostFonts+":/usr/local/share/fonts/ange:ro")
	}
	policyDirName := store.PolicyDirName(id.Namespace)
	if hostPolicy != "" {
		nsHostPolicy := filepath.Join(hostPolicy, policyDirName)
		binds = append(binds,
			nsHostPolicy+":/etc/opt/chrome/policies/managed:ro",
			nsHostPolicy+":/etc/chromium/policies/managed:ro",
		)
	}
	if hostInit != "" {
		binds = append(binds,
			filepath.Join(hostInit, "10-clean-chrome-locks.sh")+":/custom-cont-init.d/10-clean-chrome-locks.sh:ro",
			filepath.Join(hostInit, "20-chrome-keepalive.sh")+":/custom-cont-init.d/20-chrome-keepalive.sh:ro",
		)
	}

	labels := map[string]string{
		dockerctl.LabelManaged:        "true",
		dockerctl.LabelWorkspaceKey:   id.WorkspaceKey,
		dockerctl.LabelNamespace:      id.Namespace,
		dockerctl.LabelUserID:         id.UserID,
		dockerctl.LabelSlug:           id.Slug,
		dockerctl.LabelUIMode:         cleanMode,
		dockerctl.LabelKioskMode:      kioskLabel,
		dockerctl.LabelScrollbarStyle: scrollbarStyle,
		dockerctl.LabelFontConfig:     fontConfigLabel,
		dockerctl.LabelInitHash:       initscripts.CombinedHash(),
	}
	if hostPolicy != "" {
		labels[dockerctl.LabelPolicyDir] = policyDirName
	}
	if strings.TrimSpace(hostData) != "" {
		hostExtTpl := filepath.Join(hostData, "extension-templates")
		if id.Namespace == store.StandaloneNamespace {
			binds = append(binds, hostExtTpl+":/ange-ext-templates")
			env = append(env, "ANGE_EXT_TEMPLATE_ROLE=source")
			labels[dockerctl.LabelExtTemplates] = "source"
		} else {
			binds = append(binds, hostExtTpl+":/ange-ext-templates:ro")
			env = append(env, "ANGE_EXT_TEMPLATE_ROLE=target")
			labels[dockerctl.LabelExtTemplates] = "target"
		}
	}

	networkMode := strings.TrimSpace(p.cfg.PoolNetwork)
	if networkMode == "" {
		networkMode = "ange-chrome-net"
	}

	return dockerctl.CreateContainerSpec{
		Name:          id.ContainerName,
		Hostname:      id.ContainerName,
		Image:         tpl.Image,
		Env:           env,
		Labels:        labels,
		Binds:         binds,
		NetworkMode:   networkMode,
		ShmSize:       tpl.ShmSizeBytes,
		Memory:        tpl.MemLimitBytes,
		NanoCPUs:      tpl.NanoCPUs,
		SecurityOpt:   []string{"seccomp:unconfined"},
		RestartPolicy: "no",
	}
}

// CleanupWorkspaceContainer stops and removes the Docker container for workspaceKey without touching
// the user's persistent /config host directory; next launch will recreate the container on demand.
func (p *PoolManager) CleanupWorkspaceContainer(ctx context.Context, id store.WorkspaceIdentity) error {
	return p.cleanupWorkspaceContainer(ctx, id, false)
}

// DeleteWorkspace drops the managed container and runtime. Never remove host
// browser profiles as a side effect of deleting a record or revoking a key.
func (p *PoolManager) DeleteWorkspace(ctx context.Context, id store.WorkspaceIdentity) error {
	p.slotMu.Lock()
	defer p.slotMu.Unlock()
	return p.deleteWorkspaceLocked(ctx, id)
}

// ErrWorkspaceRecordDeleteFailed indicates Docker cleanup succeeded but the
// metadata commit failed. A retry can finish the deletion without a container.
var ErrWorkspaceRecordDeleteFailed = errors.New("容器已回收，工作区记录删除失败，请重试")

// DeleteWorkspaceAndRecord keeps a concurrent wake from provisioning a new
// container between Docker removal and the metadata commit.
func (p *PoolManager) DeleteWorkspaceAndRecord(ctx context.Context, id store.WorkspaceIdentity, ip, reason string) error {
	p.slotMu.Lock()
	defer p.slotMu.Unlock()
	if p.store.Stateless() {
		return store.ErrStatelessReadOnly
	}
	if err := p.deleteWorkspaceLocked(ctx, id); err != nil {
		return err
	}
	if _, err := p.store.DeleteWorkspace(id.WorkspaceKey, ip, reason); err != nil {
		return fmt.Errorf("%w: %w", ErrWorkspaceRecordDeleteFailed, err)
	}
	return nil
}

func (p *PoolManager) deleteWorkspaceLocked(ctx context.Context, id store.WorkspaceIdentity) error {
	if id.WorkspaceKey == store.StandaloneWorkspaceKey || id.Namespace == store.StandaloneNamespace {
		return store.ErrCannotDeleteStandalone
	}
	if expected, err := store.DeriveWorkspaceIdentity(id.Namespace, id.UserID); err != nil || expected != id {
		return errors.New("invalid workspace identity")
	}
	inst, ok := p.Get(id.WorkspaceKey)
	if ok {
		if _, err := inst.Manager.sleep(ctx, false); err != nil {
			return err
		}
	} else {
		stopSec := int(p.cfg.StopTimeout.Seconds())
		if stopSec <= 0 {
			stopSec = 20
		}
		if err := p.docker.StopContainer(ctx, id.ContainerName, stopSec); err != nil && !errors.Is(err, dockerctl.ErrContainerNotFound) {
			return err
		}
	}
	if err := p.docker.RemoveContainer(ctx, id.ContainerName, true); err != nil && !errors.Is(err, dockerctl.ErrContainerNotFound) {
		return err
	}
	if ok {
		p.mu.Lock()
		delete(p.instances, id.WorkspaceKey)
		p.mu.Unlock()
		inst.Manager.Close()
	}
	return nil
}

// WorkspacesByNamespace returns all in-memory workspace identities currently tracked under namespace.
func (p *PoolManager) WorkspacesByNamespace(namespace string) []store.WorkspaceIdentity {
	ns := strings.TrimSpace(namespace)
	if ns == "" || ns == store.StandaloneNamespace {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out []store.WorkspaceIdentity
	for _, inst := range p.instances {
		if inst.Identity.Namespace == ns {
			out = append(out, inst.Identity)
		}
	}
	return out
}

// Keep removal serialized with allocation so a wake cannot reuse a container
// between StopContainer and RemoveContainer.
func (p *PoolManager) cleanupWorkspaceContainer(ctx context.Context, id store.WorkspaceIdentity, onlyIdle bool) error {
	p.slotMu.Lock()
	defer p.slotMu.Unlock()
	return p.cleanupWorkspaceContainerLocked(ctx, id, onlyIdle)
}

func (p *PoolManager) cleanupWorkspaceContainerLocked(ctx context.Context, id store.WorkspaceIdentity, onlyIdle bool) error {
	inst, ok := p.Get(id.WorkspaceKey)
	if ok {
		if _, err := inst.Manager.sleep(ctx, onlyIdle); err != nil {
			return err
		}
	} else if err := p.stopContainer(ctx, id.ContainerName); err != nil {
		return err
	}
	return p.removeStoppedContainer(ctx, id.ContainerName, inst)
}

func (p *PoolManager) stopContainer(ctx context.Context, name string) error {
	stopSec := int(p.cfg.StopTimeout.Seconds())
	if stopSec <= 0 {
		stopSec = 20
	}
	err := p.docker.StopContainer(ctx, name, stopSec)
	if errors.Is(err, dockerctl.ErrContainerNotFound) {
		return nil
	}
	return err
}

// Do not force-remove a container restarted since inspection or clear its metadata on failure.
func (p *PoolManager) removeStoppedContainer(ctx context.Context, name string, inst *WorkspaceInstance) error {
	if err := p.docker.RemoveContainer(ctx, name, false); err != nil && !errors.Is(err, dockerctl.ErrContainerNotFound) {
		return err
	}
	if inst != nil {
		inst.setAppLauncher(0, "")
		inst.setContainerMeta(false, "")
	}
	return nil
}

// CloseWorkspaceWS severs all open proxied WebSocket streams belonging to workspaceKey.
func (p *PoolManager) CloseWorkspaceWS(workspaceKey string) int {
	inst, ok := p.Get(workspaceKey)
	if !ok {
		return 0
	}
	return inst.Proxy.CloseAllWS()
}

// Snapshots returns a PoolSummary and a sorted slice of WorkspaceSnapshots for /admin overview.
func (p *PoolManager) Snapshots() (PoolSummary, []WorkspaceSnapshot) {
	records := p.store.ListWorkspaces()
	recByKey := make(map[string]store.WorkspaceRecord, len(records))
	for _, r := range records {
		recByKey[r.WorkspaceKey] = r
	}

	p.mu.RLock()
	instByKey := make(map[string]*WorkspaceInstance, len(p.instances))
	for k, v := range p.instances {
		instByKey[k] = v
	}
	maxAct := p.maxActive
	defMode := p.defaultUIMode
	hostData := p.hostDataDir
	p.mu.RUnlock()

	seen := make(map[string]bool, len(recByKey)+len(instByKey))
	keys := make([]string, 0, len(recByKey)+len(instByKey))
	for _, r := range records {
		if !seen[r.WorkspaceKey] {
			seen[r.WorkspaceKey] = true
			keys = append(keys, r.WorkspaceKey)
		}
	}
	for k := range instByKey {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}

	snaps := make([]WorkspaceSnapshot, 0, len(keys))
	activeCount := 0
	var totalWS int64

	for _, key := range keys {
		rec, hasRec := recByKey[key]
		inst, hasInst := instByKey[key]

		var wsSnap WorkspaceSnapshot
		if hasRec {
			wsSnap = WorkspaceSnapshot{
				WorkspaceKey:  rec.WorkspaceKey,
				Namespace:     rec.Namespace,
				UserID:        rec.UserID,
				UserName:      rec.UserName,
				SourceName:    rec.SourceName,
				Slug:          rec.Slug,
				ContainerName: rec.ContainerName,
				UIMode:        rec.UIMode,
				RevokedBefore: rec.RevokedBefore,
				CreatedAt:     rec.CreatedAt,
			}
		} else if hasInst {
			wsSnap = WorkspaceSnapshot{
				WorkspaceKey:  inst.Identity.WorkspaceKey,
				Namespace:     inst.Identity.Namespace,
				UserID:        inst.Identity.UserID,
				Slug:          inst.Identity.Slug,
				ContainerName: inst.Identity.ContainerName,
				UIMode:        inst.UIMode(),
			}
		}

		if wsSnap.UIMode == "" {
			wsSnap.UIMode = defMode
		}

		if hasInst {
			st := inst.Manager.Status()
			exists, _ := inst.containerMeta()
			if st.State != StateSleeping {
				exists = true
			}
			if hasRec && rec.LastActiveAt > st.LastActiveAt {
				st.LastActiveAt = rec.LastActiveAt
			}
			wsSnap.ContainerExists = exists
			wsSnap.Status = st
			if st.State == StateReady || st.State == StateWaking || st.State == StateDraining {
				activeCount++
			}
			totalWS += st.ActiveWS
		} else {
			wsSnap.Status = StatusSnapshot{
				State:        StateSleeping,
				LastActiveAt: rec.LastActiveAt,
			}
		}
		snaps = append(snaps, wsSnap)
	}

	// Sort: active (READY/WAKING/DRAINING) first, then standalone/admin, then LastActiveAt desc
	sort.Slice(snaps, func(i, j int) bool {
		ai := snaps[i].Status.State != StateSleeping
		aj := snaps[j].Status.State != StateSleeping
		if ai != aj {
			return ai
		}
		if snaps[i].Status.LastActiveAt != snaps[j].Status.LastActiveAt {
			return snaps[i].Status.LastActiveAt > snaps[j].Status.LastActiveAt
		}
		return snaps[i].WorkspaceKey < snaps[j].WorkspaceKey
	})

	summary := PoolSummary{
		Enabled:           true,
		ActiveBrowsers:    activeCount,
		MaxActiveBrowsers: maxAct,
		TotalWorkspaces:   len(snaps),
		TotalActiveWS:     totalWS,
		DefaultUIMode:     defMode,
		Network:           p.cfg.PoolNetwork,
		HostDataDir:       hostData,
	}
	return summary, snaps
}

func firstNonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return b
}
