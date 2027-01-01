package updater

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/initscripts"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/store"
)

const (
	AuditChromeUpdateCheck   = "chrome_update_check"
	AuditChromeUpdateStarted = "chrome_update_started"
	AuditChromeUpdateDone    = "chrome_update_done"
	AuditChromeUpdateFailed  = "chrome_update_failed"
	AuditGatewayUpdateCheck  = "gateway_update_check"

	StatePending         = "pending"
	StateUpToDate        = "up_to_date"
	StateUpdateAvailable = "update_available"
	StateUpdating        = "updating"
	StateLocalBuild      = "local_build"
	StateError           = "error"

	TargetAll     = "all"
	TargetChrome  = "chrome"
	TargetGateway = "gateway"

	TriggerManual   = "manual"
	TriggerSchedule = "schedule"

	DefaultScheduleTick         = 15 * time.Minute
	DefaultPassiveCheckInterval = 6 * time.Hour
)

var (
	ErrUpdateInProgress        = errors.New("cloud Chrome image update is already in progress")
	ErrAlreadyUpToDate         = errors.New("browser image is already up to date")
	ErrImageControlUnavailable = errors.New("docker image control is unavailable on current socket-proxy configuration")
)

// PoolCoordinator abstracts PoolManager's browser-image reconciliation methods.
type PoolCoordinator interface {
	BrowserImageRef() string
	SetTargetBrowserImageID(id string)
	TargetBrowserImageID() string
	WorkspaceImageSyncSummary(ctx context.Context, targetImageID string) lifecycle.ImageSyncSummary
	ReconcileImageUpdate(ctx context.Context, targetImageID string) lifecycle.ImageSyncSummary
}

// ChromeUpdateStatus summarizes local + upstream browser image state and live pull progress.
type ChromeUpdateStatus struct {
	ImageRef        string                     `json:"imageRef"`
	State           string                     `json:"state"`
	CurrentVersion  string                     `json:"currentVersion"`
	CurrentImageID  string                     `json:"currentImageId,omitempty"`
	CurrentCreated  string                     `json:"currentCreated,omitempty"`
	LatestVersion   string                     `json:"latestVersion,omitempty"`
	LatestCreated   string                     `json:"latestCreated,omitempty"`
	LatestDigest    string                     `json:"latestDigest,omitempty"`
	UpdateAvailable bool                       `json:"updateAvailable"`
	Updating        bool                       `json:"updating"`
	ProgressPercent int                        `json:"progressPercent"`
	ProgressStage   string                     `json:"progressStage,omitempty"`
	ProgressDetail  string                     `json:"progressDetail,omitempty"`
	LastCheckedAt   int64                      `json:"lastCheckedAt,omitempty"`
	LastUpdatedAt   int64                      `json:"lastUpdatedAt,omitempty"`
	LastError       string                     `json:"lastError,omitempty"`
	Workspaces      lifecycle.ImageSyncSummary `json:"workspaces"`
}

// GatewayUpdateStatus summarizes gateway version, embedded init sync, and GitHub Release state.
type GatewayUpdateStatus struct {
	State            string `json:"state"`
	CurrentVersion   string `json:"currentVersion"`
	ImageRef         string `json:"imageRef,omitempty"`
	LocalBuild       bool   `json:"localBuild"`
	InitEmbeddedSync bool   `json:"initEmbeddedSync"`
	InitHash         string `json:"initHash"`
	Repo             string `json:"repo"`
	LatestVersion    string `json:"latestVersion,omitempty"`
	ReleaseURL       string `json:"releaseUrl"`
	PublishedAt      string `json:"publishedAt,omitempty"`
	HasRelease       bool   `json:"hasRelease"`
	UpdateAvailable  bool   `json:"updateAvailable"`
	LastCheckedAt    int64  `json:"lastCheckedAt,omitempty"`
	LastError        string `json:"lastError,omitempty"`
}

// Snapshot represents the complete response payload for GET /admin/api/updates.
type Snapshot struct {
	OK                    bool                 `json:"ok"`
	HasUpdate             bool                 `json:"hasUpdate"`
	PoolEnabled           bool                 `json:"poolEnabled"`
	ImageControlAvailable bool                 `json:"imageControlAvailable"`
	Chrome                ChromeUpdateStatus   `json:"chrome"`
	Gateway               GatewayUpdateStatus  `json:"gateway"`
	Settings              store.UpdateSettings `json:"settings"`
}

// Options configures Manager construction.
type Options struct {
	Config               *config.Config
	Store                *store.Store
	Docker               dockerctl.Controller
	Pool                 PoolCoordinator
	GatewayVersion       string
	GatewayImageHint     string
	GitHubAPIBase        string
	GitHubRepo           string
	TargetOS             string
	TargetArch           string
	HTTPClient           *http.Client
	Now                  func() time.Time
	ScheduleTick         time.Duration
	PassiveCheckInterval time.Duration
	DisableBackground    bool
	EnableStartupProbe   bool
}

