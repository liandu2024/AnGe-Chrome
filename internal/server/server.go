package server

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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/proxybridge"
	"ange-chrome/internal/store"
	"ange-chrome/internal/updater"
	"ange-chrome/internal/web"
)

const (
	Version = "0.4.6"

	DefaultProbeWaitMs    = 1500
	MinProbeWaitMs        = 0
	MaxProbeWaitMs        = 10000
	DefaultProbeTimeoutMs = 20000
	MinProbeTimeoutMs     = 3000
	MaxProbeTimeoutMs     = 45000
)

type ctxKeyVerifiedCaller struct{}

type probeRequestPayload struct {
	URL                 string `json:"url"`
	UserID              string `json:"userId"`
	OperatorID          string `json:"operatorId"`
	WaitMs              *int   `json:"waitMs"`
	TimeoutMs           *int   `json:"timeoutMs"`
	Screenshot          bool   `json:"screenshot"`
	ProxyServer         string `json:"proxyServer"`
	KeepTab             bool   `json:"keepTab"`
	Caller              string `json:"caller"`
	AddProxyToAllowlist bool   `json:"addProxyToAllowlist"`
}

// workspaceRuntime bundles the isolated lifecycle manager, proxy, CDP inspector, and immersive tab registry for a workspace.
type workspaceRuntime struct {
	id     store.WorkspaceIdentity
	uiMode string
	drv    driver.BrowserDriver
	mgr    *lifecycle.Manager
	px     *proxy.Handler
	cdp    cdp.Inspector
	tabs   *tabRegistry
}

// Dependencies bundles pre-constructed components for Server.
// Either Pool (multi-user dynamic container pool) or Driver+Lifecycle+Proxy (legacy single-container mode) must be provided.
type Dependencies struct {
	Config                   *config.Config
	Pool                     *lifecycle.PoolManager
	Driver                   driver.BrowserDriver
	Lifecycle                *lifecycle.Manager
	Proxy                    *proxy.Handler
	CDP                      cdp.Inspector
	Store                    *store.Store
	Updater                  *updater.Manager
	Tickets                  *auth.TicketStore
	Sessions                 *auth.SessionManager
	AdminSessions            *auth.AdminSessionManager
	RateLimiter              *auth.RateLimiter
	ProxyBridgeListenFn      func(network, address string) (net.Listener, error)
	ProxyBridgeDialFn        func(ctx context.Context, network, addr string) (net.Conn, error)
	ProxyBridgeNow           func() time.Time
	ProxyBridgeSweepInterval time.Duration
}

// Server wires HTTP control routes, /admin management console, launch ticket exchange, SSE wake progress, diagnostic probes, and reverse proxy streaming.
type Server struct {
	cfg           *config.Config
	pool          *lifecycle.PoolManager
	drv           driver.BrowserDriver
	mgr           *lifecycle.Manager
	px            *proxy.Handler
	cdp           cdp.Inspector
	tabs          *tabRegistry
	store         *store.Store
	updater       *updater.Manager
	tickets       *auth.TicketStore
	sess          *auth.SessionManager
	adminSess     *auth.AdminSessionManager
	limiter       *auth.RateLimiter
	revealLimiter *auth.QuotaLimiter
	aboutIcons    *aboutSiteIconResolver
	extIcons      *extensionIconResolver

	keyMutationMu sync.Mutex
	fontsMu       sync.Mutex
	policySyncMu  sync.Mutex

	wsTabsMu sync.Mutex
	wsTabs   map[string]*tabRegistry

	wsDevicesMu sync.Mutex
	wsDevices   map[string]*workspaceDeviceState

	cursorMapMu    sync.Mutex
	cursorMapCache map[string]cachedCursorMapEntry

	probeMu      sync.Mutex
	probeActive  int
	probeLimit   int
	policyActive atomic.Bool

	proxyBridge        *proxybridge.Manager
	pendingProxySyncMu sync.Mutex
	pendingProxySyncNS map[string]struct{}
	lastProxyReconcile time.Time

	mux *http.ServeMux
}

// New constructs the HTTP route handler and wires proxy close callbacks & persisted runtime settings.
func New(deps Dependencies) (*Server, error) {
	if deps.Config == nil {
		return nil, errors.New("server config must not be nil")
	}
	if deps.Pool == nil && (deps.Driver == nil || deps.Lifecycle == nil || deps.Proxy == nil) {
		return nil, errors.New("server requires either Pool or legacy Driver+Lifecycle+Proxy dependencies")
	}

	st := deps.Store
	if st == nil {
		idleMin := 0
		autoSleepDisabled := false
		if deps.Config.IdleTimeout == 0 {
			autoSleepDisabled = true
		} else {
			idleMin = int(deps.Config.IdleTimeout.Minutes())
			if idleMin <= 0 {
				idleMin = 1
			}
		}
		var err error
		st, err = store.Open(store.Options{
			Stateless:            true,
			EnvAPISecret:         deps.Config.APISecret,
			EnvStandalonePwdHash: deps.Config.StandalonePasswordHash,
			FlushInterval:        time.Hour,
			DefaultSettings: store.RuntimeSettings{
				IdleTimeoutMin:         idleMin,
				AutoSleepDisabled:      autoSleepDisabled,
				DisconnectGraceSec:     int(deps.Config.DisconnectGrace.Seconds()),
				KeepAliveMaxMin:        deps.Config.KeepAliveMaxMin,
				AllowPrivateURLs:       deps.Config.AllowPrivateURLs,
				ProbeMaxConcurrency:    deps.Config.ProbeMaxConcurrency,
				AllowedProbeProxies:    append([]string(nil), deps.Config.AllowedProbeProxies...),
				StandaloneLoginEnabled: deps.Config.StandalonePasswordHash != "",
				HideSelkiesSidebar:     true,
				DefaultUIMode:          deps.Config.DefaultUIMode,
				MobileAutoAdapt:        true,
				MaxActiveBrowsers:      deps.Config.MaxActiveBrowsers,
			},
		})
		if err != nil {
			return nil, fmt.Errorf("init fallback store: %w", err)
		}
	}

	effectiveSessionSecret := deps.Config.SessionSecret
	if effectiveSessionSecret == "" {
		effectiveSessionSecret = st.Sealer().DeriveSubkeyHex("ange-chrome-session-secret-v1")
	}

	tickets := deps.Tickets
	if tickets == nil {
		tickets = auth.NewTicketStore(auth.DefaultTicketTTL)
	}
	sess := deps.Sessions
	if sess == nil {
		sess = auth.NewSessionManager(effectiveSessionSecret, deps.Config.SessionTTL, deps.Config.TrustProxy, deps.Config.InsecureCookie)
	}
	adminSess := deps.AdminSessions
	if adminSess == nil {
		adminMaster := st.Sealer().DeriveSubkeyHex("ange-chrome-admin-master-v1")
		if deps.Config.SessionSecret != "" {
			adminMaster = deps.Config.SessionSecret
		}
		adminSess = auth.NewAdminSessionManager(adminMaster, deps.Config.SessionTTL, deps.Config.TrustProxy, deps.Config.InsecureCookie)
	}
	limiter := deps.RateLimiter
	if limiter == nil {
		limiter = auth.NewRateLimiter(auth.DefaultRateWindow, auth.DefaultRateMaxFails, auth.DefaultRateLockout)
	}

	cdpInspector := deps.CDP
	if cdpInspector == nil && deps.Pool == nil {
		cdpInspector = cdp.NewClient(deps.Config.CDPAddr, deps.Config.AllowPrivateURLs)
	}
	if deps.Pool == nil && cdpInspector != nil && strings.TrimSpace(deps.Config.AppLauncherToken) != "" {
		if cfgSetter, ok := cdpInspector.(cdp.AppLauncherConfigurer); ok {
			lPort := deps.Config.AppLauncherPort
			if lPort < 1024 || lPort > 65535 {
				lPort = config.DefaultAppLauncherPort
			}
			lHost := "127.0.0.1"
			if h, _, splitErr := net.SplitHostPort(strings.TrimSpace(deps.Config.CDPAddr)); splitErr == nil && strings.TrimSpace(h) != "" {
				lHost = strings.TrimSpace(h)
			}
			cfgSetter.SetAppLauncher(net.JoinHostPort(lHost, strconv.Itoa(lPort)), deps.Config.AppLauncherToken)
		}
	}
	if deps.Lifecycle != nil && deps.Proxy != nil {
		deps.Lifecycle.SetCloseAllWS(deps.Proxy.CloseAllWS)
	}

	upd := deps.Updater
	if upd == nil {
		var poolCoord updater.PoolCoordinator
		if deps.Pool != nil {
			poolCoord = deps.Pool
		}
		upd = updater.NewManager(updater.Options{
			Config:            deps.Config,
			Store:             st,
			Pool:              poolCoord,
			GatewayVersion:    Version,
			DisableBackground: true,
		})
	}

	s := &Server{
		cfg:                deps.Config,
		pool:               deps.Pool,
		drv:                deps.Driver,
		mgr:                deps.Lifecycle,
		px:                 deps.Proxy,
		cdp:                cdpInspector,
		store:              st,
		updater:            upd,
		tickets:            tickets,
		sess:               sess,
		adminSess:          adminSess,
		limiter:            limiter,
		revealLimiter:      auth.NewQuotaLimiter(time.Minute, RevealMaxPerMinute),
		aboutIcons:         newAboutSiteIconResolver(),
		wsTabs:             make(map[string]*tabRegistry),
		wsDevices:          make(map[string]*workspaceDeviceState),
		pendingProxySyncNS: make(map[string]struct{}),
		probeLimit:         config.DefaultProbeMaxConcurrency,
		mux:                http.NewServeMux(),
	}
	s.extIcons = newExtensionIconResolver(deps.Config.DataDir, deps.Config.Stateless, s.fetchStandaloneExtensionIcon)
	if cdpInspector != nil && deps.Lifecycle != nil {
		s.tabs = newTabRegistry(cdpInspector, deps.Lifecycle)
		s.tabs.namespace = store.StandaloneNamespace
		s.tabs.immersiveEnabled = s.legacyImmersiveShellEnabled
		s.tabs.immersiveMethod = func() string {
			return s.effectivePolicy(store.StandaloneNamespace).ImmersiveMethod
		}
		s.tabs.newTabMediaPolicy = func() string {
			return s.effectivePolicy(store.StandaloneNamespace).NewTabMediaPolicy
		}
		s.tabs.allowPrivateURLs = func() bool {
			return s.effectivePolicy(store.StandaloneNamespace).AllowPrivateURLs
		}
		s.tabs.singleTabMode = func() bool {
			return s.effectivePolicy(store.StandaloneNamespace).SingleTabMode
		}
	}
	if s.px != nil {
		s.px.SetHTMLHeadSnippet(s.buildSelkiesHeadSnippet)
	}
	if s.pool != nil {
		s.pool.SetHTMLHeadSnippet(s.buildSelkiesHeadSnippet)
	}
	s.initProxyBridge(deps)
	s.applyRuntimeSettingsInternal(st.GetSettings(), true)
	s.registerRoutes()
	return s, nil
}

func (s *Server) driverName() string {
	if s.drv != nil {
		return s.drv.Name()
	}
	if strings.TrimSpace(s.cfg.Driver) != "" {
		return s.cfg.Driver
	}
	return config.DriverSelkies
}

func (s *Server) effectiveDefaultUIMode() string {
	return s.store.DefaultUIMode()
}

func (s *Server) effectivePolicy(namespace string) store.EffectiveAppPolicy {
	return s.store.ResolveEffectivePolicy(namespace)
}

func (s *Server) resolveCallerUIMode(namespace, requestedUIMode string) (string, error) {
	return s.store.ResolveUIModeForNamespace(namespace, requestedUIMode)
}

func (s *Server) resolveRequestNamespace(r *http.Request) string {
	if r == nil {
		return store.StandaloneNamespace
	}
	if ec := embedContextFromRequest(r); ec != nil && ec.Namespace != "" {
		return ec.Namespace
	}
	if wsKey := proxy.WorkspaceKeyFromContext(r.Context()); wsKey != "" {
		if wsKey == store.StandaloneWorkspaceKey {
			return store.StandaloneNamespace
		}
		if idx := strings.IndexByte(wsKey, '/'); idx > 0 {
			return wsKey[:idx]
		}
	}
	if claims, err := s.sess.VerifyRequest(r); err == nil && claims != nil {
		if claims.Namespace != "" {
			return claims.Namespace
		}
		if idx := strings.IndexByte(claims.WorkspaceKey, '/'); idx > 0 {
			return claims.WorkspaceKey[:idx]
		}
	}
	return store.StandaloneNamespace
}

