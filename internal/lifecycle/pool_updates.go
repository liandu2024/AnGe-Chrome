package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/initscripts"
	"ange-chrome/internal/store"
)

// ImageSyncSummary reports how managed workspace browser containers align with the target BROWSER_IMAGE ID.
type ImageSyncSummary struct {
	Total          int `json:"total"`
	UpToDate       int `json:"upToDate"`
	PendingSleep   int `json:"pendingSleep"`
	ActiveUsingOld int `json:"activeUsingOld"`
	ReconciledIdle int `json:"reconciledIdle"`
}

func (p *PoolManager) refreshEmbeddedHostInitLocked() {
	if p.hostInitExplicit || p.hostGatewayDataDir == "" {
		return
	}
	dataDir := strings.TrimSpace(p.cfg.DataDir)
	if dataDir == "" {
		return
	}
	localKeepalive := filepath.Join(filepath.Clean(dataDir), "init", initscripts.ChromeKeepaliveName)
	if fi, err := os.Stat(localKeepalive); err == nil && fi.Mode().IsRegular() {
		p.hostInitDir = filepath.Join(p.hostGatewayDataDir, "init")
	}
}

func (p *PoolManager) hasInitMount() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return strings.TrimSpace(p.hostInitDir) != ""
}

// HostInitDir exposes the resolved host init directory path (used for diagnostics and tests).
func (p *PoolManager) HostInitDir() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.hostInitDir
}

// BrowserImageRef returns the configured BROWSER_IMAGE reference (defaulting to lscr.io/linuxserver/chrome:latest).
func (p *PoolManager) BrowserImageRef() string {
	img := strings.TrimSpace(p.cfg.BrowserTemplate.Image)
	if img == "" {
		img = config.DefaultBrowserTemplateConfig().Image
	}
	return img
}

// SetTargetBrowserImageID updates the cached target local ImageID for newly provisioned and reconciled containers.
func (p *PoolManager) SetTargetBrowserImageID(id string) {
	p.mu.Lock()
	p.targetImageID = strings.TrimSpace(id)
	p.mu.Unlock()
}

// TargetBrowserImageID returns the currently cached target local BROWSER_IMAGE ID ("sha256:...").
func (p *PoolManager) TargetBrowserImageID() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.targetImageID
}

// RefreshTargetBrowserImageID queries Docker InspectImage (when p.docker implements dockerctl.ImageController)
// and updates TargetBrowserImageID.
func (p *PoolManager) RefreshTargetBrowserImageID(ctx context.Context) string {
	imgCtrl, ok := p.docker.(dockerctl.ImageController)
	if !ok {
		return p.TargetBrowserImageID()
	}
	info, err := imgCtrl.InspectImage(ctx, p.BrowserImageRef())
	if errors.Is(err, dockerctl.ErrImageNotFound) {
		p.SetTargetBrowserImageID("")
		return ""
	}
	if err != nil || strings.TrimSpace(info.ID) == "" {
		return p.TargetBrowserImageID()
	}
	clean := strings.TrimSpace(info.ID)
	p.SetTargetBrowserImageID(clean)
	return clean
}

func (p *PoolManager) collectKnownWorkspaces(ctx context.Context) []store.WorkspaceIdentity {
	seen := make(map[string]bool)
	var list []store.WorkspaceIdentity
	addID := func(id store.WorkspaceIdentity) {
		if id.WorkspaceKey == "" || seen[id.WorkspaceKey] {
			return
		}
		seen[id.WorkspaceKey] = true
		list = append(list, id)
	}

	for _, rec := range p.store.ListWorkspaces() {
		if id, err := store.DeriveWorkspaceIdentity(rec.Namespace, rec.UserID); err == nil {
			addID(id)
		}
	}

	p.mu.RLock()
	for _, inst := range p.instances {
		addID(inst.Identity)
	}
	p.mu.RUnlock()

	if managed, err := p.docker.ListManagedContainers(ctx); err == nil {
		for _, mc := range managed {
			ns := strings.TrimSpace(mc.Labels[dockerctl.LabelNamespace])
			uid := strings.TrimSpace(mc.Labels[dockerctl.LabelUserID])
			if mc.Name == store.StandaloneContainerName || (ns == store.StandaloneNamespace && uid == store.StandaloneUserID) {
				addID(store.StandaloneWorkspace())
			} else if ns != "" && uid != "" {
				if id, idErr := store.DeriveWorkspaceIdentity(ns, uid); idErr == nil && id.ContainerName == mc.Name {
					addID(id)
				}
			}
		}
	}
	return list
}