// Manager coordinates upstream OCI/GitHub checks, single-flight streaming browser image updates,
// active-session-safe pool reconciliation, old-image pruning, and low-peak scheduled updates.
type Manager struct {
	opts      Options
	cfg       *config.Config
	store     *store.Store
	docker    dockerctl.Controller
	imgCtrl   dockerctl.ImageController
	pool      PoolCoordinator
	httpCli   *http.Client
	nowFn     func() time.Time
	bgCtx     context.Context
	bgCancel  context.CancelFunc
	closeOnce sync.Once
	wg        sync.WaitGroup

	checkSlot chan struct{}

	mu                  sync.RWMutex
	settings            store.UpdateSettings
	browserImageRef     string
	localImage          dockerctl.ImageInfo
	hasLocalImage       bool
	remoteChrome        RemoteImageMeta
	hasRemoteChrome     bool
	chromeUpdateAvail   bool
	chromeUpdating      bool
	pullGeneration      uint64
	chromeProgressPct   int
	chromeProgressStage string
	chromeProgressText  string
	chromeCheckedAt     int64
	chromeUpdatedAt     int64
	chromeLastErr       string

	gatewayVersion     string
	gatewayImageRef    string
	gatewayLocalBuild  bool
	gatewayRelease     GatewayReleaseInfo
	hasGatewayRelease  bool
	gatewayCheckedAt   int64
	gatewayLastErr     string
	lastScheduleWindow string
}

// NewManager creates an update Manager and starts non-blocking local initialization + background scheduling.
func NewManager(opts Options) *Manager {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	httpCli := opts.HTTPClient
	if httpCli == nil {
		httpCli = &http.Client{Timeout: 20 * time.Second}
	}
	if strings.TrimSpace(opts.TargetOS) == "" {
		opts.TargetOS = "linux"
	}
	if strings.TrimSpace(opts.TargetArch) == "" {
		opts.TargetArch = runtime.GOARCH
	}
	if strings.TrimSpace(opts.GitHubAPIBase) == "" {
		opts.GitHubAPIBase = DefaultGitHubAPIBase
	}
	if strings.TrimSpace(opts.GitHubRepo) == "" {
		opts.GitHubRepo = DefaultGitHubRepo
	}
	if opts.ScheduleTick <= 0 {
		opts.ScheduleTick = DefaultScheduleTick
	}
	if opts.PassiveCheckInterval <= 0 {
		opts.PassiveCheckInterval = DefaultPassiveCheckInterval
	}

	browserRef := "lscr.io/linuxserver/chrome:latest"
	if opts.Pool != nil && strings.TrimSpace(opts.Pool.BrowserImageRef()) != "" {
		browserRef = strings.TrimSpace(opts.Pool.BrowserImageRef())
	} else if opts.Config != nil && strings.TrimSpace(opts.Config.BrowserTemplate.Image) != "" {
		browserRef = strings.TrimSpace(opts.Config.BrowserTemplate.Image)
	}

	updSettings := store.DefaultUpdateSettings()
	if opts.Store != nil {
		updSettings = store.NormalizeUpdateSettings(opts.Store.GetSettings().Updates)
	}

	gwImageHint := strings.TrimSpace(opts.GatewayImageHint)
	if gwImageHint == "" {
		gwImageHint = strings.TrimSpace(os.Getenv("GATEWAY_IMAGE"))
	}

	var imgCtrl dockerctl.ImageController
	if ic, ok := opts.Docker.(dockerctl.ImageController); ok {
		imgCtrl = ic
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	m := &Manager{
		checkSlot:         make(chan struct{}, 1),
		opts:              opts,
		cfg:               opts.Config,
		store:             opts.Store,
		docker:            opts.Docker,
		imgCtrl:           imgCtrl,
		pool:              opts.Pool,
		httpCli:           httpCli,
		nowFn:             nowFn,
		bgCtx:             bgCtx,
		bgCancel:          bgCancel,
		settings:          updSettings,
		browserImageRef:   browserRef,
		gatewayVersion:    NormalizeVersionTag(opts.GatewayVersion),
		gatewayImageRef:   gwImageHint,
		gatewayLocalBuild: IsLocalDevelopmentImage(gwImageHint),
	}

	if !opts.DisableBackground {
		m.wg.Add(1)
		go m.backgroundLoop()
	} else {
		// Still inspect local Docker state synchronously/fast on in-memory test construction if available.
		initCtx, cancel := context.WithTimeout(bgCtx, 2*time.Second)
		m.refreshLocalDockerState(initCtx)
		cancel()
	}
	return m
}

// IsLocalDevelopmentImage reports whether an image reference represents a locally built development image
// (such as "ange-chrome:local", "ange-chrome:dev", or bare non-registry tags) rather than an official release image.
func IsLocalDevelopmentImage(imageRef string) bool {
	ref := strings.ToLower(strings.TrimSpace(imageRef))
	if ref == "" {
		return false
	}
	if strings.HasSuffix(ref, ":local") || strings.HasSuffix(ref, ":dev") || ref == "ange-chrome" {
		return true
	}
	if !strings.Contains(ref, "/") && strings.HasPrefix(ref, "ange-chrome:") {
		return true
	}
	return false
}

// Close gracefully stops background update checks and waits for in-flight workers to exit.
func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		// Serialize cancellation with the final worker admission and wg.Add.
		m.mu.Lock()
		m.bgCancel()
		m.mu.Unlock()
		m.wg.Wait()
	})
}