// tabRegistryForWorkspace returns a dedicated *tabRegistry isolated to workspaceKey.
func (s *Server) tabRegistryForWorkspace(id store.WorkspaceIdentity, inspector cdp.Inspector, mgr *lifecycle.Manager, uiMode string) *tabRegistry {
	if s.pool == nil && id.WorkspaceKey == "" && s.tabs != nil {
		return s.tabs
	}
	key := id.WorkspaceKey
	if key == "" {
		key = store.StandaloneWorkspaceKey
	}

	s.wsTabsMu.Lock()
	defer s.wsTabsMu.Unlock()

	reg, ok := s.wsTabs[key]
	if !ok || reg.ctrl == nil || reg.mgr != mgr {
		reg = newTabRegistry(inspector, mgr)
		reg.namespace = id.Namespace
		if reg.namespace == "" {
			reg.namespace = store.StandaloneNamespace
		}
		reg.setFallbackUIMode(uiMode)
		// Share outbound favicon HTTP clients and timing overrides when available so workspace registries inherit configured intervals.
		if s.tabs != nil {
			reg.favClient = s.tabs.favClient
			reg.favLANCli = s.tabs.favLANCli
			reg.closeGrace = s.tabs.closeGrace
			reg.pendingOpenTTL = s.tabs.pendingOpenTTL
			reg.pollEvery = s.tabs.pollEvery
			reg.windowCheckEvery = s.tabs.windowCheckEvery
			reg.resizeMeasureDelay = s.tabs.resizeMeasureDelay
			reg.extOptionsPollDelay = s.tabs.extOptionsPollDelay
			reg.switchPaintSettle = s.tabs.switchPaintSettle
		}
		wsIdentity := id
		reg.immersiveEnabled = func() bool {
			if !reg.available() {
				return false
			}
			if s.pool != nil && wsIdentity.WorkspaceKey != "" {
				if inst, ok := s.pool.Get(wsIdentity.WorkspaceKey); ok {
					return inst.UIMode() == store.UIModeImmersive
				}
			}
			if wsIdentity.WorkspaceKey != "" {
				if rec, exists := s.store.GetWorkspace(wsIdentity.WorkspaceKey); exists && rec.UIMode != "" {
					return rec.UIMode == store.UIModeImmersive
				}
			}
			return reg.getFallbackUIMode() == store.UIModeImmersive
		}
		reg.immersiveMethod = func() string {
			ns := wsIdentity.Namespace
			if ns == "" {
				ns = store.StandaloneNamespace
			}
			return s.effectivePolicy(ns).ImmersiveMethod
		}
		reg.newTabMediaPolicy = func() string {
			ns := wsIdentity.Namespace
			if ns == "" {
				ns = store.StandaloneNamespace
			}
			return s.effectivePolicy(ns).NewTabMediaPolicy
		}
		reg.allowPrivateURLs = func() bool {
			ns := wsIdentity.Namespace
			if ns == "" {
				ns = store.StandaloneNamespace
			}
			return s.effectivePolicy(ns).AllowPrivateURLs
		}
		reg.singleTabMode = func() bool {
			ns := wsIdentity.Namespace
			if ns == "" {
				ns = store.StandaloneNamespace
			}
			return s.effectivePolicy(ns).SingleTabMode
		}
		if s.pool != nil && wsIdentity.WorkspaceKey != "" {
			reg.ensureAwake = func(ctx context.Context) error {
				mode := reg.getFallbackUIMode()
				if rec, exists := s.store.GetWorkspace(wsIdentity.WorkspaceKey); exists && rec.UIMode != "" {
					mode = rec.UIMode
				}
				_, err := s.pool.EnsureAwake(ctx, wsIdentity, mode, "", "")
				return err
			}
		}
		s.wsTabs[key] = reg
	} else {
		reg.setFallbackUIMode(uiMode)
	}
	return reg
}

// resolveWorkspaceRuntime resolves the isolated workspace components for id without waking the container.
func (s *Server) resolveWorkspaceRuntime(id store.WorkspaceIdentity, requestedUIMode string) (*workspaceRuntime, error) {
	pol := s.effectivePolicy(id.Namespace)
	cleanMode, err := store.NormalizeUIMode(requestedUIMode, pol.DefaultUIMode)
	if err != nil {
		return nil, err
	}
	if s.pool != nil {
		inst, err := s.pool.GetOrCreate(id, requestedUIMode)
		if err != nil {
			return nil, err
		}
		tabs := s.tabRegistryForWorkspace(id, inst.CDP, inst.Manager, inst.UIMode())
		return &workspaceRuntime{
			id:     id,
			uiMode: inst.UIMode(),
			drv:    inst.Driver,
			mgr:    inst.Manager,
			px:     inst.Proxy,
			cdp:    inst.CDP,
			tabs:   tabs,
		}, nil
	}
	var tabs *tabRegistry
	if id.WorkspaceKey == "" {
		tabs = s.tabs
	} else {
		tabs = s.tabRegistryForWorkspace(id, s.cdp, s.mgr, cleanMode)
	}
	return &workspaceRuntime{
		id:     id,
		uiMode: cleanMode,
		drv:    s.drv,
		mgr:    s.mgr,
		px:     s.px,
		cdp:    s.cdp,
		tabs:   tabs,
	}, nil
}

func (s *Server) runtimeForSession(claims *auth.SessionClaims) (*workspaceRuntime, error) {
	if claims == nil {
		return s.resolveWorkspaceRuntime(store.StandaloneWorkspace(), s.effectiveDefaultUIMode())
	}
	var id store.WorkspaceIdentity
	var err error
	if claims.Namespace == store.StandaloneNamespace || claims.WorkspaceKey == store.StandaloneWorkspaceKey {
		id = store.StandaloneWorkspace()
	} else if claims.Namespace != "" && claims.UserID != "" {
		id, err = store.DeriveWorkspaceIdentity(claims.Namespace, claims.UserID)
		if err != nil {
			return nil, err
		}
	} else if strings.Contains(claims.WorkspaceKey, "/") {
		parts := strings.SplitN(claims.WorkspaceKey, "/", 2)
		id, err = store.DeriveWorkspaceIdentity(parts[0], parts[1])
		if err != nil {
			return nil, err
		}
	} else if s.pool != nil {
		id = store.StandaloneWorkspace()
	}
	pol := s.effectivePolicy(id.Namespace)
	uiMode := claims.UIMode
	if strings.HasPrefix(claims.SID, "embed:") && strings.TrimSpace(claims.UIMode) != "" {
		uiMode = strings.TrimSpace(claims.UIMode)
		if !pol.AllowClientUIModeOverride {
			uiMode = pol.DefaultUIMode
		}
		if s.store != nil && id.WorkspaceKey != "" {
			if _, err := s.store.EnsureWorkspace(id, uiMode); err != nil {
				return nil, err
			}
		}
	} else if !pol.AllowClientUIModeOverride {
		uiMode = pol.DefaultUIMode
	} else if id.WorkspaceKey != "" {
		if s.pool != nil {
			if inst, ok := s.pool.Get(id.WorkspaceKey); ok {
				uiMode = inst.UIMode()
			} else if rec, ok := s.store.GetWorkspace(id.WorkspaceKey); ok && rec.UIMode != "" {
				uiMode = rec.UIMode
			}
		} else if rec, ok := s.store.GetWorkspace(id.WorkspaceKey); ok && rec.UIMode != "" {
			uiMode = rec.UIMode
		}
	}
	return s.resolveWorkspaceRuntime(id, uiMode)
}

func (s *Server) preparePendingWakeTarget(id store.WorkspaceIdentity, uiMode, targetURL string) *tabRegistry {
	cleanTarget := strings.TrimSpace(targetURL)
	if cleanTarget == "" {
		return nil
	}
	rt, err := s.resolveWorkspaceRuntime(id, uiMode)
	if err != nil || rt == nil || rt.tabs == nil {
		return nil
	}
	wakeTTL := defaultPendingOpenTTL
	if s.cfg != nil && s.cfg.WakingTimeout > 0 {
		wakeTTL = s.cfg.WakingTimeout + defaultPendingOpenTTL
	}
	rt.tabs.MarkPendingWakeURL(cleanTarget, wakeTTL)
	return rt.tabs
}

func (s *Server) syncRuntimeSingleTabMode(ctx context.Context, rt *workspaceRuntime) {
	if rt == nil {
		return
	}
	if rt.tabs != nil {
		rt.tabs.syncAppLinkInterceptor(ctx)
		return
	}
	if rt.cdp == nil || (rt.mgr != nil && rt.mgr.State() != lifecycle.StateReady) {
		return
	}
	ns := rt.id.Namespace
	if ns == "" {
		ns = store.StandaloneNamespace
	}
	single := s.effectivePolicy(ns).SingleTabMode
	if stg, ok := rt.cdp.(cdp.SingleTabGuardController); ok {
		if single {
			eCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
			_ = stg.EnableSingleTabGuard(eCtx, "")
			cancel()
		} else {
			stg.DisableSingleTabGuard()
		}
	}
}

func (s *Server) ensureWorkspaceStandardWindowReady(ctx context.Context, rt *workspaceRuntime) {
	if rt == nil || rt.uiMode != store.UIModeStandard || rt.tabs == nil {
		return
	}
	if rt.mgr != nil && rt.mgr.State() != lifecycle.StateReady {
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_ = rt.tabs.RestoreStandardWindows(opCtx)
	cancel()
}

func (s *Server) scheduleSingleTabSyncOnWake(rt *workspaceRuntime, reqID string) {
	if rt == nil || rt.mgr == nil {
		return
	}
	if rt.mgr.State() == lifecycle.StateReady {
		sCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s.ensureWorkspaceStandardWindowReady(sCtx, rt)
		s.syncRuntimeSingleTabMode(sCtx, rt)
		cancel()
		return
	}
	go func() {
		waitTimeout := 45 * time.Second
		if s.cfg != nil && s.cfg.WakingTimeout > 0 {
			waitTimeout = s.cfg.WakingTimeout + 5*time.Second
		}
		wCtx, cancel := context.WithTimeout(context.Background(), waitTimeout)
		defer cancel()
		snap, ch, unsub := rt.mgr.SubscribeWake(reqID)
		defer unsub()
		if snap.Stage == lifecycle.StageReady || rt.mgr.State() == lifecycle.StateReady {
			s.ensureWorkspaceStandardWindowReady(wCtx, rt)
			s.syncRuntimeSingleTabMode(wCtx, rt)
			return
		}
		for {
			select {
			case <-wCtx.Done():
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				if ev.Stage == lifecycle.StageReady {
					s.ensureWorkspaceStandardWindowReady(wCtx, rt)
					s.syncRuntimeSingleTabMode(wCtx, rt)
					return
				}
				if ev.Stage == lifecycle.StageError {
					return
				}
			}
		}
	}()
}

func (s *Server) navigateWorkspaceInPlace(ctx context.Context, rt *workspaceRuntime, cleanURL string, async bool) error {
	if rt == nil || rt.cdp == nil {
		return errors.New("workspace cdp client unavailable")
	}
	var releaseTask func()
	if rt.mgr != nil {
		releaseTask = rt.mgr.BeginTask()
		defer releaseTask()
	}
	s.syncRuntimeSingleTabMode(ctx, rt)
	if ts, ok := rt.cdp.(cdp.WorkspaceTroubleshooter); ok {
		tCtx, tCancel := context.WithTimeout(ctx, cdp.DefaultAsyncCommitWait)
		_ = ts.Telemetry().EnsureStarted(tCtx)
		tCancel()
	}
	if rt.tabs != nil {
		rt.tabs.MarkPendingWakeURL(cleanURL, defaultPendingOpenTTL)
	}
	var err error
	if optNav, ok := rt.cdp.(cdp.OptionsNavigator); ok {
		err = optNav.NavigateWithOptions(ctx, cleanURL, cdp.OpenOptions{
			InPlace:    true,
			Async:      async,
			CommitWait: cdp.DefaultAsyncCommitWait,
		})
	} else if tc, ok := rt.cdp.(cdp.TabController); ok {
		if pages, lErr := tc.ListTabs(ctx); lErr == nil && len(pages) > 0 {
			chosenID := pages[0].ID
			if rt.tabs != nil {
				if pref := rt.tabs.preferredSingleTabPrimaryID(); pref != "" {
					for _, p := range pages {
						if p.ID == pref {
							chosenID = pref
							break
						}
					}
				}
			}
			err = tc.NavigateTab(ctx, chosenID, cleanURL)
			_ = tc.ActivateTab(ctx, chosenID)
		} else {
			err = rt.cdp.Navigate(ctx, cleanURL)
		}
	} else {
		err = rt.cdp.Navigate(ctx, cleanURL)
	}
	if err != nil && rt.tabs != nil {
		rt.tabs.ClearPendingWakeURL(cleanURL)
	}
	return err
}

func (s *Server) triggerWorkspaceWake(ctx context.Context, id store.WorkspaceIdentity, uiMode, reqID, targetURL string) (*workspaceRuntime, string, lifecycle.State, error) {
	pol := s.effectivePolicy(id.Namespace)
	if pol.SingleTabMode && strings.TrimSpace(targetURL) != "" {
		if curRT, rErr := s.resolveWorkspaceRuntime(id, uiMode); rErr == nil && curRT != nil && curRT.mgr != nil && curRT.mgr.State() == lifecycle.StateReady {
			rt, outReq, st, wErr := s.triggerWorkspaceWake(ctx, id, uiMode, reqID, "")
			if wErr != nil {
				return rt, outReq, st, wErr
			}
			navCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			nErr := s.navigateWorkspaceInPlace(navCtx, rt, targetURL, false)
			cancel()
			if nErr != nil {
				return rt, outReq, st, nErr
			}
			return rt, outReq, st, nil
		}
	}
	preTabs := s.preparePendingWakeTarget(id, uiMode, targetURL)
	if s.pool != nil {
		inst, outReq, st, err := s.pool.TriggerWake(ctx, id, uiMode, reqID, targetURL)
		if err != nil {
			if preTabs != nil {
				preTabs.ClearPendingWakeURL(targetURL)
			}
			return nil, "", lifecycle.StateSleeping, err
		}
		tabs := s.tabRegistryForWorkspace(id, inst.CDP, inst.Manager, inst.UIMode())
		if strings.TrimSpace(targetURL) != "" && tabs != nil && tabs != preTabs {
			tabs.MarkPendingWakeURL(targetURL, s.cfg.WakingTimeout+defaultPendingOpenTTL)
		}
		rtOut := &workspaceRuntime{
			id:     id,
			uiMode: inst.UIMode(),
			drv:    inst.Driver,
			mgr:    inst.Manager,
			px:     inst.Proxy,
			cdp:    inst.CDP,
			tabs:   tabs,
		}
		s.scheduleSingleTabSyncOnWake(rtOut, outReq)
		return rtOut, outReq, st, nil
	}

	if id.WorkspaceKey != "" {
		if _, err := s.store.EnsureWorkspace(id, uiMode); err != nil {
			if preTabs != nil {
				preTabs.ClearPendingWakeURL(targetURL)
			}
			return nil, "", lifecycle.StateSleeping, err
		}
	}
	rt, err := s.resolveWorkspaceRuntime(id, uiMode)
	if err != nil {
		if preTabs != nil {
			preTabs.ClearPendingWakeURL(targetURL)
		}
		return nil, "", lifecycle.StateSleeping, err
	}
	if strings.TrimSpace(targetURL) != "" && rt.tabs != nil && rt.tabs != preTabs {
		rt.tabs.MarkPendingWakeURL(targetURL, s.cfg.WakingTimeout+defaultPendingOpenTTL)
	}
	outReq, st := rt.mgr.TriggerWake(reqID, targetURL)
	s.scheduleSingleTabSyncOnWake(rt, outReq)
	return rt, outReq, st, nil
}

func (s *Server) ensureWorkspaceAwake(ctx context.Context, id store.WorkspaceIdentity, uiMode, reqID, targetURL string) (*workspaceRuntime, error) {
	pol := s.effectivePolicy(id.Namespace)
	if pol.SingleTabMode && strings.TrimSpace(targetURL) != "" {
		rt, err := s.ensureWorkspaceAwake(ctx, id, uiMode, reqID, "")
		if err != nil {
			return rt, err
		}
		if err := s.navigateWorkspaceInPlace(ctx, rt, targetURL, false); err != nil {
			return rt, err
		}
		return rt, nil
	}

	// Pre-heal leftover chromeless --app / fullscreen windows on already-READY containers before Manager.EnsureAwake
	// runs cdp.Navigate(targetURL), preventing Navigate from reusing a blank --app placeholder window.
	if strings.TrimSpace(targetURL) != "" {
		if cleanMode, mErr := store.NormalizeUIMode(uiMode, pol.DefaultUIMode); mErr == nil && cleanMode == store.UIModeStandard {
			if s.pool != nil {
				if existing, ok := s.pool.Get(id.WorkspaceKey); ok && existing.Manager != nil && existing.Manager.State() == lifecycle.StateReady {
					_, _ = s.pool.GetOrCreate(id, store.UIModeStandard)
					if !s.pool.ContainerNeedsImmersiveRecreate(ctx, existing) {
						preReg := s.tabRegistryForWorkspace(id, existing.CDP, existing.Manager, store.UIModeStandard)
						s.ensureWorkspaceStandardWindowReady(ctx, &workspaceRuntime{
							id:     id,
							uiMode: store.UIModeStandard,
							mgr:    existing.Manager,
							cdp:    existing.CDP,
							tabs:   preReg,
						})
					}
				}
			} else if preRT, rErr := s.resolveWorkspaceRuntime(id, store.UIModeStandard); rErr == nil && preRT != nil && preRT.mgr != nil && preRT.mgr.State() == lifecycle.StateReady {
				s.ensureWorkspaceStandardWindowReady(ctx, preRT)
			}
		}
	}

	preTabs := s.preparePendingWakeTarget(id, uiMode, targetURL)
	if s.pool != nil {
		inst, err := s.pool.EnsureAwake(ctx, id, uiMode, reqID, targetURL)
		if err != nil {
			if preTabs != nil {
				preTabs.ClearPendingWakeURL(targetURL)
			}
			return nil, err
		}
		tabs := s.tabRegistryForWorkspace(id, inst.CDP, inst.Manager, inst.UIMode())
		if strings.TrimSpace(targetURL) != "" && tabs != nil && tabs != preTabs {
			tabs.MarkPendingWakeURL(targetURL, defaultPendingOpenTTL)
		}
		rtOut := &workspaceRuntime{
			id:     id,
			uiMode: inst.UIMode(),
			drv:    inst.Driver,
			mgr:    inst.Manager,
			px:     inst.Proxy,
			cdp:    inst.CDP,
			tabs:   tabs,
		}
		s.ensureWorkspaceStandardWindowReady(ctx, rtOut)
		s.syncRuntimeSingleTabMode(ctx, rtOut)
		return rtOut, nil
	}

	if id.WorkspaceKey != "" {
		if _, err := s.store.EnsureWorkspace(id, uiMode); err != nil {
			if preTabs != nil {
				preTabs.ClearPendingWakeURL(targetURL)
			}
			return nil, err
		}
	}
	rt, err := s.resolveWorkspaceRuntime(id, uiMode)
	if err != nil {
		if preTabs != nil {
			preTabs.ClearPendingWakeURL(targetURL)
		}
		return nil, err
	}
	if strings.TrimSpace(targetURL) != "" && rt.tabs != nil && rt.tabs != preTabs {
		rt.tabs.MarkPendingWakeURL(targetURL, s.cfg.WakingTimeout+defaultPendingOpenTTL)
	}
	if err := rt.mgr.EnsureAwake(ctx, reqID, targetURL); err != nil {
		if rt.tabs != nil {
			rt.tabs.ClearPendingWakeURL(targetURL)
		}
		return rt, err
	}
	s.ensureWorkspaceStandardWindowReady(ctx, rt)
	s.syncRuntimeSingleTabMode(ctx, rt)
	return rt, nil
}

func (s *Server) streamContext(r *http.Request, key string, claims *auth.SessionClaims) context.Context {
	ctx := proxy.WithWorkspaceKey(r.Context(), key)
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return ctx
	}
	return proxy.WithStreamCheck(ctx, func() bool {
		return (claims.IssuerKeyID == "" || s.store.ActiveIssuer(claims.IssuerKeyID, claims.Namespace)) &&
			!s.store.IsWorkspaceSessionRevoked(key, claims.IssuedAt, claims.IssuedAtNano)
	})
}