func (p *PoolManager) resolveManagedContainerWorkspace(mc dockerctl.ManagedContainer) (store.WorkspaceIdentity, *WorkspaceInstance) {
	var id store.WorkspaceIdentity
	ns := strings.TrimSpace(mc.Labels[dockerctl.LabelNamespace])
	uid := strings.TrimSpace(mc.Labels[dockerctl.LabelUserID])
	switch {
	case mc.Name == store.StandaloneContainerName || (ns == store.StandaloneNamespace && uid == store.StandaloneUserID):
		id = store.StandaloneWorkspace()
	case ns != "" && uid != "":
		if derived, err := store.DeriveWorkspaceIdentity(ns, uid); err == nil && derived.ContainerName == mc.Name {
			id = derived
		}
	}

	if id.WorkspaceKey != "" {
		if inst, ok := p.Get(id.WorkspaceKey); ok {
			return id, inst
		}
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, inst := range p.instances {
		if inst.Identity.ContainerName == mc.Name {
			if id.WorkspaceKey == "" {
				id = inst.Identity
			}
			return id, inst
		}
	}
	return id, nil
}

// WorkspaceImageSyncSummary performs a read-only scan of real existing managed containers on the host
// against targetImageID without counting containerless historical workspace records or mutating containers.
func (p *PoolManager) WorkspaceImageSyncSummary(ctx context.Context, targetImageID string) ImageSyncSummary {
	target := strings.TrimSpace(targetImageID)
	if target == "" {
		target = p.TargetBrowserImageID()
	}

	var sum ImageSyncSummary
	managed, err := p.docker.ListManagedContainers(ctx)
	if err == nil {
		for _, mc := range managed {
			imgID := strings.TrimSpace(mc.ImageID)
			running := strings.EqualFold(strings.TrimSpace(mc.State), "running")
			if imgID == "" {
				st, iErr := p.docker.InspectContainer(ctx, mc.Name)
				if iErr != nil {
					if errors.Is(iErr, dockerctl.ErrContainerNotFound) {
						continue
					}
				} else {
					imgID = strings.TrimSpace(st.ImageID)
					running = st.Running
				}
			}
			sum.Total++
			if target == "" || imgID == "" || imgID == target {
				sum.UpToDate++
				continue
			}

			sum.PendingSleep++
			_, inst := p.resolveManagedContainerWorkspace(mc)
			if inst != nil {
				isRunning := running || inst.Manager.State() != StateSleeping
				if isRunning && inst.Manager.inUse() {
					sum.ActiveUsingOld++
				}
			}
		}
		return sum
	}

	// Fallback when Docker listing is unavailable: count only running in-memory instances (never sleeping historical records).
	p.mu.RLock()
	runningInsts := make([]*WorkspaceInstance, 0, len(p.instances))
	for _, inst := range p.instances {
		if inst.Manager.State() != StateSleeping {
			runningInsts = append(runningInsts, inst)
		}
	}
	p.mu.RUnlock()

	for _, inst := range runningInsts {
		sum.Total++
		imgID := ""
		if st, iErr := p.docker.InspectContainer(ctx, inst.Identity.ContainerName); iErr == nil {
			imgID = strings.TrimSpace(st.ImageID)
		}
		if target == "" || imgID == "" || imgID == target {
			sum.UpToDate++
			continue
		}
		sum.PendingSleep++
		if inst.Manager.inUse() {
			sum.ActiveUsingOld++
		}
	}
	return sum
}

// ReconcileImageUpdate smoothly upgrades idle and sleeping workspace containers to targetImageID:
//   - Streams, tasks and keepalive protect running containers (counted in ActiveUsingOld & PendingSleep).
//   - Idle, unprotected containers flush cookies via CDP.CloseBrowser, stop gracefully, and remove the old
//     container shell while preserving the host /config directory intact.
//   - Exited sleeping containers on an older ImageID have their stale container shell removed (preserving /config)
//     so their next wake immediately provisions from targetImageID.
func (p *PoolManager) ReconcileImageUpdate(ctx context.Context, targetImageID string) ImageSyncSummary {
	target := strings.TrimSpace(targetImageID)
	if target != "" {
		p.SetTargetBrowserImageID(target)
	} else {
		target = p.RefreshTargetBrowserImageID(ctx)
	}

	var sum ImageSyncSummary
	if managed, err := p.docker.ListManagedContainers(ctx); err == nil {
		for _, mc := range managed {
			st, iErr := p.docker.InspectContainer(ctx, mc.Name)
			if iErr != nil {
				if errors.Is(iErr, dockerctl.ErrContainerNotFound) {
					continue
				}
				st = dockerctl.ContainerState{
					ID:      mc.ID,
					Name:    mc.Name,
					ImageID: strings.TrimSpace(mc.ImageID),
					Running: strings.EqualFold(strings.TrimSpace(mc.State), "running"),
					Labels:  mc.Labels,
				}
			}
			imgID := strings.TrimSpace(st.ImageID)
			if imgID == "" {
				imgID = strings.TrimSpace(mc.ImageID)
			}
			if target == "" || imgID == "" || imgID == target {
				sum.Total++
				sum.UpToDate++
				continue
			}

			wsID, inst := p.resolveManagedContainerWorkspace(mc)
			var busy bool
			mgrRunning := false
			if inst != nil {
				busy = inst.Manager.inUse()
				mgrRunning = inst.Manager.State() != StateSleeping
			}
			isRunning := st.Running || mgrRunning

			// Strictly never interrupt active user sessions!
			if isRunning && busy {
				sum.Total++
				sum.ActiveUsingOld++
				sum.PendingSleep++
				continue
			}

			if isRunning && wsID.WorkspaceKey != "" {
				if cleanErr := p.cleanupWorkspaceContainer(ctx, wsID, true); cleanErr == nil {
					sum.ReconciledIdle++
				} else {
					sum.Total++
					sum.PendingSleep++
				}
				continue
			}

			// Exited sleeping (or orphan managed) container on old ImageID: remove stale container shell (preserving /config).
			if inst != nil {
				inst.Manager.ResetSleeping()
				inst.setAppLauncher(0, "")
				inst.setContainerMeta(false, "")
			}
			if isRunning {
				stopSec := int(p.cfg.StopTimeout.Seconds())
				if stopSec <= 0 {
					stopSec = 20
				}
				_ = p.docker.StopContainer(ctx, mc.Name, stopSec)
			}
			if rmErr := p.docker.RemoveContainer(ctx, mc.Name, true); rmErr == nil {
				sum.ReconciledIdle++
			} else {
				sum.Total++
				sum.PendingSleep++
			}
		}
		return sum
	}

	workspaces := p.collectKnownWorkspaces(ctx)
	for _, id := range workspaces {
		st, err := p.docker.InspectContainer(ctx, id.ContainerName)
		if err != nil {
			if errors.Is(err, dockerctl.ErrContainerNotFound) {
				continue
			}
			continue
		}
		if target == "" || strings.TrimSpace(st.ImageID) == "" || strings.TrimSpace(st.ImageID) == target {
			sum.Total++
			sum.UpToDate++
			continue
		}

		inst, hasInst := p.Get(id.WorkspaceKey)
		var busy bool
		mgrRunning := false
		if hasInst {
			busy = inst.Manager.inUse()
			mgrRunning = inst.Manager.State() != StateSleeping
		}
		isRunning := st.Running || mgrRunning

		if isRunning && busy {
			sum.Total++
			sum.ActiveUsingOld++
			sum.PendingSleep++
			continue
		}

		if isRunning {
			if cleanErr := p.cleanupWorkspaceContainer(ctx, id, true); cleanErr == nil {
				sum.ReconciledIdle++
			} else {
				sum.Total++
				sum.PendingSleep++
			}
			continue
		}

		if hasInst {
			inst.Manager.ResetSleeping()
			inst.setAppLauncher(0, "")
			inst.setContainerMeta(false, "")
		}
		if rmErr := p.docker.RemoveContainer(ctx, id.ContainerName, true); rmErr == nil {
			sum.ReconciledIdle++
		} else {
			sum.Total++
			sum.PendingSleep++
		}
	}
	return sum
}