// NotifySettingsChanged hot-updates the scheduler's cached UpdateSettings immediately after PUT /admin/api/settings.
func (m *Manager) NotifySettingsChanged(upd store.UpdateSettings) {
	m.mu.Lock()
	// Concurrent saves can notify us out of order.
	if m.store != nil {
		upd = m.store.GetSettings().Updates
	}
	m.settings = store.NormalizeUpdateSettings(upd)
	m.mu.Unlock()
}

// HasAvailableUpdate returns true from pure in-memory state (zero network or Docker I/O)
// whenever either Cloud Chrome or AnGe-Chrome Gateway (non-local build) has a known update.
func (m *Manager) HasAvailableUpdate() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.chromeUpdateAvail {
		return true
	}
	if !m.gatewayLocalBuild && m.hasGatewayRelease && m.gatewayRelease.UpdateAvailable {
		return true
	}
	return false
}

func (m *Manager) refreshLocalDockerState(ctx context.Context) {
	// 1. Detect gateway container image reference (for local-build detection)
	if m.docker != nil && m.cfg != nil {
		candidates := make([]string, 0, 2)
		if gw := strings.TrimSpace(m.cfg.GatewayContainer); gw != "" {
			candidates = append(candidates, gw)
		}
		if hn, err := os.Hostname(); err == nil && strings.TrimSpace(hn) != "" {
			hn = strings.TrimSpace(hn)
			if len(candidates) == 0 || candidates[0] != hn {
				candidates = append(candidates, hn)
			}
		}
		for _, name := range candidates {
			if st, err := m.docker.InspectContainer(ctx, name); err == nil {
				imgRef := strings.TrimSpace(st.ImageRef)
				if imgRef != "" {
					m.mu.Lock()
					m.gatewayImageRef = imgRef
					m.gatewayLocalBuild = IsLocalDevelopmentImage(imgRef)
					m.mu.Unlock()
				}
				break
			}
		}
	}

	// 2. Inspect local BROWSER_IMAGE metadata and sync PoolManager's targetImageID
	if m.imgCtrl != nil {
		m.mu.RLock()
		generation, updating := m.pullGeneration, m.chromeUpdating
		m.mu.RUnlock()
		if updating {
			return
		}
		info, err := m.imgCtrl.InspectImage(ctx, m.browserImageRef)
		missing := errors.Is(err, dockerctl.ErrImageNotFound)
		if missing || (err == nil && strings.TrimSpace(info.ID) != "") {
			if missing {
				info = dockerctl.ImageInfo{}
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.pullGeneration != generation {
				// The worker owns the new tag and pool target once a pull starts.
				return
			}
			m.localImage = info
			m.hasLocalImage = !missing
			if m.hasRemoteChrome {
				m.chromeUpdateAvail = missing || !CompareLocalAndRemote(info, m.remoteChrome)
			}
			if m.pool != nil {
				m.pool.SetTargetBrowserImageID(info.ID)
			}
		}
	}
}

func (m *Manager) backgroundLoop() {
	defer m.wg.Done()

	initCtx, initCancel := context.WithTimeout(m.bgCtx, 5*time.Second)
	m.refreshLocalDockerState(initCtx)
	initCancel()

	if m.opts.EnableStartupProbe {
		probeCtx, probeCancel := context.WithTimeout(m.bgCtx, 25*time.Second)
		_, _ = m.checkInternal(probeCtx, TargetAll, "系统定时探测", "-", true)
		probeCancel()
	}

	schedTicker := time.NewTicker(m.opts.ScheduleTick)
	passiveTicker := time.NewTicker(m.opts.PassiveCheckInterval)
	defer schedTicker.Stop()
	defer passiveTicker.Stop()

	for {
		select {
		case <-m.bgCtx.Done():
			return
		case <-schedTicker.C:
			ctx, cancel := context.WithTimeout(m.bgCtx, 45*time.Second)
			_ = m.EvaluateScheduleAt(ctx, m.nowFn())
			cancel()
		case <-passiveTicker.C:
			ctx, cancel := context.WithTimeout(m.bgCtx, 30*time.Second)
			_, _ = m.checkInternal(ctx, TargetAll, "系统定时探测", "-", true)
			cancel()
		}
	}
}

// EvaluateScheduleAt checks whether now falls inside the configured low-peak auto-update window
// (at most once per calendar date + hour window), probes upstream OCI metadata, and triggers a smooth
// Chrome update when a newer upstream image is detected.
func (m *Manager) EvaluateScheduleAt(ctx context.Context, now time.Time) bool {
	m.mu.RLock()
	cfg := m.settings
	alreadyUpdating := m.chromeUpdating
	lastWin := m.lastScheduleWindow
	m.mu.RUnlock()

	if !cfg.ChromeAutoUpdate || alreadyUpdating || m.imgCtrl == nil {
		return false
	}
	if now.Hour() != cfg.ChromeScheduleHour {
		return false
	}
	if cfg.ChromeScheduleFreq == store.UpdateFreqWeekly && int(now.Weekday()) != cfg.ChromeScheduleWeekday {
		return false
	}
	winKey := fmt.Sprintf("%s-%02d", now.Format("2006-01-02"), cfg.ChromeScheduleHour)
	if lastWin == winKey {
		return false
	}

	m.mu.Lock()
	if m.lastScheduleWindow == winKey {
		m.mu.Unlock()
		return false
	}
	m.lastScheduleWindow = winKey
	m.mu.Unlock()

	snap, err := m.checkInternal(ctx, TargetChrome, "低峰自动更新调度", "-", true)
	if err != nil || ctx.Err() != nil || !snap.Chrome.UpdateAvailable {
		return false
	}
	return m.startChromeUpdate(TriggerSchedule, "低峰自动更新调度", "-", &cfg) == nil
}

// CheckNow performs an immediate upstream check for target ("all" | "chrome" | "gateway") and returns the fresh Snapshot.
func (m *Manager) CheckNow(ctx context.Context, target string) (Snapshot, error) {
	return m.CheckNowWithActor(ctx, target, "管理员 Web 会话", "-")
}

// CheckNowWithActor performs an immediate upstream check with explicit audit actor & client IP.
func (m *Manager) CheckNowWithActor(ctx context.Context, target, actor, ip string) (Snapshot, error) {
	return m.checkInternal(ctx, target, actor, ip, false)
}

func (m *Manager) checkInternal(ctx context.Context, target, actor, ip string, silent bool) (Snapshot, error) {
	// A slow registry must not keep queued HTTP requests or shutdown waiting
	// past their own cancellation deadlines.
	select {
	case <-ctx.Done():
		return Snapshot{}, ctx.Err()
	case <-m.bgCtx.Done():
		return Snapshot{}, m.bgCtx.Err()
	case m.checkSlot <- struct{}{}:
		defer func() { <-m.checkSlot }()
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if err := m.bgCtx.Err(); err != nil {
		return Snapshot{}, err
	}

	normTarget := strings.ToLower(strings.TrimSpace(target))
	if normTarget == "" {
		normTarget = TargetAll
	}
	checkChrome := normTarget == TargetAll || normTarget == TargetChrome
	checkGateway := normTarget == TargetAll || normTarget == TargetGateway

	m.refreshLocalDockerState(ctx)
	nowTs := m.nowFn().Unix()
	var errs []string

	if checkChrome {
		remoteMeta, err := FetchRemoteImageMeta(ctx, m.httpCli, m.browserImageRef, m.opts.TargetOS, m.opts.TargetArch)
		m.mu.Lock()
		m.chromeCheckedAt = nowTs
		if err != nil {
			m.chromeLastErr = err.Error()
			errs = append(errs, "chrome: "+err.Error())
			m.mu.Unlock()
			if !silent {
				m.recordAudit(AuditChromeUpdateCheck, actor, ip, fmt.Sprintf("检查云端 Chrome 镜像 (%s) 失败: %v", m.browserImageRef, err))
			}
		} else {
			m.remoteChrome = remoteMeta
			m.hasRemoteChrome = true
			m.chromeLastErr = ""
			if m.hasLocalImage {
				m.chromeUpdateAvail = !CompareLocalAndRemote(m.localImage, remoteMeta)
			} else {
				m.chromeUpdateAvail = true
			}
			curVer := displayLocalChromeVersion(m.localImage, m.hasLocalImage)
			latVer := firstNonEmpty(remoteMeta.Version, shortDigest(remoteMeta.IndexDigest), shortDigest(remoteMeta.PlatformDigest))
			avail := m.chromeUpdateAvail
			m.mu.Unlock()
			if !silent {
				statusNote := "已是最新"
				if avail {
					statusNote = "发现新版本"
				}
				m.recordAudit(AuditChromeUpdateCheck, actor, ip, fmt.Sprintf("检查云端 Chrome 镜像 (%s): 当前=%s, 上游=%s (%s)", m.browserImageRef, curVer, latVer, statusNote))
			}
		}
	}

	if checkGateway {
		m.mu.RLock()
		localBuild := m.gatewayLocalBuild
		curVer := m.gatewayVersion
		m.mu.RUnlock()

		rel, err := FetchLatestRelease(ctx, m.httpCli, m.opts.GitHubAPIBase, m.opts.GitHubRepo, curVer)
		m.mu.Lock()
		m.gatewayCheckedAt = nowTs
		if err != nil {
			m.gatewayLastErr = err.Error()
			errs = append(errs, "gateway: "+err.Error())
			m.mu.Unlock()
			if !silent {
				m.recordAudit(AuditGatewayUpdateCheck, actor, ip, fmt.Sprintf("检查网关 GitHub Release (%s) 失败: %v", m.opts.GitHubRepo, err))
			}
		} else {
			if localBuild {
				rel.UpdateAvailable = false
			}
			m.gatewayRelease = rel
			m.hasGatewayRelease = true
			m.gatewayLastErr = ""
			m.mu.Unlock()
			if !silent {
				var detail string
				switch {
				case localBuild:
					detail = fmt.Sprintf("检查网关版本 (%s): 当前为本地构建 (%s)，上游=%s", m.opts.GitHubRepo, curVer, firstNonEmpty(rel.LatestVersion, "暂无 Release"))
				case !rel.HasRelease:
					detail = fmt.Sprintf("检查网关版本 (%s): 当前=%s，仓库暂无正式 Release", m.opts.GitHubRepo, curVer)
				case rel.UpdateAvailable:
					detail = fmt.Sprintf("检查网关版本 (%s): 当前=%s，发现新版本 %s", m.opts.GitHubRepo, curVer, rel.LatestVersion)
				default:
					detail = fmt.Sprintf("检查网关版本 (%s): 当前=%s (已是最新)", m.opts.GitHubRepo, curVer)
				}
				m.recordAudit(AuditGatewayUpdateCheck, actor, ip, detail)
			}
		}
	}

	snap := m.Snapshot(ctx)
	if len(errs) > 0 {
		return snap, errors.New(strings.Join(errs, "; "))
	}
	return snap, nil
}

// StartChromeUpdate triggers an asynchronous single-flight streaming pull & smooth container pool reconciliation.
func (m *Manager) StartChromeUpdate(trigger string) error {
	actor := "管理员 Web 会话"
	if trigger == TriggerSchedule {
		actor = "低峰自动更新调度"
	}
	return m.StartChromeUpdateWithActor(trigger, actor, "-")
}

// StartChromeUpdateWithActor triggers an asynchronous single-flight Chrome update with explicit audit actor & client IP.
func (m *Manager) StartChromeUpdateWithActor(trigger, actor, ip string) error {
	return m.startChromeUpdate(trigger, actor, ip, nil)
}

func (m *Manager) startChromeUpdate(trigger, actor, ip string, scheduled *store.UpdateSettings) error {
	if err := m.bgCtx.Err(); err != nil {
		return err
	}
	if m.imgCtrl == nil {
		return ErrImageControlUnavailable
	}

	m.mu.RLock()
	alreadyUpdating := m.chromeUpdating
	hasRemote := m.hasRemoteChrome
	m.mu.RUnlock()
	if alreadyUpdating {
		return ErrUpdateInProgress
	}

	if !hasRemote {
		checkCtx, cancel := context.WithTimeout(m.bgCtx, 20*time.Second)
		_, _ = m.checkInternal(checkCtx, TargetChrome, actor, ip, true)
		cancel()
	} else {
		// The cached tag may have been removed since the last check.
		refreshCtx, cancel := context.WithTimeout(m.bgCtx, 5*time.Second)
		m.refreshLocalDockerState(refreshCtx)
		cancel()
	}

	m.mu.Lock()
	if err := m.bgCtx.Err(); err != nil {
		m.mu.Unlock()
		return err
	}
	if scheduled != nil && (!m.settings.ChromeAutoUpdate ||
		scheduled.ChromeScheduleFreq != m.settings.ChromeScheduleFreq ||
		scheduled.ChromeScheduleWeekday != m.settings.ChromeScheduleWeekday ||
		scheduled.ChromeScheduleHour != m.settings.ChromeScheduleHour) {
		m.mu.Unlock()
		return errors.New("automatic update schedule changed during check")
	}
	if m.chromeUpdating {
		m.mu.Unlock()
		return ErrUpdateInProgress
	}
	if m.hasLocalImage && m.hasRemoteChrome && !m.chromeUpdateAvail {
		m.mu.Unlock()
		return ErrAlreadyUpToDate
	}
	m.chromeUpdating = true
	m.pullGeneration++
	m.wg.Add(1)
	m.chromeProgressPct = 1
	m.chromeProgressStage = "pulling"
	m.chromeProgressText = "Preparing image pull..."
	m.chromeLastErr = ""
	imageRef := m.browserImageRef
	pruneOld := m.settings.ChromePruneOldImages
	m.mu.Unlock()

	m.recordAudit(AuditChromeUpdateStarted, actor, ip, fmt.Sprintf("开始拉取并平滑更新云端 Chrome 镜像 (%s, 触发方式=%s)", imageRef, trigger))

	go m.runChromeUpdateWorker(imageRef, pruneOld, trigger, actor, ip)
	return nil
}

func (m *Manager) runChromeUpdateWorker(imageRef string, pruneOld bool, trigger, actor, ip string) {
	defer m.wg.Done()

	pullCtx, cancel := context.WithTimeout(m.bgCtx, 30*time.Minute)
	defer cancel()

	var oldImgInfo dockerctl.ImageInfo
	if info, err := m.imgCtrl.InspectImage(pullCtx, imageRef); err == nil {
		oldImgInfo = info
	}
	oldVer := displayLocalChromeVersion(oldImgInfo, oldImgInfo.ID != "")

	pullErr := m.imgCtrl.PullImage(pullCtx, imageRef, func(p dockerctl.PullProgress) {
		// Map Docker pull 0..100 smoothly onto 2..90 so reconciliation + pruning occupy 92..100.
		mapped := 2 + (p.Percent*88)/100
		if mapped < 2 {
			mapped = 2
		}
		if mapped > 90 {
			mapped = 90
		}
		m.mu.Lock()
		if mapped > m.chromeProgressPct {
			m.chromeProgressPct = mapped
		}
		m.chromeProgressStage = "pulling"
		if strings.TrimSpace(p.Status) != "" {
			if p.LayerID != "" {
				m.chromeProgressText = p.LayerID + ": " + p.Status
			} else {
				m.chromeProgressText = p.Status
			}
		}
		m.mu.Unlock()
	})
	if pullErr != nil {
		m.mu.Lock()
		m.chromeUpdating = false
		m.chromeProgressStage = ""
		m.chromeLastErr = pullErr.Error()
		m.mu.Unlock()
		m.recordAudit(AuditChromeUpdateFailed, actor, ip, fmt.Sprintf("拉取云端 Chrome 镜像 (%s) 失败: %v", imageRef, pullErr))
		return
	}

	newImgInfo, inspErr := m.imgCtrl.InspectImage(pullCtx, imageRef)
	if inspErr == nil && newImgInfo.ID != "" && newImgInfo.ID == oldImgInfo.ID {
		m.mu.RLock()
		stillOutdated := m.hasRemoteChrome && !CompareLocalAndRemote(newImgInfo, m.remoteChrome)
		m.mu.RUnlock()
		if stillOutdated {
			inspErr = errors.New("browser image is unchanged after pull and still differs from the checked version")
		}
	}
	if inspErr != nil || strings.TrimSpace(newImgInfo.ID) == "" {
		errMsg := "inspect pulled image failed"
		if inspErr != nil {
			errMsg = inspErr.Error()
		}
		m.mu.Lock()
		m.chromeUpdating = false
		m.chromeProgressStage = ""
		m.chromeLastErr = errMsg
		m.mu.Unlock()
		m.recordAudit(AuditChromeUpdateFailed, actor, ip, fmt.Sprintf("校验新版云端 Chrome 镜像 (%s) 失败: %s", imageRef, errMsg))
		return
	}

	m.mu.Lock()
	m.localImage = newImgInfo
	m.hasLocalImage = true
	if m.hasRemoteChrome {
		m.chromeUpdateAvail = !CompareLocalAndRemote(newImgInfo, m.remoteChrome)
	} else {
		m.chromeUpdateAvail = false
	}
	m.chromeProgressPct = 94
	m.chromeProgressStage = "reconciling"
	m.chromeProgressText = "Reconciling idle and sleeping browser containers..."
	m.mu.Unlock()

	var syncSum lifecycle.ImageSyncSummary
	if m.pool != nil {
		syncSum = m.pool.ReconcileImageUpdate(pullCtx, newImgInfo.ID)
	}

	prunedOld := false
	oldID := strings.TrimSpace(oldImgInfo.ID)
	if pruneOld && oldID != "" && oldID != strings.TrimSpace(newImgInfo.ID) &&
		syncSum.ActiveUsingOld == 0 && syncSum.PendingSleep == 0 &&
		dockerctl.ValidateImageDigestID(oldID) == nil &&
		imageMatchesTargetRepo(oldImgInfo, imageRef) && m.isUntaggedImage(pullCtx, oldID) {
		m.mu.Lock()
		m.chromeProgressPct = 98
		m.chromeProgressStage = "pruning"
		m.chromeProgressText = "Pruning unreferenced previous browser image..."
		m.mu.Unlock()
		if rmErr := m.imgCtrl.RemoveImage(pullCtx, oldID); rmErr == nil {
			prunedOld = true
		}
	}

	nowTs := m.nowFn().Unix()
	newVer := displayLocalChromeVersion(newImgInfo, true)
	m.mu.Lock()
	m.chromeUpdating = false
	m.chromeProgressPct = 100
	m.chromeProgressStage = "done"
	m.chromeProgressText = ""
	m.chromeUpdatedAt = nowTs
	m.chromeLastErr = ""
	m.mu.Unlock()

	pruneNote := "保留旧镜像"
	if prunedOld {
		pruneNote = "已清理旧镜像 " + shortDigest(oldID)
	} else if pruneOld && oldID != "" && oldID != strings.TrimSpace(newImgInfo.ID) && syncSum.ActiveUsingOld > 0 {
		pruneNote = "存在活跃旧会话，暂缓清理旧镜像"
	}
	m.recordAudit(
		AuditChromeUpdateDone,
		actor,
		ip,
		fmt.Sprintf(
			"云端 Chrome 平滑更新完成 (%s -> %s, 触发=%s): 已重建空闲/休眠工作区=%d, 保护活跃会话=%d, %s",
			oldVer,
			newVer,
			trigger,
			syncSum.ReconciledIdle,
			syncSum.ActiveUsingOld,
			pruneNote,
		),
	)
}

// Pull moves the configured tag. Reinspect by immutable ID to preserve any
// other tags, including rollback tags added while the pull was in progress.
func (m *Manager) isUntaggedImage(ctx context.Context, id string) bool {
	info, err := m.imgCtrl.InspectImage(ctx, id)
	if err != nil || strings.TrimSpace(info.ID) != id {
		return false
	}
	for _, tag := range info.RepoTags {
		if tag = strings.TrimSpace(tag); tag != "" && tag != "<none>:<none>" {
			return false
		}
	}
	return true
}

func imageMatchesTargetRepo(img dockerctl.ImageInfo, targetRef string) bool {
	wantReg, wantRepo, _ := ParseImageRef(targetRef)
	for _, rt := range img.RepoTags {
		if strings.TrimSpace(rt) == "" || rt == "<none>:<none>" {
			continue
		}
		rReg, rRepo, _ := ParseImageRef(rt)
		if strings.EqualFold(rReg, wantReg) && strings.EqualFold(rRepo, wantRepo) {
			return true
		}
	}
	for _, rd := range img.RepoDigests {
		if strings.TrimSpace(rd) == "" || strings.HasPrefix(rd, "<none>") {
			continue
		}
		rReg, rRepo, _ := ParseImageRef(rd)
		if strings.EqualFold(rReg, wantReg) && strings.EqualFold(rRepo, wantRepo) {
			return true
		}
	}
	// If InspectImage(targetRef) returned this ImageInfo directly before pull, RepoTags/RepoDigests may be empty on locally loaded tarballs.
	return len(img.RepoTags) == 0 && len(img.RepoDigests) == 0 && strings.TrimSpace(img.ID) != ""
}

// Snapshot builds a consistent point-in-time Snapshot for GET /admin/api/updates.
func (m *Manager) Snapshot(ctx context.Context) Snapshot {
	m.mu.RLock()
	hasLocal := m.hasLocalImage
	updating := m.chromeUpdating
	m.mu.RUnlock()

	if !hasLocal && !updating && m.imgCtrl != nil {
		m.refreshLocalDockerState(ctx)
	}

	m.mu.RLock()
	cfg := m.settings
	browserRef := m.browserImageRef
	localImg := m.localImage
	hasLocal = m.hasLocalImage
	remChrome := m.remoteChrome
	hasRemote := m.hasRemoteChrome
	chromeAvail := m.chromeUpdateAvail
	updating = m.chromeUpdating
	pct := m.chromeProgressPct
	stage := m.chromeProgressStage
	detail := m.chromeProgressText
	cChecked := m.chromeCheckedAt
	cUpdated := m.chromeUpdatedAt
	cErr := m.chromeLastErr

	gwVer := m.gatewayVersion
	gwImg := m.gatewayImageRef
	gwLocal := m.gatewayLocalBuild
	gwRel := m.gatewayRelease
	hasGwRel := m.hasGatewayRelease
	gChecked := m.gatewayCheckedAt
	gErr := m.gatewayLastErr
	m.mu.RUnlock()
	if m.store != nil {
		cfg = store.NormalizeUpdateSettings(m.store.GetSettings().Updates)
	}

	var wsSync lifecycle.ImageSyncSummary
	if m.pool != nil {
		wsSync = m.pool.WorkspaceImageSyncSummary(ctx, localImg.ID)
	}

	chromeState := StatePending
	switch {
	case updating:
		chromeState = StateUpdating
	case cErr != "":
		chromeState = StateError
	case hasRemote && chromeAvail:
		chromeState = StateUpdateAvailable
	case hasRemote && !chromeAvail:
		chromeState = StateUpToDate
	}

	curChromeVer := displayLocalChromeVersion(localImg, hasLocal)
	var curCreated string
	if hasLocal && !localImg.Created.IsZero() {
		curCreated = localImg.Created.UTC().Format(time.RFC3339)
	}
	latChromeVer := ""
	latDigest := ""
	if hasRemote {
		latChromeVer = firstNonEmpty(remChrome.Version, shortDigest(remChrome.IndexDigest), shortDigest(remChrome.PlatformDigest))
		latDigest = firstNonEmpty(remChrome.IndexDigest, remChrome.PlatformDigest, remChrome.ConfigDigest)
	}

	gwState := StatePending
	gwAvail := false
	releaseURL := "https://github.com/" + m.opts.GitHubRepo + "/releases"
	latestGwVer := ""
	publishedAt := ""
	hasRelease := false
	if hasGwRel {
		if gwRel.HTMLURL != "" {
			releaseURL = gwRel.HTMLURL
		}
		latestGwVer = gwRel.LatestVersion
		publishedAt = gwRel.PublishedAt
		hasRelease = gwRel.HasRelease
		gwAvail = !gwLocal && gwRel.UpdateAvailable
	}
	switch {
	case gwLocal:
		gwState = StateLocalBuild
	case gErr != "":
		gwState = StateError
	case hasGwRel && gwAvail:
		gwState = StateUpdateAvailable
	case hasGwRel && !gwAvail:
		gwState = StateUpToDate
	}

	return Snapshot{
		OK:                    true,
		HasUpdate:             chromeAvail || gwAvail,
		PoolEnabled:           m.pool != nil,
		ImageControlAvailable: m.imgCtrl != nil,
		Chrome: ChromeUpdateStatus{
			ImageRef:        browserRef,
			State:           chromeState,
			CurrentVersion:  curChromeVer,
			CurrentImageID:  localImg.ID,
			CurrentCreated:  curCreated,
			LatestVersion:   latChromeVer,
			LatestCreated:   remChrome.Created,
			LatestDigest:    latDigest,
			UpdateAvailable: chromeAvail,
			Updating:        updating,
			ProgressPercent: pct,
			ProgressStage:   stage,
			ProgressDetail:  detail,
			LastCheckedAt:   cChecked,
			LastUpdatedAt:   cUpdated,
			LastError:       cErr,
			Workspaces:      wsSync,
		},
		Gateway: GatewayUpdateStatus{
			State:            gwState,
			CurrentVersion:   gwVer,
			ImageRef:         gwImg,
			LocalBuild:       gwLocal,
			InitEmbeddedSync: true,
			InitHash:         initscripts.CombinedHash(),
			Repo:             m.opts.GitHubRepo,
			LatestVersion:    latestGwVer,
			ReleaseURL:       releaseURL,
			PublishedAt:      publishedAt,
			HasRelease:       hasRelease,
			UpdateAvailable:  gwAvail,
			LastCheckedAt:    gChecked,
			LastError:        gErr,
		},
		Settings: cfg,
	}
}

func (m *Manager) recordAudit(action, actor, ip, detail string) {
	if m.store == nil {
		return
	}
	immediate := action == AuditChromeUpdateDone || action == AuditChromeUpdateFailed
	m.store.RecordAudit(action, store.AuditCategoryControl, actor, ip, detail, immediate)
}

func displayLocalChromeVersion(info dockerctl.ImageInfo, hasLocal bool) string {
	if !hasLocal {
		return ""
	}
	if v := ExtractImageVersion(info.Labels); v != "" {
		return v
	}
	return shortDigest(info.ID)
}

func shortDigest(d string) string {
	s := strings.TrimSpace(d)
	s = strings.TrimPrefix(s, "sha256:")
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