func (s *Server) closeInvalidStreams() {
	if s.px != nil {
		s.px.CloseInvalidWS()
	}
	if s.pool != nil {
		for _, inst := range s.pool.RunningInstances() {
			inst.Proxy.CloseInvalidWS()
		}
	}
}

func (s *Server) closeWorkspaceWebSockets(workspaceKey string) int {
	closed := 0
	if s.pool != nil {
		closed += s.pool.CloseWorkspaceWS(workspaceKey)
	}
	if s.px != nil {
		closed += s.px.CloseWorkspaceWS(workspaceKey)
	}
	return closed
}

// verifyBrowserSession validates signature, expiry, and workspace-level RevokedBefore timestamp.
// If the session belongs to a revoked workspace, it immediately clears the stale cookie and returns ErrInvalidSession.
func (s *Server) verifyBrowserSession(w http.ResponseWriter, r *http.Request) (*auth.SessionClaims, error) {
	if ec := embedContextFromRequest(r); ec != nil && ec.Claims != nil {
		return ec.Claims, nil
	}
	claims, err := s.sess.VerifyRequest(r)
	if err != nil {
		return nil, err
	}
	wsKey := strings.TrimSpace(claims.WorkspaceKey)
	if wsKey == "" && claims.Namespace != "" && claims.UserID != "" {
		wsKey = claims.Namespace + "/" + claims.UserID
	}
	if (claims.IssuerKeyID != "" && !s.store.ActiveIssuer(claims.IssuerKeyID, claims.Namespace)) ||
		s.store.IsWorkspaceSessionRevoked(wsKey, claims.IssuedAt, claims.IssuedAtNano) {
		if w != nil {
			s.sess.ClearCookie(w, r)
		}
		return nil, auth.ErrInvalidSession
	}
	return claims, nil
}

func writeCapacityError(w http.ResponseWriter, capErr *lifecycle.CapacityReachedError) {
	w.Header().Set("Retry-After", "5")
	writeJSON(w, http.StatusTooManyRequests, map[string]any{
		"ok":        false,
		"error":     "capacity_reached",
		"active":    capErr.Active,
		"maxActive": capErr.MaxActive,
		"message":   capErr.Error(),
	})
}

func buildSelkiesStreamLayoutStyle(theme string) string {
	rootVarCSS := `:root { --ag-stream-bg: #ffffff; } @media (prefers-color-scheme: dark) { :root { --ag-stream-bg: #0f1115; } }`
	if theme == "dark" {
		rootVarCSS = `:root { --ag-stream-bg: #0f1115; }`
	} else if theme == "light" {
		rootVarCSS = `:root { --ag-stream-bg: #ffffff; }`
	}
	return `<style id="ange-stream-layout">` +
		rootVarCSS +
		` html, body, #app, .video-container { background-color: var(--ag-stream-bg, #ffffff) !important; }` +
		` .video-container { justify-content: flex-start !important; align-items: flex-start !important; }` +
		` .video-container video { object-position: 0 0 !important; }` +
		`</style>`
}

func (s *Server) buildSelkiesHeadSnippet(r *http.Request) string {
	rt := s.store.GetSettings()
	ns := s.resolveRequestNamespace(r)
	pol := s.effectivePolicy(ns)
	theme := resolveEffectiveShellTheme(r, "")
	streamCfg := rt.Stream
	if s.embedIsTroubleshootProfile(r) {
		streamCfg = applyTroubleshootStreamSettings(streamCfg)
	}
	payload := struct {
		Stream      store.StreamSettings `json:"stream"`
		Theme       string               `json:"theme"`
		HideSidebar bool                 `json:"hideSidebar"`
		Namespace   string               `json:"namespace"`
		PolicyRev   int64                `json:"policyRev"`
	}{
		Stream:      streamCfg,
		Theme:       theme,
		HideSidebar: pol.HideSelkiesSidebar,
		Namespace:   ns,
		PolicyRev:   pol.PolicyRevision,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return web.BuildEmbedHeadSnippet(embedPrefixFromRequest(r)) +
		buildSelkiesStreamLayoutStyle(theme) +
		`<script data-ange-inject="1">(function(){` +
		`try{if(!window.isSecureContext&&typeof window.VideoDecoder==='undefined'){Object.defineProperty(window,'isSecureContext',{get:function(){return true;},configurable:true});}}catch(e){}` +
		`try{window.__angeAllowInsecureStream=true;}catch(e){}` +
		buildAudioUnlockAndControlJS() +
		`var data=` + string(raw) + `;` +
		`try{var cfg=data.stream;if(cfg&&cfg.revision){` +
		`var prefix=(window.location.origin+window.location.pathname).replace(/[^a-zA-Z0-9._-]/g,'_');` +
		`var revKey=prefix+'__ange_stream_rev';` +
		`if(localStorage.getItem(revKey)!==String(cfg.revision)||localStorage.getItem(prefix+'_useCssScaling_explicit_choice')!=='true'){` +
		`localStorage.setItem(prefix+'_framerate',String(cfg.framerate));` +
		`localStorage.setItem(prefix+'_video_crf',String(cfg.videoCrf));` +
		`localStorage.setItem(prefix+'_use_paint_over_quality',String(cfg.usePaintOver));` +
		`localStorage.setItem(prefix+'_use_paint_over_quality_explicit_choice','true');` +
		`localStorage.setItem(prefix+'_video_paintover_crf',String(cfg.paintOverCrf));` +
		`localStorage.setItem(prefix+'_video_fullcolor',String(cfg.videoFullcolor));` +
		`localStorage.setItem(prefix+'_useCssScaling',String(cfg.useCssScaling));` +
		`localStorage.setItem(prefix+'_useCssScaling_explicit_choice','true');` +
		`localStorage.setItem(prefix+'_video_bitrate',String(cfg.videoBitrateMbps*1000));` +
		`localStorage.setItem(prefix+'_cpu_encode_threading',String(cfg.cpuEncodeThreading));` +
		`localStorage.setItem(prefix+'_cpu_encode_threading_explicit_choice','true');` +
		`localStorage.setItem(prefix+'_audio_bitrate',String(cfg.audioBitrateKbps*1000));` +
		`localStorage.setItem(prefix+'_rate_control_mode','crf');` +
		`var ccPayload=JSON.stringify({kbps:cfg.videoBitrateMbps*1000,at:Date.now()});` +
		`localStorage.setItem(prefix+'_cc_start',ccPayload);` +
		`localStorage.setItem(prefix+'_cc_start_primary',ccPayload);` +
		`localStorage.setItem(revKey,String(cfg.revision));` +
		`}}}catch(e){}` +
		`try{if(data.hideSidebar===true){` +
		`var hs=document.createElement('style');` +
		`hs.id='ange-hide-sidebar';` +
		`hs.textContent='#root,#dashboard-root{display:none!important;visibility:hidden!important;pointer-events:none!important;}';` +
		`(document.head||document.documentElement).appendChild(hs);` +
		`if(typeof window.postMessage==='function'){` +
		`var origPM=window.postMessage.bind(window);` +
		`var patchSidebar=function(p){` +
		`if(!p||typeof p!=='object')return p;` +
		`var out=Array.isArray(p)?p.slice():Object.assign({},p);` +
		`out.ui_show_sidebar={value:false,locked:true};` +
		`if(out.settings&&typeof out.settings==='object'&&!Array.isArray(out.settings)){` +
		`out.settings=Object.assign({},out.settings,{ui_show_sidebar:{value:false,locked:true}});` +
		`}` +
		`if(out.bools&&typeof out.bools==='object'&&!Array.isArray(out.bools)){` +
		`out.bools=Object.assign({},out.bools,{ui_show_sidebar:{value:false,locked:true}});` +
		`}` +
		`return out;` +
		`};` +
		`window.postMessage=function(msg){` +
		`try{` +
		`if(msg&&typeof msg==='object'&&msg.type==='serverSettings'&&msg.payload&&typeof msg.payload==='object'){` +
		`var args=Array.prototype.slice.call(arguments);` +
		`args[0]=Object.assign({},msg,{payload:patchSidebar(msg.payload)});` +
		`return origPM.apply(window,args);` +
		`}` +
		`}catch(e){}` +
		`return origPM.apply(window,arguments);` +
		`};` +
		`}` +
		`}}catch(e){}` +
		`try{window.addEventListener('storage',function(e){` +
		`if(!e)return;` +
		`if(e.key==='ange_chrome_policy_updated:'+data.namespace){window.location.reload();}` +
		`else if(window.top===window.self&&e.key==='ange_chrome_stream_updated'){window.location.reload();}` +
		`});}catch(e){}` +
		`try{var theme=data.theme;if(theme==='light'||theme==='dark'){` +
		`var root=document.documentElement;` +
		`root.dataset.angeTheme=theme;` +
		`root.style.colorScheme=theme;` +
		`root.style.setProperty('--ag-stream-bg',theme==='dark'?'#0f1115':'#ffffff');` +
		`if(typeof window.matchMedia==='function'){` +
		`var origMM=window.matchMedia.bind(window);` +
		`window.matchMedia=function(q){` +
		`var res=origMM(q);` +
		`var s=String(q||'').toLowerCase();` +
		`if(s.indexOf('prefers-color-scheme')!==-1){` +
		`var want=null;` +
		`if(s.indexOf('dark')!==-1){want=(theme==='dark');}` +
		`else if(s.indexOf('light')!==-1){want=(theme==='light');}` +
		`if(want!==null){` +
		`var wrap=Object.create(Object.getPrototypeOf(res));` +
		`Object.defineProperties(wrap,{` +
		`matches:{get:function(){return want;},enumerable:true},` +
		`media:{get:function(){return res.media;},enumerable:true},` +
		`onchange:{get:function(){return res.onchange;},set:function(v){res.onchange=v;},enumerable:true},` +
		`addEventListener:{value:function(){return res.addEventListener.apply(res,arguments);}},` +
		`removeEventListener:{value:function(){return res.removeEventListener.apply(res,arguments);}},` +
		`addListener:{value:function(){return res.addListener?res.addListener.apply(res,arguments):undefined;}},` +
		`removeListener:{value:function(){return res.removeListener?res.removeListener.apply(res,arguments):undefined;}},` +
		`dispatchEvent:{value:function(){return res.dispatchEvent.apply(res,arguments);}}` +
		`});return wrap;}` +
		`}return res;};` +
		`}}}catch(e){}` +
		buildNativeCursorMapperJS() +
		buildSelkiesFrameSyncJS() +
		buildDeviceReporterAndTouchGuardJS() +
		s.buildImmersiveStreamGuardsJS(r, pol.ImmersiveMethod) +
		`})();</script>`
}

func (s *Server) buildImmersiveStreamGuardsJS(r *http.Request, immersiveMethod string) string {
	if r == nil || !proxy.ImmersiveStreamFromContext(r.Context()) {
		return ""
	}
	// F11 keydown guard applies to all immersive methods (fullscreen, kiosk, crop, app); top-8px pointer guard applies ONLY to fullscreen.
	js := `try{window.addEventListener('keydown',function(e){if(e&&(e.key==='F11'||e.code==='F11'||e.keyCode===122)){e.preventDefault();e.stopImmediatePropagation();}},true);}catch(e){}`
	if store.NormalizeImmersiveMethod(immersiveMethod) == store.ImmersiveMethodFullscreen {
		js += `try{var agBlockTopEdge=function(e){if(!e||document.pointerLockElement)return;if(typeof e.clientY==='number'&&e.clientY<8){e.stopImmediatePropagation();}};` +
			`['mousemove','pointermove','pointerrawupdate','mousedown','mouseup','pointerdown','pointerup'].forEach(function(t){window.addEventListener(t,agBlockTopEdge,true);});}catch(e){}`
	}
	return js
}

// hotSwitchUIModeWorkspaces hot-switches workspaces in namespaces when their effective DefaultUIMode changes
// between "immersive" and "standard":
//   - Synchronizes targetUIMode across all initialized instances (including sleeping ones without waking them).
//   - For running containers entering/leaving kiosk (e.g. immersive+kiosk <-> standard), smoothly recreates
//     the container without --kiosk while preserving /config.
//   - For running containers switching immersive+app or immersive+fullscreen -> standard, immediately restores
//     a maximized regular Chrome window with native tab bar & address bar via CDP and closes --app placeholders.
//   - For running containers switching standard -> immersive, applies the target ImmersiveMethod immediately.
func (s *Server) hotSwitchUIModeWorkspaces(ctx context.Context, namespaces ...string) {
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

	if s.pool != nil {
		s.pool.SyncTargetUIModeForNamespaces(namespaces...)
		for _, inst := range s.pool.RunningInstances() {
			ns := strings.ToLower(strings.TrimSpace(inst.Identity.Namespace))
			if ns == "" {
				ns = store.StandaloneNamespace
			}
			if !targetNS[ns] {
				continue
			}
			eff := s.effectivePolicy(ns)
			reg := s.tabRegistryForWorkspace(inst.Identity, inst.CDP, inst.Manager, eff.DefaultUIMode)
			if eff.DefaultUIMode == store.UIModeStandard {
				if recreated, _ := s.pool.HotSwitchKioskForUIMode(ctx, inst, store.UIModeStandard); recreated {
					reg.invalidateMetricsCache()
					continue
				}
				reg.setFallbackUIMode(store.UIModeStandard)
				_ = reg.RestoreStandardWindows(ctx)
				reg.SyncSingleTabPolicy(ctx)
			} else {
				if recreated, _ := s.pool.HotSwitchKioskForUIMode(ctx, inst, store.UIModeImmersive); recreated {
					reg.invalidateMetricsCache()
					continue
				}
				reg.setFallbackUIMode(store.UIModeImmersive)
				_ = reg.ApplyImmersiveMethod(ctx, eff.ImmersiveMethod)
				reg.SyncSingleTabPolicy(ctx)
			}
		}
		return
	}

	if s.mgr == nil || s.mgr.State() != lifecycle.StateReady {
		return
	}
	s.wsTabsMu.Lock()
	regs := make([]*tabRegistry, 0, len(s.wsTabs))
	for _, reg := range s.wsTabs {
		regs = append(regs, reg)
	}
	s.wsTabsMu.Unlock()

	appliedStandalone := false
	for _, reg := range regs {
		ns := strings.ToLower(strings.TrimSpace(reg.namespace))
		if ns == "" {
			ns = store.StandaloneNamespace
		}
		if !targetNS[ns] {
			continue
		}
		eff := s.effectivePolicy(ns)
		reg.setFallbackUIMode(eff.DefaultUIMode)
		if eff.DefaultUIMode == store.UIModeStandard {
			_ = reg.RestoreStandardWindows(ctx)
		} else {
			_ = reg.ApplyImmersiveMethod(ctx, eff.ImmersiveMethod)
		}
		reg.SyncSingleTabPolicy(ctx)
		if ns == store.StandaloneNamespace {
			appliedStandalone = true
		}
	}
	if !appliedStandalone && targetNS[store.StandaloneNamespace] && s.tabs != nil {
		eff := s.effectivePolicy(store.StandaloneNamespace)
		s.tabs.setFallbackUIMode(eff.DefaultUIMode)
		if eff.DefaultUIMode == store.UIModeStandard {
			_ = s.tabs.RestoreStandardWindows(ctx)
		} else {
			_ = s.tabs.ApplyImmersiveMethod(ctx, eff.ImmersiveMethod)
		}
		s.tabs.SyncSingleTabPolicy(ctx)
	}
}

// hotSwitchImmersiveWorkspaces hot-switches running immersive workspaces in namespaces:
// entering or leaving kiosk smoothly stops, recreates (preserving /config), and asynchronously re-wakes the container,
// while fullscreen <-> crop switches window state instantaneously via CDP with zero container restart.
func (s *Server) hotSwitchImmersiveWorkspaces(ctx context.Context, namespaces ...string) {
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

	if s.pool != nil {
		for _, inst := range s.pool.RunningInstances() {
			ns := strings.ToLower(strings.TrimSpace(inst.Identity.Namespace))
			if ns == "" {
				ns = store.StandaloneNamespace
			}
			if !targetNS[ns] || inst.UIMode() != store.UIModeImmersive {
				continue
			}
			eff := s.effectivePolicy(ns)
			reg := s.tabRegistryForWorkspace(inst.Identity, inst.CDP, inst.Manager, store.UIModeImmersive)
			if recreated, _ := s.pool.HotSwitchImmersiveKiosk(ctx, inst); recreated {
				reg.invalidateMetricsCache()
				continue
			}
			_ = reg.ApplyImmersiveMethod(ctx, eff.ImmersiveMethod)
		}
		return
	}

	if s.mgr == nil || s.mgr.State() != lifecycle.StateReady {
		return
	}
	s.wsTabsMu.Lock()
	regs := make([]*tabRegistry, 0, len(s.wsTabs))
	for _, reg := range s.wsTabs {
		regs = append(regs, reg)
	}
	s.wsTabsMu.Unlock()

	applied := false
	for _, reg := range regs {
		ns := strings.ToLower(strings.TrimSpace(reg.namespace))
		if ns == "" {
			ns = store.StandaloneNamespace
		}
		if !targetNS[ns] || !reg.isImmersive() {
			continue
		}
		eff := s.effectivePolicy(ns)
		_ = reg.ApplyImmersiveMethod(ctx, eff.ImmersiveMethod)
		applied = true
	}
	if !applied && len(regs) == 0 && targetNS[store.StandaloneNamespace] && s.tabs != nil && s.tabs.isImmersive() {
		eff := s.effectivePolicy(store.StandaloneNamespace)
		_ = s.tabs.ApplyImmersiveMethod(ctx, eff.ImmersiveMethod)
	}
}

// hotSyncNewTabMediaPolicyWorkspaces immediately disarms active pre-interaction media gates in running
// workspaces whose effective newTabMediaPolicy was switched to "autoplay".
func (s *Server) hotSyncNewTabMediaPolicyWorkspaces(ctx context.Context, namespaces ...string) {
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

	if s.pool != nil {
		for _, inst := range s.pool.RunningInstances() {
			ns := strings.ToLower(strings.TrimSpace(inst.Identity.Namespace))
			if ns == "" {
				ns = store.StandaloneNamespace
			}
			if !targetNS[ns] {
				continue
			}
			reg := s.tabRegistryForWorkspace(inst.Identity, inst.CDP, inst.Manager, inst.UIMode())
			reg.SyncMediaGatePolicy(ctx)
		}
		return
	}

	s.wsTabsMu.Lock()
	regs := make([]*tabRegistry, 0, len(s.wsTabs))
	for _, reg := range s.wsTabs {
		regs = append(regs, reg)
	}
	s.wsTabsMu.Unlock()

	synced := false
	for _, reg := range regs {
		ns := strings.ToLower(strings.TrimSpace(reg.namespace))
		if ns == "" {
			ns = store.StandaloneNamespace
		}
		if !targetNS[ns] {
			continue
		}
		reg.SyncMediaGatePolicy(ctx)
		synced = true
	}
	if !synced && targetNS[store.StandaloneNamespace] && s.tabs != nil {
		s.tabs.SyncMediaGatePolicy(ctx)
	}
}

// hotSyncSingleTabModeWorkspaces immediately enables/disables SingleTabGuard (and coordinates AppLinkBridge mutual exclusion
// plus stock extra-tab convergence) across all running workspaces in the target namespaces.
func (s *Server) hotSyncSingleTabModeWorkspaces(ctx context.Context, namespaces ...string) {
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

	if s.pool != nil {
		for _, inst := range s.pool.RunningInstances() {
			ns := strings.ToLower(strings.TrimSpace(inst.Identity.Namespace))
			if ns == "" {
				ns = store.StandaloneNamespace
			}
			if !targetNS[ns] {
				continue
			}
			reg := s.tabRegistryForWorkspace(inst.Identity, inst.CDP, inst.Manager, inst.UIMode())
			reg.SyncSingleTabPolicy(ctx)
		}
		return
	}

	s.wsTabsMu.Lock()
	regs := make([]*tabRegistry, 0, len(s.wsTabs))
	for _, reg := range s.wsTabs {
		regs = append(regs, reg)
	}
	s.wsTabsMu.Unlock()

	synced := false
	for _, reg := range regs {
		ns := strings.ToLower(strings.TrimSpace(reg.namespace))
		if ns == "" {
			ns = store.StandaloneNamespace
		}
		if !targetNS[ns] {
			continue
		}
		reg.SyncSingleTabPolicy(ctx)
		synced = true
	}
	if !synced && targetNS[store.StandaloneNamespace] && s.tabs != nil {
		s.tabs.SyncSingleTabPolicy(ctx)
	}
}

func (s *Server) applyRuntimeSettingsInternal(rt store.RuntimeSettings, isStartup bool) {
	idle := time.Duration(rt.IdleTimeoutMin) * time.Minute
	grace := time.Duration(rt.DisconnectGraceSec) * time.Second
	if s.mgr != nil {
		s.mgr.UpdateRuntimeConfig(idle, grace, rt.KeepAliveMaxMin)
	}
	if s.cdp != nil {
		if setter, ok := s.cdp.(interface{ SetAllowPrivate(bool) }); ok {
			setter.SetAllowPrivate(rt.AllowPrivateURLs)
		}
	}
	if s.pool != nil {
		s.pool.UpdateRuntimeSettings(rt)
	}

	limit := rt.ProbeMaxConcurrency
	if limit <= 0 {
		limit = config.DefaultProbeMaxConcurrency
	}
	s.probeMu.Lock()
	s.probeLimit = limit
	s.probeMu.Unlock()

	if isStartup {
		s.policyActive.Store(s.syncStartupChromePolicies(rt))
	} else {
		s.policyActive.Store(s.syncGlobalChromePolicies(rt))
	}
}

func (s *Server) applyRuntimeSettings(rt store.RuntimeSettings) {
	s.applyRuntimeSettingsInternal(rt, false)
}

func (s *Server) chromePolicyActive() bool {
	return s.policyActive.Load()
}

func (s *Server) allowPrivateURLs() bool {
	return s.store.GetSettings().AllowPrivateURLs
}

func (s *Server) keepAliveMaxMin() int {
	return s.store.GetSettings().KeepAliveMaxMin
}

func (s *Server) allowedProbeProxies() []string {
	return s.store.GetSettings().AllowedProbeProxies
}

func (s *Server) tryAcquireProbe() (int, bool) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if s.probeActive >= s.probeLimit {
		return s.probeLimit, false
	}
	s.probeActive++
	return s.probeLimit, true
}

func (s *Server) releaseProbe() {
	s.probeMu.Lock()
	if s.probeActive > 0 {
		s.probeActive--
	}
	s.probeMu.Unlock()
}

// NewHTTPServer builds a production-safe *http.Server without a short WriteTimeout so SSE and streams stay alive.
func NewHTTPServer(cfg *config.Config, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 * 1024,
	}
}

// ServeHTTP sets global anti-clickjacking & security headers (or controlled embed headers) before dispatching.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	nextReq, ok := s.prepareEmbedAndFrameHeaders(w, r)
	if !ok {
		return
	}
	r = nextReq

	// Handle /@<targetUrl> directly before http.ServeMux so ServeMux never 301-collapses scheme slashes.
	if strings.HasPrefix(r.URL.Path, "/@") {
		s.handleShellPage(w, r)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	// Public read-only brand asset endpoint (SSOT)
	s.mux.HandleFunc(web.BrandLogoPath, web.ServeBrandLogo)

	// Management plane (/admin & /admin/api/*)
	s.registerAdminRoutes()

	// Immersive same-origin shell endpoints (/_s/* & /shell/api/tabs/*)
	s.registerShellRoutes()

	// Control & Open-API plane endpoints (Scoped Bearer API Key)
	s.mux.HandleFunc("/api/v1/whoami", s.withAPIAuth(http.MethodGet, s.handleAPIWhoAmI))
	s.mux.HandleFunc("/api/v1/health", s.withAPIAuth(http.MethodGet, s.handleAPIHealth, store.ScopeBrowserRead))
	s.mux.HandleFunc("/api/v1/status", s.withAPIAuth(http.MethodGet, s.handleAPIStatus, store.ScopeBrowserRead))
	s.mux.HandleFunc("/api/v1/tabs", s.withAPIAuth(http.MethodGet, s.handleAPITabs, store.ScopeBrowserRead))

	s.mux.HandleFunc("/api/v1/tickets", s.withAPIAuth(http.MethodPost, s.handleAPITickets, store.ScopeBrowserLaunch))
	s.mux.HandleFunc("/api/v1/open", s.withAPIAuth(http.MethodPost, s.handleAPIOpen, store.ScopeBrowserLaunch))
	s.mux.HandleFunc("/api/v1/sessions/revoke", s.withAPIAuthAnyScope(http.MethodPost, s.handleAPISessionsRevoke, store.ScopeBrowserLaunch, store.ScopeBrowserControl))

	s.mux.HandleFunc("/api/v1/wake", s.withAPIAuth(http.MethodPost, s.handleAPIWake, store.ScopeBrowserControl))
	s.mux.HandleFunc("/api/v1/sleep", s.withAPIAuth(http.MethodPost, s.handleAPISleep, store.ScopeBrowserControl))
	s.mux.HandleFunc("/api/v1/keepalive", s.withAPIAuth(http.MethodPost, s.handleAPIKeepAlive, store.ScopeBrowserControl))
	s.mux.HandleFunc("/api/v1/workspaces/proxy", s.withAPIAuthMethods([]string{http.MethodPut, http.MethodDelete}, s.handleAPIWorkspacesProxy, store.ScopeBrowserControl))
	s.mux.HandleFunc("/api/v1/workspaces/telemetry", s.withAPIAuth(http.MethodGet, s.handleAPIWorkspacesTelemetry, store.ScopeBrowserRead))
	s.mux.HandleFunc("/api/v1/workspaces/telemetry/clear", s.withAPIAuth(http.MethodPost, s.handleAPIWorkspacesTelemetryClear, store.ScopeBrowserControl))
	s.mux.HandleFunc("/api/v1/workspaces/reload", s.withAPIAuth(http.MethodPost, s.handleAPIWorkspacesReload, store.ScopeBrowserControl))
	s.mux.HandleFunc("/api/v1/workspaces/reset", s.withAPIAuth(http.MethodPost, s.handleAPIWorkspacesReset, store.ScopeBrowserControl))

	s.mux.HandleFunc("/api/v1/probe", s.withAPIAuth(http.MethodPost, s.handleAPIProbe, store.ScopeBrowserProbe))

	// Independent-origin browser endpoints
	s.mux.HandleFunc("/launch", s.handleLaunch)
	s.mux.HandleFunc("/waking", s.handleWakingPage)
	s.mux.HandleFunc("/waking/events", s.handleWakingEvents)
	s.mux.HandleFunc("/waking/retry", s.handleWakingRetry)
	s.mux.HandleFunc("/error", s.handleErrorPage)
	s.mux.HandleFunc("/login", s.handleLogin)
	s.mux.HandleFunc("/logout", s.handleLogout)

	// Catch-all reverse proxy to upstream browser stream
	s.mux.HandleFunc("/", s.handleProxy)
}

func (s *Server) withAPIAuth(method string, next http.HandlerFunc, requiredScopes ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != method {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		ip := auth.ClientIP(r, s.cfg.TrustProxy)

		token, ok := auth.ExtractBearerToken(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}

		vk, err := s.store.VerifyBearerKey(token, ip, requiredScopes...)
		if err != nil {
			var scopeErr *store.InsufficientScopeError
			if errors.As(err, &scopeErr) {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error":         "insufficient_scope",
					"requiredScope": scopeErr.RequiredScope,
					"message":       fmt.Sprintf("API key lacks required scope %q", scopeErr.RequiredScope),
				})
				return
			}
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}

		ctx := context.WithValue(r.Context(), ctxKeyVerifiedCaller{}, vk)
		next(w, r.WithContext(ctx))
	}
}

// withAPIAuthAnyScope authenticates the Bearer API key and grants access if at least one of anyScopes is present.
func (s *Server) withAPIAuthAnyScope(method string, next http.HandlerFunc, anyScopes ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != method {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
			return
		}
		ip := auth.ClientIP(r, s.cfg.TrustProxy)

		token, ok := auth.ExtractBearerToken(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}

		vk, err := s.store.VerifyBearerKey(token, ip)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}

		if len(anyScopes) > 0 {
			matched := false
			for _, sc := range anyScopes {
				if hasVerifiedScope(vk, sc) {
					matched = true
					break
				}
			}
			if !matched {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error":         "insufficient_scope",
					"requiredScope": strings.Join(anyScopes, "|"),
					"message":       fmt.Sprintf("API key requires one of scopes: %s", strings.Join(anyScopes, ", ")),
				})
				return
			}
		}

		ctx := context.WithValue(r.Context(), ctxKeyVerifiedCaller{}, vk)
		next(w, r.WithContext(ctx))
	}
}

func verifiedCallerFromCtx(ctx context.Context) *store.VerifiedKey {
	if v, ok := ctx.Value(ctxKeyVerifiedCaller{}).(*store.VerifiedKey); ok {
		return v
	}
	return nil
}

func callerActorName(vk *store.VerifiedKey, fallback string) string {
	if vk != nil && vk.Name != "" {
		return vk.Name
	}
	if fallback != "" {
		return fallback
	}
	return "API Key"
}

func hasVerifiedScope(vk *store.VerifiedKey, want string) bool {
	if vk == nil {
		return false
	}
	for _, sc := range vk.Scopes {
		if sc == want {
			return true
		}
	}
	return false
}

func (s *Server) resolveCallerWorkspace(vk *store.VerifiedKey, rawUserID, rawOperatorID string, allowSharedFallback bool) (store.WorkspaceIdentity, error) {
	userID, err := store.ResolveUserID(rawUserID, rawOperatorID, allowSharedFallback)
	if err != nil {
		return store.WorkspaceIdentity{}, err
	}
	return store.DeriveWorkspaceIdentity(vk.EffectiveNamespace(), userID)
}

func (s *Server) primaryStatusForCaller(vk *store.VerifiedKey, rawUserID string) (*workspaceRuntime, lifecycle.StatusSnapshot, error) {
	if s.pool == nil && strings.TrimSpace(rawUserID) == "" {
		return &workspaceRuntime{mgr: s.mgr, cdp: s.cdp, px: s.px, drv: s.drv, tabs: s.tabs}, s.mgr.Status(), nil
	}
	id, err := s.resolveCallerWorkspace(vk, rawUserID, "", true)
	if err != nil {
		return nil, lifecycle.StatusSnapshot{}, err
	}
	if s.pool == nil {
		return &workspaceRuntime{id: id, mgr: s.mgr, cdp: s.cdp, px: s.px, drv: s.drv, tabs: s.tabs}, s.mgr.Status(), nil
	}
	// Status, health and tabs must not create a manager or reset a live UI mode.
	inst, ok := s.pool.Get(id.WorkspaceKey)
	if !ok {
		pol := s.effectivePolicy(id.Namespace)
		return &workspaceRuntime{id: id}, lifecycle.StatusSnapshot{
			State:              lifecycle.StateSleeping,
			IdleTimeoutSec:     int64(pol.IdleTimeoutMin) * 60,
			DisconnectGraceSec: int64(s.store.GetSettings().DisconnectGraceSec),
		}, nil
	}
	s.wsTabsMu.Lock()
	tabs := s.wsTabs[id.WorkspaceKey]
	s.wsTabsMu.Unlock()
	rt := &workspaceRuntime{id: id, uiMode: inst.UIMode(), mgr: inst.Manager, drv: inst.Driver, px: inst.Proxy, cdp: inst.CDP, tabs: tabs}
	return rt, inst.Manager.Status(), nil
}

func workspaceStatePriority(st lifecycle.State) int {
	switch st {
	case lifecycle.StateReady:
		return 3
	case lifecycle.StateWaking:
		return 2
	case lifecycle.StateError:
		return 1
	default:
		return 0
	}
}

// statusSummaryForCaller returns read-only lifecycle status for /api/v1/whoami, /api/v1/health, and /api/v1/status.
// When pool mode is enabled and the caller omits userId (e.g. AnGe-Panel instance health probe), it aggregates the
// highest active workspace state within the caller's own namespace instead of only inspecting the unused <ns>/shared slot.
func (s *Server) statusSummaryForCaller(vk *store.VerifiedKey, rawUserID string) (*workspaceRuntime, lifecycle.StatusSnapshot, error) {
	rt, snap, err := s.primaryStatusForCaller(vk, rawUserID)
	if err != nil || s.pool == nil || strings.TrimSpace(rawUserID) != "" || rt == nil {
		return rt, snap, err
	}

	instances := s.pool.InstancesByNamespace(rt.id.Namespace)
	if len(instances) == 0 {
		return rt, snap, nil
	}

	var (
		bestInst        *lifecycle.WorkspaceInstance
		bestSnap        lifecycle.StatusSnapshot
		bestRank        = -1
		totalActiveWS   int64
		maxLastActiveAt int64
	)
	for _, inst := range instances {
		if inst == nil || inst.Manager == nil {
			continue
		}
		st := inst.Manager.Status()
		totalActiveWS += st.ActiveWS
		if st.LastActiveAt > maxLastActiveAt {
			maxLastActiveAt = st.LastActiveAt
		}
		rank := workspaceStatePriority(st.State)
		better := bestInst == nil ||
			rank > bestRank ||
			(rank == bestRank && st.ActiveWS > bestSnap.ActiveWS) ||
			(rank == bestRank && st.ActiveWS == bestSnap.ActiveWS && st.LastActiveAt > bestSnap.LastActiveAt) ||
			(rank == bestRank && st.ActiveWS == bestSnap.ActiveWS && st.LastActiveAt == bestSnap.LastActiveAt && inst.Identity.WorkspaceKey < bestInst.Identity.WorkspaceKey)
		if better {
			bestInst = inst
			bestSnap = st
			bestRank = rank
		}
	}
	if bestInst == nil {
		return rt, snap, nil
	}
	if bestRank <= 0 && workspaceStatePriority(snap.State) > 0 {
		return rt, snap, nil
	}
	bestSnap.ActiveWS = totalActiveWS
	if maxLastActiveAt > bestSnap.LastActiveAt {
		bestSnap.LastActiveAt = maxLastActiveAt
	}
	s.wsTabsMu.Lock()
	tabs := s.wsTabs[bestInst.Identity.WorkspaceKey]
	s.wsTabsMu.Unlock()
	aggRT := &workspaceRuntime{
		id:     bestInst.Identity,
		uiMode: bestInst.UIMode(),
		mgr:    bestInst.Manager,
		drv:    bestInst.Driver,
		px:     bestInst.Proxy,
		cdp:    bestInst.CDP,
		tabs:   tabs,
	}
	return aggRT, bestSnap, nil
}

func (s *Server) handleAPIWhoAmI(w http.ResponseWriter, r *http.Request) {
	vk := verifiedCallerFromCtx(r.Context())
	_, snap, _ := s.statusSummaryForCaller(vk, r.URL.Query().Get("userId"))
	basePol := s.effectivePolicy(store.StandaloneNamespace)
	defMode := s.effectiveDefaultUIMode()
	mediaPolicy := basePol.NewTabMediaPolicy
	singleTabMode := basePol.SingleTabMode
	if vk != nil {
		pol := s.effectivePolicy(vk.EffectiveNamespace())
		defMode = pol.DefaultUIMode
		mediaPolicy = pol.NewTabMediaPolicy
		singleTabMode = pol.SingleTabMode
	}
	resp := map[string]any{
		"ok":                true,
		"brandName":         web.BrandName,
		"logoPath":          web.BrandLogoPath,
		"logoData":          web.BrandLogoDataURI(),
		"version":           Version,
		"driver":            s.driverName(),
		"poolEnabled":       s.pool != nil,
		"defaultUiMode":     defMode,
		"newTabMediaPolicy": mediaPolicy,
		"singleTabMode":     singleTabMode,
		"state":             snap.State,
		"idleTimeoutSec":    snap.IdleTimeoutSec,
		"scopes":            []string{},
		"capabilities":      append([]string(nil), GatewayCapabilities...),
	}
	if vk != nil {
		resp["keyId"] = vk.ID
		resp["keyName"] = vk.Name
		resp["caller"] = vk.Caller
		resp["namespace"] = vk.Namespace
		resp["effectiveNamespace"] = vk.EffectiveNamespace()
		resp["isEnv"] = vk.IsEnv
		if len(vk.Scopes) > 0 {
			resp["scopes"] = vk.Scopes
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAPIHealth(w http.ResponseWriter, r *http.Request) {
	vk := verifiedCallerFromCtx(r.Context())
	rt, snap, _ := s.statusSummaryForCaller(vk, r.URL.Query().Get("userId"))
	targetName := s.cfg.TargetContainer
	if rt != nil && rt.id.ContainerName != "" {
		targetName = rt.id.ContainerName
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"brandName":       web.BrandName,
		"logoPath":        web.BrandLogoPath,
		"logoData":        web.BrandLogoDataURI(),
		"version":         Version,
		"driver":          s.driverName(),
		"poolEnabled":     s.pool != nil,
		"targetContainer": targetName,
		"state":           snap.State,
		"capabilities":    append([]string(nil), GatewayCapabilities...),
	})
}

func (s *Server) handleAPIStatus(w http.ResponseWriter, r *http.Request) {
	vk := verifiedCallerFromCtx(r.Context())
	_, snap, err := s.statusSummaryForCaller(vk, r.URL.Query().Get("userId"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_user_id", "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleAPITickets(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TargetURL        string `json:"targetUrl"`
		URL              string `json:"url"`
		UserID           string `json:"userId"`
		UserName         string `json:"userName"`
		UserDisplayName  string `json:"userDisplayName"`
		UserLabel        string `json:"userLabel"`
		OperatorID       string `json:"operatorId"`
		Caller           string `json:"caller"`
		UIMode           string `json:"uiMode"`
		Profile          string `json:"profile"`
		Lang             string `json:"lang"`
		Theme            string `json:"theme"`
		WakeNow          *bool  `json:"wakeNow"`
		KeepAliveMin     int    `json:"keepAliveMin"`
		KeepAliveMinutes int    `json:"keepAliveMinutes"`
	}
	if err := decodeJSONBody(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}

	vk := verifiedCallerFromCtx(r.Context())
	wsID, err := s.resolveCallerWorkspace(vk, body.UserID, body.OperatorID, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_user_id", "message": err.Error()})
		return
	}

	pol := s.effectivePolicy(wsID.Namespace)
	uiMode, err := s.resolveCallerUIMode(wsID.Namespace, body.UIMode)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_ui_mode", "message": err.Error()})
		return
	}

	rawTarget := strings.TrimSpace(body.TargetURL)
	if rawTarget == "" {
		rawTarget = strings.TrimSpace(body.URL)
	}
	keepMin := body.KeepAliveMin
	if keepMin == 0 && body.KeepAliveMinutes != 0 {
		keepMin = body.KeepAliveMinutes
	}

	var cleanURL string
	if rawTarget != "" {
		cleanURL, err = cdp.ValidateTargetURL(rawTarget, pol.AllowPrivateURLs)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_target_url", "message": err.Error()})
			return
		}
	}

	maxKeep := pol.KeepAliveMaxMin
	if keepMin < 0 || keepMin > maxKeep {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "invalid_keepalive",
			"message": fmt.Sprintf("keepAliveMin must be between 0 and %d", maxKeep),
		})
		return
	}

	cleanUserName := store.SanitizeWorkspaceDisplayLabel(body.UserName)
	if cleanUserName == "" {
		cleanUserName = store.SanitizeWorkspaceDisplayLabel(body.UserDisplayName)
	}
	if cleanUserName == "" {
		cleanUserName = store.SanitizeWorkspaceDisplayLabel(body.UserLabel)
	}
	var sourceName string
	if vk != nil {
		sourceName = store.SanitizeWorkspaceDisplayLabel(vk.Name)
		if sourceName == "" {
			sourceName = store.SanitizeWorkspaceDisplayLabel(vk.Caller)
		}
	}

	_ = s.syncNamespaceChromePolicy(wsID.Namespace)
	if _, err := s.store.EnsureWorkspaceWithMeta(wsID, uiMode, sourceName, cleanUserName); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "workspace_save_failed"})
		return
	}
	rt, err := s.resolveWorkspaceRuntime(wsID, uiMode)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "workspace_init_failed", "message": err.Error()})
		return
	}

	if keepMin > 0 {
		if _, err := rt.mgr.SetKeepAlive(keepMin); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_keepalive", "message": err.Error()})
			return
		}
	}

	wakeNow := true
	if body.WakeNow != nil {
		wakeNow = *body.WakeNow
	}

	operator := strings.TrimSpace(body.UserID)
	if operator == "" {
		operator = strings.TrimSpace(body.OperatorID)
	}
	if operator == "" {
		operator = strings.TrimSpace(body.Caller)
	}
	if operator == "" && vk != nil {
		operator = vk.Caller
	}

	reqID := lifecycle.NewReqID()
	curState := rt.mgr.State()
	if wakeNow {
		wakeTarget := cleanURL
		if uiMode == store.UIModeImmersive && s.immersiveEnabledFor(rt.tabs) {
			if store.NormalizeImmersiveMethod(pol.ImmersiveMethod) == store.ImmersiveMethodApp {
				// In app-window mode, never pre-navigate Chrome's initial regular 87px window on cold/warm wake;
				// let /@<targetUrl> open a standalone 0px --app window via CreateAppWindowTab.
				wakeTarget = ""
			} else if curState == lifecycle.StateReady {
				// When already READY in immersive mode with matching container mode, let /@<url> shell bind tab directly.
				if s.pool == nil {
					wakeTarget = ""
				} else if inst, ok := s.pool.Get(wsID.WorkspaceKey); ok && inst.UIMode() == store.UIModeImmersive && !s.pool.ContainerNeedsImmersiveRecreate(r.Context(), inst) {
					wakeTarget = ""
				}
			}
		}
		var wakeErr error
		rt, reqID, curState, wakeErr = s.triggerWorkspaceWake(r.Context(), wsID, uiMode, reqID, wakeTarget)
		if wakeErr != nil {
			var capErr *lifecycle.CapacityReachedError
			if errors.As(wakeErr, &capErr) {
				writeCapacityError(w, capErr)
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "wake_failed", "message": wakeErr.Error()})
			return
		}
		if keepMin > 0 {
			_, _ = rt.mgr.SetKeepAlive(keepMin)
		}
	}

	cleanLang := sanitizeShellLang(body.Lang)
	cleanTheme := auth.NormalizeTheme(body.Theme)
	tk, err := s.tickets.IssueTicket(auth.TicketOptions{
		IssuerKeyID:   vk.ID,
		TargetURL:     cleanURL,
		OperatorID:    operator,
		WorkspaceKey:  wsID.WorkspaceKey,
		Namespace:     wsID.Namespace,
		UserID:        wsID.UserID,
		UIMode:        uiMode,
		Profile:       normalizeSessionProfile(body.Profile),
		ReqID:         reqID,
		Lang:          cleanLang,
		Theme:         cleanTheme,
		KeepAliveMin:  keepMin,
		WakeTriggered: wakeNow,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "ticket_issue_failed"})
		return
	}

	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	detail := fmt.Sprintf("签发 30s 启动票据 [%s · %s]", wsID.WorkspaceKey, uiMode)
	if cleanURL != "" {
		detail = fmt.Sprintf("签发 30s 启动票据 [%s · %s] 并打开 %s", wsID.WorkspaceKey, uiMode, sanitizeAuditURL(cleanURL))
	}
	s.store.RecordAudit("TICKET_LAUNCH", store.AuditCategoryControl, callerActorName(vk, operator), ip, detail, false)

	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":        tk.Token,
		"expiresIn":     int(auth.DefaultTicketTTL.Seconds()),
		"state":         curState,
		"launchPath":    "/launch?ticket=" + url.QueryEscape(tk.Token),
		"workspaceKey":  wsID.WorkspaceKey,
		"uiMode":        uiMode,
		"singleTabMode": pol.SingleTabMode,
	})
}

func (s *Server) handleAPISessionsRevoke(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID     string `json:"userId"`
		OperatorID string `json:"operatorId"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}

	vk := verifiedCallerFromCtx(r.Context())
	// Strictly scope session revocation within the authenticated API key's namespace (App A cannot revoke App B!).
	wsID, err := s.resolveCallerWorkspace(vk, body.UserID, body.OperatorID, false)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_user_id", "message": err.Error()})
		return
	}

	if _, err := s.store.RevokeWorkspaceSessions(wsID); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "revoke_failed", "message": err.Error()})
		return
	}
	closedWS := s.closeWorkspaceWebSockets(wsID.WorkspaceKey)

	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	s.store.RecordAudit(
		"session.revoke",
		store.AuditCategoryAuth,
		callerActorName(vk, ""),
		ip,
		fmt.Sprintf("吊销工作区会话 %s (断开活跃连接 %d 个，保留持久化登录态)", wsID.WorkspaceKey, closedWS),
		true,
	)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"workspaceKey": wsID.WorkspaceKey,
		"closedWs":     closedWS,
	})
}

func (s *Server) handleAPIWake(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID     string `json:"userId"`
		OperatorID string `json:"operatorId"`
		UIMode     string `json:"uiMode"`
	}
	if err := decodeOptionalControlBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}

	vk := verifiedCallerFromCtx(r.Context())
	if s.pool == nil && strings.TrimSpace(body.UserID) == "" && strings.TrimSpace(body.OperatorID) == "" {
		_, st := s.mgr.TriggerWake("", "")
		ip := auth.ClientIP(r, s.cfg.TrustProxy)
		s.store.RecordAudit("BROWSER_WAKE", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 唤醒云浏览器容器", false)
		writeJSON(w, http.StatusOK, map[string]any{"state": st})
		return
	}

	wsID, err := s.resolveCallerWorkspace(vk, body.UserID, body.OperatorID, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_user_id", "message": err.Error()})
		return
	}
	uiMode, err := s.resolveCallerUIMode(wsID.Namespace, body.UIMode)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_ui_mode", "message": err.Error()})
		return
	}
	_ = s.syncNamespaceChromePolicy(wsID.Namespace)
	_, _, st, wakeErr := s.triggerWorkspaceWake(r.Context(), wsID, uiMode, "", "")
	if wakeErr != nil {
		var capErr *lifecycle.CapacityReachedError
		if errors.As(wakeErr, &capErr) {
			writeCapacityError(w, capErr)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "wake_failed", "message": wakeErr.Error()})
		return
	}
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	s.store.RecordAudit("BROWSER_WAKE", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 唤醒云浏览器容器 "+wsID.WorkspaceKey, false)
	writeJSON(w, http.StatusOK, map[string]any{"state": st, "workspaceKey": wsID.WorkspaceKey, "uiMode": uiMode})
}

func (s *Server) handleAPISleep(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID     string `json:"userId"`
		OperatorID string `json:"operatorId"`
	}
	if err := decodeOptionalControlBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}

	vk := verifiedCallerFromCtx(r.Context())
	ip := auth.ClientIP(r, s.cfg.TrustProxy)

	if s.pool == nil && strings.TrimSpace(body.UserID) == "" && strings.TrimSpace(body.OperatorID) == "" {
		st, err := s.mgr.SleepNow(r.Context())
		if err != nil {
			s.store.RecordAudit("BROWSER_SLEEP", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 休眠失败: "+err.Error(), false)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"state": st, "error": err.Error()})
			return
		}
		s.cleanupNamespaceProxyIfIdle(vk.EffectiveNamespace())
		s.store.RecordAudit("BROWSER_SLEEP", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 优雅关闭并休眠容器", false)
		writeJSON(w, http.StatusOK, map[string]any{"state": st})
		return
	}

	wsID, err := s.resolveCallerWorkspace(vk, body.UserID, body.OperatorID, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_user_id", "message": err.Error()})
		return
	}
	rt, err := s.resolveWorkspaceRuntime(wsID, "")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "workspace_init_failed", "message": err.Error()})
		return
	}
	st, err := rt.mgr.SleepNow(r.Context())
	if err != nil {
		s.store.RecordAudit("BROWSER_SLEEP", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 休眠失败: "+err.Error(), false)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"state": st, "error": err.Error()})
		return
	}
	s.cleanupNamespaceProxyIfIdle(wsID.Namespace)
	s.store.RecordAudit("BROWSER_SLEEP", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 优雅关闭并休眠容器 "+wsID.WorkspaceKey, false)
	writeJSON(w, http.StatusOK, map[string]any{"state": st, "workspaceKey": wsID.WorkspaceKey})
}

func (s *Server) handleAPIKeepAlive(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Minutes    int    `json:"minutes"`
		UserID     string `json:"userId"`
		OperatorID string `json:"operatorId"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}
	vk := verifiedCallerFromCtx(r.Context())
	pol := s.effectivePolicy(vk.EffectiveNamespace())
	if body.Minutes < 0 || body.Minutes > pol.KeepAliveMaxMin {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "invalid_keepalive",
			"message": fmt.Sprintf("minutes must be between 0 and %d", pol.KeepAliveMaxMin),
		})
		return
	}
	targetMgr := s.mgr
	if s.pool != nil || strings.TrimSpace(body.UserID) != "" || strings.TrimSpace(body.OperatorID) != "" {
		wsID, err := s.resolveCallerWorkspace(vk, body.UserID, body.OperatorID, true)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_user_id", "message": err.Error()})
			return
		}
		rt, err := s.resolveWorkspaceRuntime(wsID, "")
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "workspace_init_failed", "message": err.Error()})
			return
		}
		targetMgr = rt.mgr
	}

	until, err := targetMgr.SetKeepAlive(body.Minutes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_keepalive", "message": err.Error()})
		return
	}
	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	if s.proxyBridge != nil && body.Minutes > 0 {
		s.proxyBridge.Touch(vk.EffectiveNamespace())
	}
	var unixPtr *int64
	if until != nil {
		ts := until.Unix()
		unixPtr = &ts
		s.store.RecordAudit("BROWSER_KEEPALIVE", store.AuditCategoryControl, callerActorName(vk, ""), ip, fmt.Sprintf("调用 API 设置保活锁 %d 分钟", body.Minutes), false)
	} else {
		s.store.RecordAudit("BROWSER_KEEPALIVE", store.AuditCategoryControl, callerActorName(vk, ""), ip, "调用 API 解除保活锁", false)
	}
	writeJSON(w, http.StatusOK, map[string]any{"keepAliveUntil": unixPtr})
}

func (s *Server) handleAPITabs(w http.ResponseWriter, r *http.Request) {
	vk := verifiedCallerFromCtx(r.Context())
	rt, snap, err := s.primaryStatusForCaller(vk, r.URL.Query().Get("userId"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_user_id", "message": err.Error()})
		return
	}
	if snap.State != lifecycle.StateReady {
		writeJSON(w, http.StatusOK, map[string]any{
			"state": snap.State,
			"tabs":  []cdp.TabInfo{},
		})
		return
	}

	listCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	tabs, err := rt.cdp.ListTabs(listCtx)
	if err != nil {
		cur := rt.mgr.State()
		if cur != lifecycle.StateReady {
			writeJSON(w, http.StatusOK, map[string]any{
				"state": cur,
				"tabs":  []cdp.TabInfo{},
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "cdp_list_failed",
			"state":   cur,
			"message": err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"state": lifecycle.StateReady,
		"tabs":  tabs,
	})
}

func (s *Server) handleAPIOpen(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL        string `json:"url"`
		UserID     string `json:"userId"`
		OperatorID string `json:"operatorId"`
		UIMode     string `json:"uiMode"`
		WakeNow    *bool  `json:"wakeNow"`
		InPlace    bool   `json:"inPlace"`
		Async      bool   `json:"async"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}

	vk := verifiedCallerFromCtx(r.Context())
	wsID, err := s.resolveCallerWorkspace(vk, body.UserID, body.OperatorID, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_user_id", "message": err.Error()})
		return
	}
	pol := s.effectivePolicy(wsID.Namespace)
	uiMode, err := s.resolveCallerUIMode(wsID.Namespace, body.UIMode)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_ui_mode", "message": err.Error()})
		return
	}

	cleanURL, err := cdp.ValidateTargetURL(body.URL, pol.AllowPrivateURLs)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_target_url", "message": err.Error()})
		return
	}

	wakeNow := true
	if body.WakeNow != nil {
		wakeNow = *body.WakeNow
	}

	_ = s.syncNamespaceChromePolicy(wsID.Namespace)
	if _, err := s.store.EnsureWorkspace(wsID, uiMode); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "workspace_save_failed"})
		return
	}
	rt, err := s.resolveWorkspaceRuntime(wsID, uiMode)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "workspace_init_failed", "message": err.Error()})
		return
	}

	if !wakeNow && rt.mgr.State() != lifecycle.StateReady {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":            false,
			"state":         rt.mgr.State(),
			"workspaceKey":  wsID.WorkspaceKey,
			"uiMode":        uiMode,
			"singleTabMode": pol.SingleTabMode,
			"error":         "browser_not_ready",
			"message":       "browser container is not ready and wakeNow is false",
		})
		return
	}

	openCtx, cancel := context.WithTimeout(r.Context(), s.cfg.WakingTimeout+15*time.Second)
	defer cancel()

	effectiveInPlace := body.InPlace || pol.SingleTabMode
	if effectiveInPlace || body.Async {
		rt, err = s.ensureWorkspaceAwake(openCtx, wsID, uiMode, "", "")
		if err == nil {
			if rt == nil || rt.cdp == nil {
				err = errors.New("workspace cdp client unavailable")
			} else if pol.SingleTabMode {
				err = s.navigateWorkspaceInPlace(openCtx, rt, cleanURL, body.Async)
			} else {
				var releaseTask func()
				if rt.mgr != nil {
					releaseTask = rt.mgr.BeginTask()
				}
				if ts, ok := rt.cdp.(cdp.WorkspaceTroubleshooter); ok {
					tCtx, tCancel := context.WithTimeout(openCtx, cdp.DefaultAsyncCommitWait)
					_ = ts.Telemetry().EnsureStarted(tCtx)
					tCancel()
				}
				if rt.tabs != nil {
					rt.tabs.MarkPendingWakeURL(cleanURL, defaultPendingOpenTTL)
				}
				if optNav, ok := rt.cdp.(cdp.OptionsNavigator); ok {
					err = optNav.NavigateWithOptions(openCtx, cleanURL, cdp.OpenOptions{
						InPlace:    effectiveInPlace,
						Async:      body.Async,
						CommitWait: cdp.DefaultAsyncCommitWait,
					})
				} else {
					err = rt.cdp.Navigate(openCtx, cleanURL)
				}
				if err != nil && rt.tabs != nil {
					rt.tabs.ClearPendingWakeURL(cleanURL)
				}
				if releaseTask != nil {
					releaseTask()
				}
			}
		}
	} else {
		rt, err = s.ensureWorkspaceAwake(openCtx, wsID, uiMode, "", cleanURL)
	}
	if err != nil {
		var capErr *lifecycle.CapacityReachedError
		if errors.As(err, &capErr) {
			writeCapacityError(w, capErr)
			return
		}
		curSt := lifecycle.StateError
		if rt != nil && rt.mgr != nil {
			curSt = rt.mgr.State()
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":           false,
			"state":        curSt,
			"workspaceKey": wsID.WorkspaceKey,
			"uiMode":       uiMode,
			"error":        "open_failed",
			"message":      err.Error(),
		})
		return
	}

	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	s.store.RecordAudit("BROWSER_OPEN", store.AuditCategoryControl, callerActorName(vk, ""), ip, fmt.Sprintf("调用 API 打开网址 [%s] %s", wsID.WorkspaceKey, sanitizeAuditURL(cleanURL)), false)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"state":         rt.mgr.State(),
		"url":           cleanURL,
		"workspaceKey":  wsID.WorkspaceKey,
		"uiMode":        uiMode,
		"singleTabMode": pol.SingleTabMode,
	})
}

func (s *Server) handleAPIProbe(w http.ResponseWriter, r *http.Request) {
	var body probeRequestPayload
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json", "message": err.Error()})
		return
	}

	vk := verifiedCallerFromCtx(r.Context())
	// Cross-scope enforcement: keepTab=true creates a persistent tab and issues a desktop launchPath ticket, so browser:launch is also required!
	if body.KeepTab && !hasVerifiedScope(vk, store.ScopeBrowserLaunch) {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error":         "insufficient_scope",
			"requiredScope": store.ScopeBrowserLaunch,
			"message":       "keepTab=true requires both browser:probe and browser:launch scopes",
		})
		return
	}

	wsID, err := s.resolveCallerWorkspace(vk, body.UserID, body.OperatorID, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_user_id", "message": err.Error()})
		return
	}

	ip := auth.ClientIP(r, s.cfg.TrustProxy)
	s.executeProbeRequest(w, r, wsID, body, callerActorName(vk, body.Caller), ip)
}

func (s *Server) executeProbeRequest(w http.ResponseWriter, r *http.Request, wsID store.WorkspaceIdentity, body probeRequestPayload, actor, ip string) {
	pol := s.effectivePolicy(wsID.Namespace)
	cleanURL, err := cdp.ValidateTargetURL(body.URL, pol.AllowPrivateURLs)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_target_url", "message": err.Error()})
		return
	}

	waitMs := DefaultProbeWaitMs
	if body.WaitMs != nil {
		waitMs = *body.WaitMs
	}
	if waitMs < MinProbeWaitMs || waitMs > MaxProbeWaitMs {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "invalid_wait_ms",
			"message": fmt.Sprintf("waitMs must be between %d and %d", MinProbeWaitMs, MaxProbeWaitMs),
		})
		return
	}

	timeoutMs := DefaultProbeTimeoutMs
	if body.TimeoutMs != nil {
		timeoutMs = *body.TimeoutMs
	}
	if timeoutMs < MinProbeTimeoutMs || timeoutMs > MaxProbeTimeoutMs {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "invalid_timeout_ms",
			"message": fmt.Sprintf("timeoutMs must be between %d and %d", MinProbeTimeoutMs, MaxProbeTimeoutMs),
		})
		return
	}

	var cleanProxy string
	if strings.TrimSpace(body.ProxyServer) != "" {
		if body.KeepTab {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_probe_options",
				"message": "keepTab cannot be combined with proxyServer",
			})
			return
		}
		cleanProxy, err = cdp.ValidateProbeProxyServer(body.ProxyServer, nil)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_proxy_server",
				"message": err.Error(),
			})
			return
		}
	}

	if limit, ok := s.tryAcquireProbe(); !ok {
		w.Header().Set("Retry-After", "3")
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":   "probe_concurrency_exceeded",
			"message": fmt.Sprintf("maximum concurrent probes (%d) reached, please retry shortly", limit),
		})
		return
	}
	defer s.releaseProbe()

	uiMode := pol.DefaultUIMode
	if pol.AllowClientUIModeOverride {
		if rec, ok := s.store.GetWorkspace(wsID.WorkspaceKey); ok && rec.UIMode != "" {
			uiMode = rec.UIMode
		}
	}
	_ = s.syncNamespaceChromePolicy(wsID.Namespace)

	// Hold the workspace before waking to close the gap between READY and Probe.
	taskMgr := s.mgr
	if s.pool != nil {
		inst, err := s.pool.GetOrCreate(wsID, "")
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "workspace_init_failed", "message": err.Error()})
			return
		}
		taskMgr = inst.Manager
	}
	release := taskMgr.BeginTask()
	defer release()

	wakeCtx, wakeCancel := context.WithTimeout(r.Context(), s.cfg.WakingTimeout+10*time.Second)
	rt, err := s.ensureWorkspaceAwake(wakeCtx, wsID, uiMode, "", "")
	wakeCancel()
	if err != nil {
		var capErr *lifecycle.CapacityReachedError
		if errors.As(err, &capErr) {
			writeCapacityError(w, capErr)
			return
		}
		curSt := lifecycle.StateError
		if rt != nil && rt.mgr != nil {
			curSt = rt.mgr.State()
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "wake_failed",
			"state":   curSt,
			"message": err.Error(),
		})
		return
	}
	rt.mgr.TouchHTTP()

	probeCtx, probeCancel := context.WithTimeout(r.Context(), time.Duration(timeoutMs)*time.Millisecond)
	defer probeCancel()

	var keptTabID string
	res, err := rt.cdp.Probe(probeCtx, cdp.ProbeOptions{
		URL:           cleanURL,
		WaitMs:        waitMs,
		Screenshot:    body.Screenshot,
		ProxyServer:   cleanProxy,
		KeepTab:       body.KeepTab,
		SingleTabMode: pol.SingleTabMode,
		OnKeepTab: func(id string) {
			keptTabID = id
			if rt.tabs != nil && uiMode == store.UIModeImmersive {
				rt.tabs.reserveHandoff(id, time.Now().Add(time.Duration(timeoutMs)*time.Millisecond+auth.DefaultTicketTTL))
			}
		},
	})
	if err != nil {
		if keptTabID != "" && rt.tabs != nil {
			rt.tabs.clearPendingOpen(keptTabID)
		}
		s.store.RecordAudit("PROBE", store.AuditCategoryControl, actor, ip, fmt.Sprintf("诊断失败 %s (%v)", sanitizeAuditURL(cleanURL), err), false)
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":   "probe_failed",
			"message": err.Error(),
		})
		return
	}

	if body.KeepTab && cleanProxy == "" {
		caller := strings.TrimSpace(body.Caller)
		if caller == "" {
			caller = "probe"
		}
		var fallbackURL string
		if keptTabID == "" && uiMode == store.UIModeImmersive {
			// Inspectors without target notifications can still match the requested URL.
			fallbackURL = cleanURL
		}
		var issuer string
		if vk := verifiedCallerFromCtx(r.Context()); vk != nil {
			issuer = vk.ID
		}
		tk, tkErr := s.tickets.IssueTicket(auth.TicketOptions{
			IssuerKeyID:  issuer,
			TabID:        keptTabID,
			TargetURL:    fallbackURL,
			OperatorID:   caller,
			WorkspaceKey: wsID.WorkspaceKey,
			Namespace:    wsID.Namespace,
			UserID:       wsID.UserID,
			UIMode:       uiMode,
			ReqID:        lifecycle.NewReqID(),
		})
		if tkErr != nil {
			if keptTabID != "" && rt.tabs != nil {
				rt.tabs.clearPendingOpen(keptTabID)
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "ticket_issue_failed"})
			return
		}
		if rt.tabs != nil && uiMode == store.UIModeImmersive {
			rt.tabs.reserveHandoff(keptTabID, tk.ExpiresAt)
		}
		res.LaunchPath = "/launch?ticket=" + url.QueryEscape(tk.Token)
	}

	s.store.RecordAudit(
		"PROBE",
		store.AuditCategoryControl,
		actor,
		ip,
		fmt.Sprintf("诊断 %s -> HTTP %d (%d ms)", sanitizeAuditURL(cleanURL), res.Status, res.ElapsedMs),
		false,
	)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleLaunch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawTicket := r.URL.Query().Get("ticket")
	tk, ok := s.tickets.Consume(rawTicket)
	if !ok {
		s.redirectBrowser(w, r, "/error?code=ticket_invalid", http.StatusFound)
		return
	}

	var wsID store.WorkspaceIdentity
	if tk.Namespace == store.StandaloneNamespace || tk.WorkspaceKey == store.StandaloneWorkspaceKey {
		wsID = store.StandaloneWorkspace()
	} else if tk.Namespace != "" && tk.UserID != "" {
		wsID, _ = store.DeriveWorkspaceIdentity(tk.Namespace, tk.UserID)
	} else if s.pool != nil {
		wsID = store.StandaloneWorkspace()
	}
	if (tk.WorkspaceKey != "" && tk.WorkspaceKey != wsID.WorkspaceKey) ||
		(tk.IssuerKeyID != "" && !s.store.ActiveIssuer(tk.IssuerKeyID, wsID.Namespace)) ||
		s.store.IsWorkspaceSessionRevoked(wsID.WorkspaceKey, tk.IssuedAt, tk.IssuedAtNano) {
		s.redirectBrowser(w, r, "/error?code=ticket_invalid", http.StatusFound)
		return
	}
	pol := s.effectivePolicy(wsID.Namespace)
	crossSiteEmbed := s.applyNamespaceFrameAncestorsHeader(w, wsID.Namespace)

	targetURL := tk.TargetURL
	var extraQueryURL bool
	if targetURL == "" && tk.TabID == "" {
		if qURL := strings.TrimSpace(r.URL.Query().Get("url")); qURL != "" {
			clean, err := cdp.ValidateTargetURL(qURL, pol.AllowPrivateURLs)
			if err != nil {
				s.redirectBrowser(w, r, "/error?code=invalid_url", http.StatusFound)
				return
			}
			targetURL = clean
			extraQueryURL = true
		}
	}

	uiMode, _ := store.NormalizeUIMode(tk.UIMode, pol.DefaultUIMode)

	// Overwrite session cookie seamlessly so account switching on the same browser immediately enters the new user's workspace.
	if _, err := s.sess.IssueWorkspaceCookie(w, r, auth.SessionOptions{
		IssuerKeyID:      tk.IssuerKeyID,
		AuthorizedAtNano: tk.IssuedAtNano,
		OperatorID:       tk.OperatorID,
		WorkspaceKey:     wsID.WorkspaceKey,
		Namespace:        wsID.Namespace,
		UserID:           wsID.UserID,
		UIMode:           uiMode,
		Profile:          normalizeSessionProfile(tk.Profile),
		CrossSiteEmbed:   crossSiteEmbed,
	}); err != nil {
		s.redirectBrowser(w, r, "/error?code=session_required", http.StatusFound)
		return
	}
	cleanLaunchLang := sanitizeShellLang(tk.Lang)
	if cleanLaunchLang != "" {
		s.setShellLangCookieWithEmbed(w, r, cleanLaunchLang, crossSiteEmbed)
	}
	if cleanTheme := auth.NormalizeTheme(tk.Theme); cleanTheme != "" {
		s.setShellThemeCookieWithEmbed(w, r, cleanTheme, crossSiteEmbed)
	}

	rt, err := s.resolveWorkspaceRuntime(wsID, uiMode)
	if err != nil {
		s.redirectBrowser(w, r, "/error?code=session_required", http.StatusFound)
		return
	}
	if cleanLaunchLang != "" {
		s.syncWorkspaceInitialLanguage(rt, cleanLaunchLang)
	}

	reqID := tk.ReqID
	if uiMode == store.UIModeImmersive && s.immersiveEnabledFor(rt.tabs) {
		shellNext := buildShellRedirectURL(targetURL, tk.TabID)
		if tk.WakeTriggered && !extraQueryURL {
			snap, _, unsub := rt.mgr.SubscribeWake(reqID)
			unsub()
			if snap.Stage == lifecycle.StageReady && rt.mgr.State() == lifecycle.StateReady {
				s.redirectBrowser(w, r, shellNext, http.StatusFound)
				return
			}
			s.redirectBrowser(w, r, "/waking?req="+url.QueryEscape(reqID)+"&next="+url.QueryEscape(shellNext), http.StatusFound)
			return
		}
		if rt.mgr.State() == lifecycle.StateReady {
			s.redirectBrowser(w, r, shellNext, http.StatusFound)
			return
		}
		_, reqID, _, wakeErr := s.triggerWorkspaceWake(r.Context(), wsID, uiMode, reqID, "")
		if wakeErr != nil {
			var capErr *lifecycle.CapacityReachedError
			if errors.As(wakeErr, &capErr) {
				s.redirectBrowser(w, r, "/error?code=capacity_reached", http.StatusFound)
				return
			}
		}
		s.redirectBrowser(w, r, "/waking?req="+url.QueryEscape(reqID)+"&next="+url.QueryEscape(shellNext), http.StatusFound)
		return
	}

	// Standard full-browser mode (uiMode == "standard"): redirect to "/" after waking & optional CDP navigation.
	if tk.WakeTriggered && !extraQueryURL {
		snap, _, unsub := rt.mgr.SubscribeWake(reqID)
		unsub()
		if snap.Stage == lifecycle.StageReady && rt.mgr.State() == lifecycle.StateReady {
			s.redirectBrowser(w, r, "/", http.StatusFound)
			return
		}
		s.redirectBrowser(w, r, "/waking?req="+url.QueryEscape(reqID), http.StatusFound)
		return
	}

	if rt.mgr.State() == lifecycle.StateReady {
		if targetURL == "" {
			s.redirectBrowser(w, r, "/", http.StatusFound)
			return
		}
		if _, err := s.ensureWorkspaceAwake(r.Context(), wsID, uiMode, reqID, targetURL); err == nil {
			s.redirectBrowser(w, r, "/", http.StatusFound)
			return
		}
	}

	_, reqID, _, wakeErr := s.triggerWorkspaceWake(r.Context(), wsID, uiMode, reqID, targetURL)
	if wakeErr != nil {
		var capErr *lifecycle.CapacityReachedError
		if errors.As(wakeErr, &capErr) {
			s.redirectBrowser(w, r, "/error?code=capacity_reached", http.StatusFound)
			return
		}
	}
	s.redirectBrowser(w, r, "/waking?req="+url.QueryEscape(reqID), http.StatusFound)
}

func (s *Server) handleWakingPage(w http.ResponseWriter, r *http.Request) {
	if _, err := s.verifyBrowserSession(w, r); err != nil {
		s.redirectBrowser(w, r, "/error?code=session_required", http.StatusFound)
		return
	}
	web.ServeWakingWithEmbed(w, resolveEffectiveShellTheme(r, ""), s.store.UILang(), s.store.UIRadius(), embedPrefixFromRequest(r))
}

func (s *Server) handleWakingRetry(w http.ResponseWriter, r *http.Request) {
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
	rt, err := s.runtimeForSession(claims)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "session_required"})
		return
	}
	_, reqID, st, wakeErr := s.triggerWorkspaceWake(r.Context(), rt.id, rt.uiMode, "", "")
	if wakeErr != nil {
		var capErr *lifecycle.CapacityReachedError
		if errors.As(wakeErr, &capErr) {
			writeCapacityError(w, capErr)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "wake_failed", "message": wakeErr.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reqId": reqID, "state": st})
}

func (s *Server) handleWakingEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache, no-store")
	claims, err := s.verifyBrowserSession(w, r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "session_required"})
		return
	}
	rt, err := s.runtimeForSession(claims)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "session_required"})
		return
	}
	if r.URL.Query().Get("probe") == "1" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": rt.mgr.State()})
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	reqID := strings.TrimSpace(r.URL.Query().Get("req"))
	initial, ch, unsub := rt.mgr.SubscribeWake(reqID)
	defer unsub()

	writeSSEEvent(w, initial)
	flusher.Flush()
	if initial.Stage == lifecycle.StageReady || initial.Stage == lifecycle.StageError {
		return
	}

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			_, _ = io.WriteString(w, ": ping\n\n")
			flusher.Flush()
		case ev := <-ch:
			writeSSEEvent(w, ev)
			flusher.Flush()
			if ev.Stage == lifecycle.StageReady || ev.Stage == lifecycle.StageError {
				return
			}
		}
	}
}

func writeSSEEvent(w io.Writer, ev lifecycle.WakeEvent) {
	data, _ := json.Marshal(ev)
	stage := ev.Stage
	if stage == "" {
		stage = "message"
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", stage, data)
}

func (s *Server) handleErrorPage(w http.ResponseWriter, r *http.Request) {
	web.ServeErrorWithEmbed(w, http.StatusOK, resolveEffectiveShellTheme(r, ""), s.store.UILang(), s.store.UIRadius(), embedPrefixFromRequest(r))
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.store.StandaloneLoginEnabled() {
		http.NotFound(w, r)
		return
	}

	switch r.Method {
	case http.MethodHead:
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		web.ServeLoginWithUI(w, resolveEffectiveShellTheme(r, ""), s.store.UILang(), s.store.UIRadius())
	case http.MethodPost:
		ip := auth.ClientIP(r, s.cfg.TrustProxy)
		if blocked, rem := s.limiter.IsBlocked(ip); blocked {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":         "rate_limited",
				"retryAfterSec": int(rem.Seconds()) + 1,
			})
			return
		}
		var body struct {
			Password  string `json:"password"`
			TargetURL string `json:"targetUrl"`
			UIMode    string `json:"uiMode"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
			return
		}
		if _, ok := s.store.VerifyAdminPassword(body.Password); !ok {
			s.limiter.RecordFailure(ip)
			s.store.RecordAudit("STANDALONE_LOGIN_FAIL", store.AuditCategoryAuth, "独立登录页 /login", ip, "口令验证失败", true)
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid_credentials"})
			return
		}
		s.limiter.Reset(ip)

		var cleanURL string
		if strings.TrimSpace(body.TargetURL) != "" {
			var err error
			cleanURL, err = cdp.ValidateTargetURL(body.TargetURL, s.allowPrivateURLs())
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_target_url", "message": err.Error()})
				return
			}
		}

		wsID := store.StandaloneWorkspace()
		uiMode, err := store.NormalizeUIMode(body.UIMode, s.effectiveDefaultUIMode())
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_ui_mode", "message": err.Error()})
			return
		}
		if _, err := s.store.EnsureWorkspace(wsID, uiMode); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "workspace_save_failed"})
			return
		}

		if _, err := s.sess.IssueWorkspaceCookie(w, r, auth.SessionOptions{
			OperatorID:   "standalone",
			WorkspaceKey: wsID.WorkspaceKey,
			Namespace:    wsID.Namespace,
			UserID:       wsID.UserID,
			UIMode:       uiMode,
		}); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "session_issue_failed"})
			return
		}
		s.store.RecordAudit("STANDALONE_LOGIN", store.AuditCategoryAuth, "独立登录页 /login", ip, "通过独立登录页进入独立工作区 standalone/admin", true)

		rt, err := s.resolveWorkspaceRuntime(wsID, uiMode)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "workspace_init_failed"})
			return
		}

		if uiMode == store.UIModeImmersive && s.immersiveEnabledFor(rt.tabs) {
			shellNext := buildShellRedirectURL(cleanURL, "")
			if rt.mgr.State() == lifecycle.StateReady {
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "redirectUrl": shellNext, "workspaceKey": wsID.WorkspaceKey, "uiMode": uiMode})
				return
			}
			_, reqID, _, wakeErr := s.triggerWorkspaceWake(r.Context(), wsID, uiMode, "", "")
			if wakeErr != nil {
				var capErr *lifecycle.CapacityReachedError
				if errors.As(wakeErr, &capErr) {
					writeCapacityError(w, capErr)
					return
				}
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": "wake_failed", "message": wakeErr.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":           true,
				"workspaceKey": wsID.WorkspaceKey,
				"uiMode":       uiMode,
				"redirectUrl":  "/waking?req=" + url.QueryEscape(reqID) + "&next=" + url.QueryEscape(shellNext),
			})
			return
		}

		if rt.mgr.State() == lifecycle.StateReady && cleanURL == "" {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "redirectUrl": "/", "workspaceKey": wsID.WorkspaceKey, "uiMode": uiMode})
			return
		}
		_, reqID, _, wakeErr := s.triggerWorkspaceWake(r.Context(), wsID, uiMode, "", cleanURL)
		if wakeErr != nil {
			var capErr *lifecycle.CapacityReachedError
			if errors.As(wakeErr, &capErr) {
				writeCapacityError(w, capErr)
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "wake_failed", "message": wakeErr.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"workspaceKey": wsID.WorkspaceKey,
			"uiMode":       uiMode,
			"redirectUrl":  "/waking?req=" + url.QueryEscape(reqID),
		})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.sess.ClearCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	claims, err := s.verifyBrowserSession(w, r)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "session required", http.StatusUnauthorized)
			return
		}
		if s.store.StandaloneLoginEnabled() {
			s.redirectBrowser(w, r, "/login", http.StatusFound)
			return
		}
		s.redirectBrowser(w, r, "/error?code=session_required", http.StatusFound)
		return
	}

	if proxy.IsBlockedCDPPath(r.URL.Path) {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "403 Forbidden: DevTools endpoint is not exposed", http.StatusForbidden)
		return
	}

	rt, err := s.runtimeForSession(claims)
	if err != nil {
		s.redirectBrowser(w, r, "/error?code=session_required", http.StatusFound)
		return
	}

	var embedInitURL string
	if embedContextFromRequest(r) != nil && r.Method == http.MethodGet && r.URL.Path == "/" {
		if rawU := firstNonEmptyString(r.URL.Query().Get("targetUrl"), r.URL.Query().Get("url")); rawU != "" {
			if cleanU, uErr := cdp.ValidateTargetURL(rawU, s.effectivePolicy(rt.id.Namespace).AllowPrivateURLs); uErr == nil {
				embedInitURL = cleanU
			}
		}
	}

	if rt.mgr.State() != lifecycle.StateReady {
		w.Header().Set("Cache-Control", "no-store")
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "browser container is waking or sleeping", http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet && (r.URL.Path == "/" || strings.Contains(r.Header.Get("Accept"), "text/html")) {
			_, reqID, _, wakeErr := s.triggerWorkspaceWake(r.Context(), rt.id, rt.uiMode, "", embedInitURL)
			if wakeErr != nil {
				var capErr *lifecycle.CapacityReachedError
				if errors.As(wakeErr, &capErr) {
					s.redirectBrowser(w, r, "/error?code=capacity_reached", http.StatusFound)
					return
				}
			}
			s.redirectBrowser(w, r, "/waking?req="+url.QueryEscape(reqID), http.StatusFound)
			return
		}
		http.Error(w, "browser container is not ready", http.StatusServiceUnavailable)
		return
	}
	if rt.uiMode == store.UIModeStandard && r.Method == http.MethodGet && r.URL.Path == "/" {
		s.ensureWorkspaceStandardWindowReady(r.Context(), rt)
	}
	if stg, ok := rt.cdp.(cdp.SingleTabGuardController); ok {
		if wantSingle := s.effectivePolicy(rt.id.Namespace).SingleTabMode; wantSingle != stg.IsSingleTabGuardActive() {
			sCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			s.syncRuntimeSingleTabMode(sCtx, rt)
			cancel()
		}
	}
	if embedInitURL != "" && rt.cdp != nil {
		navCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		if s.effectivePolicy(rt.id.Namespace).SingleTabMode {
			_ = s.navigateWorkspaceInPlace(navCtx, rt, embedInitURL, false)
		} else {
			_ = rt.cdp.Navigate(navCtx, embedInitURL)
		}
		cancel()
	}

	if s.proxyBridge != nil {
		s.proxyBridge.Touch(rt.id.Namespace)
	}
	taggedReq := r.WithContext(s.streamContext(r, rt.id.WorkspaceKey, claims))
	rt.px.ServeHTTP(w, taggedReq)
}

// Legacy wake/sleep calls may omit the body. Reject malformed input before
// an empty or partially decoded user ID can select the shared workspace.
func decodeOptionalControlBody(r *http.Request, dst any) error {
	err := decodeJSONBody(r, dst)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func decodeJSONBody(r *http.Request, dst any) error {
	return decodeJSONObject(r, dst, 64<<10)
}

// Read one complete object. A truncated prefix or a second value must never
// cause an action on a partially decoded workspace or on the default workspace.
func decodeJSONObject(r *http.Request, dst any, maxBody int64) error {
	if r.Body == nil {
		return io.EOF
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxBody {
		return fmt.Errorf("JSON body exceeds %d bytes", maxBody)
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return io.EOF
	}
	if raw[0] != '{' {
		return errors.New("expected a JSON object")
	}
	// encoding/json accepts null for a string, leaving its zero value.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for name, value := range fields {
		if (strings.EqualFold(name, "userId") || strings.EqualFold(name, "operatorId") || strings.EqualFold(name, "workspaceKey")) && string(value) == "null" {
			return fmt.Errorf("%s must be a string", name)
		}
	}
	return json.Unmarshal(raw, dst)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
