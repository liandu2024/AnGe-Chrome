// Module 1: Overview & Multi-User Workspace Console (views/overview.js)
import { t } from '../i18n.js';

const BASELINE_SHORT_KEYS = {
  admin_cookie: 'ov.secAdminCookie',
  workspace_isolation: 'ov.secWorkspaceIso',
  cdp_shield: 'ov.secCdpShield',
  metadata_block: 'ov.secMetadataBlock',
  aes_seal: 'ov.secAesSeal',
  env_key: 'ov.secEnvKey',
};

function stateLabelText(stateName) {
  switch (stateName) {
    case 'READY':
      return t('ov.stateRunning');
    case 'WAKING':
      return t('ov.stateWaking');
    case 'DRAINING':
      return t('ov.stateDraining');
    case 'ERROR':
      return t('ov.stateError');
    default:
      return t('ov.stateSleeping');
  }
}

export function resolveWorkspaceDisplay(ws) {
  const item = ws || {};
  const ns = item.namespace || '-';
  const uid = item.userId || '-';
  const sourceType = item.sourceType || (item.namespace === 'standalone' ? 'standalone' : '');
  const keyNames = Array.isArray(item.sourceKeyNames) ? item.sourceKeyNames.filter(Boolean) : [];

  let sourceBase = item.sourceLabel || ns;
  let deletedTag = '';
  let extraCount = 0;
  let tooltip = '';
  let sourceText = sourceBase;

  if (sourceType === 'standalone') {
    sourceBase = t('ov.sourceStandalone');
    sourceText = sourceBase;
  } else if (sourceType === 'deleted_key') {
    sourceBase = item.sourceLabel || ns;
    deletedTag = `(${t('ov.sourceDeleted')})`;
    sourceText = `${sourceBase} ${deletedTag}`;
  } else if (keyNames.length > 1) {
    sourceBase = item.sourceLabel || keyNames[0];
    extraCount = keyNames.length - 1;
    sourceText = `${sourceBase} (+${extraCount})`;
    tooltip = t('ov.sharedKeysTooltip', { ns, keys: keyNames.join(', ') });
  } else {
    sourceBase = item.sourceLabel || ns;
    sourceText = sourceBase;
  }

  const userText = item.userLabel || item.userName || uid;
  const displayIdentity = `${sourceText} / ${userText}`;
  const rawKey = item.workspaceKey || `${ns}/${uid}`;

  return {
    sourceType,
    sourceBase,
    deletedTag,
    extraCount,
    sourceText,
    userText,
    displayIdentity,
    rawKey,
    tooltip,
  };
}

export function renderOverviewView(container, ctx) {
  const {
    api,
    icons,
    showToast,
    copyToClipboard,
    confirmModal,
    formatDurationClock,
    formatRelativeTime,
    formatBytes,
    launchCloudBrowser,
    navigateTo,
    updateSidebarStatus,
    setTopbar,
  } = ctx;

  let latestData = null;
  let fetchedAtMs = 0;
  let disposed = false;

  const syncTopbar = (st) => {
    const isErr = st && st.state === 'ERROR';
    setTopbar({
      title: t('nav.overview'),
      meta: (slot) => {
        const pill = document.createElement('span');
        pill.className = isErr ? 'badge err' : 'badge ok';
        const dot = document.createElement('span');
        dot.className = isErr ? 'dot err' : 'dot ok';
        const txt = document.createElement('span');
        txt.textContent = isErr ? t('ov.gatewayAlert') : t('ov.gatewayOk');
        pill.append(dot, txt);
        slot.appendChild(pill);
      },
      actions: [
        {
          id: 'ov-refresh-btn',
          label: t('common.refresh'),
          icon: icons.refresh,
          onClick: () => loadOverview(false, true),
        },
        {
          id: 'ov-launch-btn',
          label: t('ov.openAdminBrowser'),
          trailingIcon: icons.external,
          primary: true,
          onClick: () => launchCloudBrowser('', 'standalone/admin'),
        },
      ],
    });
  };

  syncTopbar(null);

  container.innerHTML = `
    <section class="kpi-bar-4">
      <div class="kpi-cell">
        <div class="kpi-label">${t('ov.kpiSeats')}</div>
        <div class="kpi-val mono" id="ov-pool-active">0 / 2</div>
        <div class="kpi-sub" id="ov-pool-sub">${t('ov.kpiActiveConns', { n: 0 })}</div>
      </div>
      <div class="kpi-cell">
        <div class="kpi-label">${t('ov.kpiWorkspaces')}</div>
        <div class="kpi-val mono" id="ov-ws-total">0</div>
        <div class="kpi-sub" id="ov-default-mode-sub">${t('ov.kpiDefaultMode', { mode: t('mode.immersive') })}</div>
      </div>
      <div class="kpi-cell">
        <div class="kpi-label">${t('ov.kpiAdminDesktop')}</div>
        <div class="kpi-val" id="ov-admin-state">${t('ov.stateSleeping')}</div>
        <div class="kpi-sub mono" id="ov-sleep-countdown">${t('ov.zeroMem')}</div>
      </div>
      <div class="kpi-cell">
        <div class="kpi-label">${t('ov.kpiGatewayKeys')}</div>
        <div class="kpi-val mono" id="ov-gw-mem">-- MiB</div>
        <div class="kpi-sub" id="ov-keys-sub">${t('ov.kpiActiveKeys', { n: 0 })}</div>
      </div>
    </section>

    <section class="quick-strip">
      <div class="quick-strip-left">
        <button type="button" class="btn btn-sm" id="ov-wake-btn">${icons.play}<span>${t('ov.wake')}</span></button>
        <button type="button" class="btn btn-sm" id="ov-keep1h-btn">${icons.clock}<span>${t('ov.keep1h')}</span></button>
        <button type="button" class="btn btn-sm" id="ov-clear-keep-btn" hidden>${t('ov.clearKeep')}</button>
        <button type="button" class="btn btn-sm" id="ov-sleep-btn">${icons.sleep}<span>${t('ov.sleep')}</span></button>
      </div>
      <form class="quick-strip-right" id="ov-quick-open-form">
        <div class="input-group" style="flex:1;min-width:180px;">
          <span class="input-lead-ico">${icons.link}</span>
          <input
            type="url"
            class="input well with-lead mono"
            id="ov-quick-url"
            placeholder="${t('ov.pushPlaceholder')}"
          />
        </div>
        <button type="submit" class="btn btn-sm">${t('ov.pushBg')}</button>
        <button type="button" class="btn btn-sm btn-primary" id="ov-open-and-enter-btn">
          <span>${t('ov.pushAndOpen')}</span>
          ${icons.external}
        </button>
      </form>
    </section>

    <section class="card" style="overflow:hidden;">
      <div class="card-head">
        <h2 class="card-title">${t('ov.kpiWorkspaces')}</h2>
        <span class="ver-pill mono" id="ov-workspaces-count">${t('ov.countUnit', { n: 0 })}</span>
      </div>
      <div class="table-wrap">
        <table class="data-table">
          <thead>
            <tr>
              <th>${t('ov.colWorkspace')}</th>
              <th>${t('ov.colMode')}</th>
              <th>${t('ov.colState')}</th>
              <th>${t('ov.colConns')}</th>
              <th>${t('ov.colIdle')}</th>
              <th style="text-align:right;">${t('ov.colActions')}</th>
            </tr>
          </thead>
          <tbody id="ov-workspaces-tbody">
            <tr><td colspan="6" class="empty-box">${t('ov.loadingWorkspaces')}</td></tr>
          </tbody>
        </table>
      </div>
    </section>

    <section class="card" id="ov-tabs-section" style="overflow:hidden;" hidden>
      <div class="card-head">
        <h2 class="card-title">${t('ov.adminTabsTitle')}</h2>
        <span class="ver-pill mono" id="ov-tabs-count">0</span>
      </div>
      <div id="ov-tabs-body"></div>
    </section>

    <section class="security-strip">
      <div class="security-pills" id="ov-baseline-pills">
        <span class="field-hint" style="margin:0;">${t('ov.loadingSecurity')}</span>
      </div>
      <button type="button" class="topbar-link" id="ov-goto-audit-btn" style="color:var(--accent);font-weight:600;">
        ${t('ov.viewAuditLink')}
      </button>
    </section>
  `;

  const formatWorkspaceCountdown = (st, elapsedSec) => {
    if (!st) return '—';
    const stateName = st.state || 'SLEEPING';
    const idleSec = st.idleTimeoutSec;
    const activeWs = st.activeWs || 0;
    const autoSleepOff = idleSec === 0;

    if (stateName !== 'READY') {
      return '—';
    }
    if (activeWs > 0) {
      return t('ov.idleOnlineKeep');
    }
    if (autoSleepOff) {
      return t('ov.idleAlwaysOn');
    }
    if (st.sleepInSec !== null && st.sleepInSec !== undefined) {
      return formatDurationClock(Math.max(0, st.sleepInSec - elapsedSec));
    }
    return '—';
  };

  const formatAdminSubLine = (st, elapsedSec) => {
    if (!st || st.state === 'SLEEPING' || !st.state) {
      return t('ov.zeroMem');
    }
    if (st.state === 'WAKING') return t('ov.startingContainer');
    if (st.state === 'DRAINING') return t('ov.drainingContainer');
    if (st.state === 'ERROR') return t('ov.clickWakeRetry');
    if ((st.activeWs || 0) > 0) return t('ov.connsOnline', { n: st.activeWs });
    if (st.idleTimeoutSec === 0) return t('ov.idleAlwaysOn');
    if (st.sleepInSec !== null && st.sleepInSec !== undefined) {
      return t('ov.sleepAfter', { clock: formatDurationClock(Math.max(0, st.sleepInSec - elapsedSec)) });
    }
    return t('ov.readyStandby');
  };

  const paintCountdownOnly = () => {
    if (!latestData) return;
    const elapsed = Math.floor((Date.now() - fetchedAtMs) / 1000);

    const adminSub = container.querySelector('#ov-sleep-countdown');
    if (adminSub && latestData.status) {
      adminSub.textContent = formatAdminSubLine(latestData.status, elapsed);
    }

    const workspaces = Array.isArray(latestData.workspaces) ? latestData.workspaces : [];
    workspaces.forEach((ws) => {
      const slug = ws.slug || (ws.workspaceKey === 'standalone/admin' ? 'standalone' : '');
      if (!slug) return;
      const cell = container.querySelector(`[data-ws-countdown="${slug}"]`);
      if (!cell) return;
      const stObj = ws.status || ws;
      cell.textContent = formatWorkspaceCountdown(
        {
          state: ws.state || stObj.state,
          activeWs: ws.activeWs ?? stObj.activeWs,
          idleTimeoutSec: ws.idleTimeoutSec ?? stObj.idleTimeoutSec,
          sleepInSec: ws.sleepInSec !== undefined ? ws.sleepInSec : stObj.sleepInSec,
        },
        elapsed,
      );
    });
  };

  const buildInlineStatus = (stateName) => {
    const wrap = document.createElement('span');
    wrap.style.display = 'inline-flex';
    wrap.style.alignItems = 'center';
    wrap.style.gap = '6px';
    wrap.style.fontSize = '12.5px';
    wrap.style.fontWeight = '500';

    const dot = document.createElement('span');
    dot.className = 'dot';
    if (stateName === 'READY') {
      dot.classList.add('ok');
      wrap.style.color = 'var(--ok)';
    } else if (stateName === 'WAKING' || stateName === 'DRAINING') {
      dot.classList.add('warn');
      wrap.style.color = 'var(--warn)';
    } else if (stateName === 'ERROR') {
      dot.classList.add('err');
      wrap.style.color = 'var(--err)';
    } else {
      wrap.style.color = 'var(--ink-secondary)';
    }

    const txt = document.createElement('span');
    txt.textContent = stateLabelText(stateName);
    wrap.append(dot, txt);
    return wrap;
  };

  const renderWorkspacesTable = (data) => {
    const tbody = container.querySelector('#ov-workspaces-tbody');
    tbody.innerHTML = '';

    const poolEnabled = data.poolEnabled !== undefined
      ? Boolean(data.poolEnabled)
      : Boolean(data.pool && data.pool.enabled);
    const workspaces = Array.isArray(data.workspaces) ? data.workspaces : [];
    container.querySelector('#ov-workspaces-count').textContent = t('ov.countUnit', { n: workspaces.length });

    if (workspaces.length === 0) {
      const tr = document.createElement('tr');
      const td = document.createElement('td');
      td.colSpan = 6;
      td.className = 'empty-box';
      td.textContent = t('ov.emptyWorkspaces');
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }

    const elapsed = Math.floor((Date.now() - fetchedAtMs) / 1000);

    workspaces.forEach((ws) => {
      const tr = document.createElement('tr');
      const st = ws.status || {};
      const stateName = ws.state || st.state || 'SLEEPING';
      const activeWs = ws.activeWs ?? st.activeWs ?? 0;
      const lastActiveAt = ws.lastActiveAt ?? st.lastActiveAt ?? 0;
      const lastError = ws.lastError || st.lastError || '';
      const slug = ws.slug || (ws.workspaceKey === 'standalone/admin' ? 'standalone' : '');
      const disp = resolveWorkspaceDisplay(ws);
      const displayIdentity = disp.displayIdentity;

      const tdId = document.createElement('td');
      tdId.className = 'nowrap';
      const idDiv = document.createElement('div');
      idDiv.style.display = 'inline-flex';
      idDiv.style.alignItems = 'baseline';
      idDiv.style.gap = '5px';
      idDiv.style.fontWeight = '600';
      idDiv.style.color = 'var(--ink)';
      if (disp.tooltip) {
        idDiv.title = disp.tooltip;
      }

      const srcSpan = document.createElement('span');
      srcSpan.textContent = disp.extraCount > 0 ? `${disp.sourceBase} (+${disp.extraCount})` : disp.sourceBase;
      idDiv.appendChild(srcSpan);

      if (disp.deletedTag) {
        const delSpan = document.createElement('span');
        delSpan.textContent = disp.deletedTag;
        delSpan.style.fontWeight = '400';
        delSpan.style.fontSize = '12px';
        delSpan.style.color = 'var(--ink-muted)';
        idDiv.appendChild(delSpan);
      }

      const sepSpan = document.createElement('span');
      sepSpan.textContent = '/';
      sepSpan.style.fontWeight = '400';
      sepSpan.style.color = 'var(--ink-muted)';
      idDiv.appendChild(sepSpan);

      const usrSpan = document.createElement('span');
      usrSpan.textContent = disp.userText;
      idDiv.appendChild(usrSpan);

      const subDiv = document.createElement('div');
      subDiv.className = 'mono';
      subDiv.style.fontSize = '11.5px';
      subDiv.style.color = 'var(--ink-muted)';
      subDiv.style.marginTop = '2px';
      const shortContainer = (ws.containerName || slug || '-').replace(/^ange-chrome-/, '');
      const activeTail = lastActiveAt ? formatRelativeTime(lastActiveAt) : t('ov.neverWoken');
      subDiv.textContent = `${disp.rawKey} · ${shortContainer} · ${activeTail}`;
      tdId.append(idDiv, subDiv);

      const tdMode = document.createElement('td');
      tdMode.className = 'nowrap';
      const modeBadge = document.createElement('span');
      modeBadge.className = ws.uiMode === 'immersive' ? 'badge accent' : 'scope-tag';
      modeBadge.textContent = ws.uiMode === 'immersive' ? t('mode.immersive') : t('mode.standard');
      tdMode.appendChild(modeBadge);

      const tdState = document.createElement('td');
      tdState.className = 'nowrap';
      tdState.appendChild(buildInlineStatus(stateName));
      if (lastError) tdState.title = lastError;

      const tdWs = document.createElement('td');
      tdWs.className = 'mono nowrap tabular-nums';
      tdWs.style.fontWeight = activeWs > 0 ? '600' : '400';
      tdWs.style.color = activeWs > 0 ? 'var(--accent)' : 'var(--ink)';
      tdWs.textContent = String(activeWs);

      const tdCountdown = document.createElement('td');
      tdCountdown.className = 'mono nowrap tabular-nums';
      tdCountdown.style.fontSize = '12.5px';
      tdCountdown.style.color = 'var(--ink-secondary)';
      const cdSpan = document.createElement('span');
      cdSpan.dataset.wsCountdown = slug;
      cdSpan.textContent = formatWorkspaceCountdown(
        {
          state: stateName,
          activeWs,
          idleTimeoutSec: ws.idleTimeoutSec ?? st.idleTimeoutSec,
          sleepInSec: ws.sleepInSec !== undefined ? ws.sleepInSec : st.sleepInSec,
        },
        elapsed,
      );
      tdCountdown.appendChild(cdSpan);

      const tdOps = document.createElement('td');
      tdOps.className = 'nowrap';
      tdOps.style.textAlign = 'right';
      const opsWrap = document.createElement('div');
      opsWrap.style.display = 'inline-flex';
      opsWrap.style.alignItems = 'center';
      opsWrap.style.gap = '4px';

      const wakeBtn = document.createElement('button');
      wakeBtn.type = 'button';
      wakeBtn.className = 'text-act-btn';
      wakeBtn.textContent = t('ov.wake');
      wakeBtn.disabled = !slug || stateName === 'READY' || stateName === 'WAKING';
      wakeBtn.onclick = async () => {
        wakeBtn.disabled = true;
        try {
          await api.wakeWorkspace(slug);
          showToast(t('ov.wakingToast', { id: displayIdentity }), 'ok');
          await loadOverview(true);
        } catch (err) {
          showToast(err.message || t('ov.wakeWsFail'), 'err');
          wakeBtn.disabled = false;
        }
      };

      const sleepBtn = document.createElement('button');
      sleepBtn.type = 'button';
      sleepBtn.className = 'text-act-btn';
      sleepBtn.textContent = t('ov.sleep');
      sleepBtn.disabled = !slug || stateName === 'SLEEPING';
      sleepBtn.onclick = async () => {
        if (activeWs > 0) {
          const ok = await confirmModal({
            title: t('ov.confirmSleepWsTitle'),
            message: t('ov.confirmSleepWsMsg', { id: displayIdentity, n: activeWs }),
            confirmText: t('ov.disconnectAndSleep'),
            danger: true,
          });
          if (!ok) return;
        }
        sleepBtn.disabled = true;
        try {
          await api.sleepWorkspace(slug);
          showToast(t('ov.sleptWsToast', { id: displayIdentity }), 'ok');
          await loadOverview(true);
        } catch (err) {
          showToast(err.message || t('ov.sleepWsFail'), 'err');
          sleepBtn.disabled = false;
        }
      };

      const revokeBtn = document.createElement('button');
      revokeBtn.type = 'button';
      revokeBtn.className = 'text-act-btn';
      revokeBtn.textContent = t('ov.revokeSession');
      revokeBtn.disabled = !slug;
      revokeBtn.onclick = async () => {
        const ok = await confirmModal({
          title: t('ov.confirmRevokeTitle'),
          message: t('ov.confirmRevokeMsg', { id: displayIdentity }),
          confirmText: t('ov.confirmRevokeBtn'),
          danger: true,
        });
        if (!ok) return;
        revokeBtn.disabled = true;
        try {
          const res = await api.revokeWorkspace(slug);
          showToast(t('ov.revokedToast', { n: res.closedWs || 0 }), 'ok');
          await loadOverview(true);
        } catch (err) {
          showToast(err.message || t('ov.revokeFail'), 'err');
        } finally {
          revokeBtn.disabled = false;
        }
      };

      const rebuildBtn = document.createElement('button');
      rebuildBtn.type = 'button';
      rebuildBtn.className = 'text-act-btn danger';
      rebuildBtn.textContent = t('ov.rebuildContainer');
      rebuildBtn.disabled = !slug || !poolEnabled;
      rebuildBtn.title = poolEnabled ? t('ov.rebuildHintPool') : t('ov.rebuildHintSingle');
      rebuildBtn.onclick = async () => {
        const targetName = ws.containerName || slug;
        const ok = await confirmModal({
          title: t('ov.confirmRebuildTitle'),
          message: t('ov.confirmRebuildMsg', { name: targetName }),
          confirmText: t('ov.confirmRebuildBtn'),
          danger: true,
        });
        if (!ok) return;
        rebuildBtn.disabled = true;
        try {
          await api.removeWorkspaceContainer(slug);
          showToast(t('ov.rebuiltToast', { name: targetName }), 'ok');
          await loadOverview(true);
        } catch (err) {
          showToast(err.message || t('ov.rebuildFail'), 'err');
        } finally {
          rebuildBtn.disabled = false;
        }
      };

      const isStandalone = ws.workspaceKey === 'standalone/admin' || slug === 'standalone';
      const deleteBtn = document.createElement('button');
      deleteBtn.type = 'button';
      deleteBtn.className = 'text-act-btn danger';
      deleteBtn.textContent = t('ov.deleteWorkspace');
      deleteBtn.disabled = !slug || isStandalone;
      deleteBtn.title = isStandalone ? t('ov.deleteHintStandalone') : t('ov.deleteHint');
      deleteBtn.onclick = async () => {
        const ok = await confirmModal({
          title: t('ov.confirmDeleteWsTitle'),
          message: t('ov.confirmDeleteWsMsg', { id: displayIdentity }),
          confirmText: t('ov.confirmDeleteWsBtn'),
          danger: true,
        });
        if (!ok) return;
        deleteBtn.disabled = true;
        try {
          await api.deleteWorkspace(slug);
          showToast(t('ov.deletedWsToast', { id: displayIdentity }), 'ok');
          await loadOverview(true);
        } catch (err) {
          showToast(err.message || t('ov.deleteWsFail'), 'err');
          deleteBtn.disabled = false;
        }
      };

      opsWrap.append(wakeBtn, sleepBtn, revokeBtn, rebuildBtn, deleteBtn);
      tdOps.appendChild(opsWrap);

      tr.append(tdId, tdMode, tdState, tdWs, tdCountdown, tdOps);
      tbody.appendChild(tr);
    });
  };

  const renderSnapshot = (data) => {
    const previous = latestData;
    latestData = data;
    fetchedAtMs = Date.now();
    const st = data.status || {};
    const pool = data.pool || {};
    const poolEnabled = data.poolEnabled !== undefined ? Boolean(data.poolEnabled) : Boolean(pool.enabled);
    const activeCount = data.activeCount ?? pool.activeBrowsers ?? 0;
    const maxActive = data.maxActiveBrowsers ?? pool.maxActiveBrowsers ?? 2;
    const defMode = data.defaultUiMode || pool.defaultUiMode || 'immersive';
    const workspaces = Array.isArray(data.workspaces) ? data.workspaces : [];
    const totalWsStreams = pool.totalActiveWs ?? st.activeWs ?? 0;

    syncTopbar(st);
    updateSidebarStatus(st, {
      enabled: poolEnabled,
      activeBrowsers: activeCount,
      maxActiveBrowsers: maxActive,
      totalActiveWs: totalWsStreams,
    });

    container.querySelector('#ov-pool-active').textContent = `${activeCount} / ${maxActive}`;
    container.querySelector('#ov-pool-sub').textContent = poolEnabled
      ? t('ov.kpiActiveConns', { n: totalWsStreams })
      : t('ov.kpiSingleModeConns', { n: totalWsStreams });

    container.querySelector('#ov-ws-total').textContent = String(workspaces.length);
    container.querySelector('#ov-default-mode-sub').textContent = t('ov.kpiDefaultMode', {
      mode: defMode === 'immersive' ? t('mode.immersive') : t('mode.standard'),
    });

    const adminStateEl = container.querySelector('#ov-admin-state');
    adminStateEl.textContent = stateLabelText(st.state);
    adminStateEl.style.color = st.state === 'READY'
      ? 'var(--ok)'
      : (st.state === 'ERROR' ? 'var(--err)' : (st.state === 'WAKING' || st.state === 'DRAINING' ? 'var(--warn)' : 'var(--ink)'));

    const mem = data.gatewayMemory || {};
    container.querySelector('#ov-gw-mem').textContent = formatBytes(mem.allocBytes || 0);
    container.querySelector('#ov-keys-sub').textContent = t('ov.kpiActiveKeys', { n: data.activeKeysCount || 0 });

    const keep1hBtn = container.querySelector('#ov-keep1h-btn');
    const autoSleepOff = st.idleTimeoutSec === 0;
    keep1hBtn.disabled = autoSleepOff;
    keep1hBtn.title = autoSleepOff ? t('ov.keepOffHint') : '';

    const clearKeepBtn = container.querySelector('#ov-clear-keep-btn');
    clearKeepBtn.hidden = autoSleepOff || !st.keepAliveUntil;

    renderWorkspacesTable(data);
    paintCountdownOnly();

    // Report new failures once, keeping historical details on the existing status cells.
    const previousErrors = new Map((previous?.workspaces || []).map((ws) =>
      [ws.workspaceKey || ws.slug, ws.lastError || ws.status?.lastError]));
    const errors = workspaces.filter((ws) => {
      const error = ws.lastError || ws.status?.lastError;
      return error && error !== previousErrors.get(ws.workspaceKey || ws.slug);
    }).map((ws) => `${resolveWorkspaceDisplay(ws).displayIdentity} · ${ws.lastError || ws.status.lastError}`);
    if (errors.length) showToast(errors.join(' / '), 'err');

    // Conditional Admin Browser Tabs Card (only shown when READY and has tabs)
    const tabs = Array.isArray(data.tabs) ? data.tabs : [];
    const tabsSec = container.querySelector('#ov-tabs-section');
    const tabsBody = container.querySelector('#ov-tabs-body');
    tabsBody.innerHTML = '';
    if (st.state === 'READY' && tabs.length > 0) {
      tabsSec.hidden = false;
      container.querySelector('#ov-tabs-count').textContent = t('ov.countUnit', { n: tabs.length });
      const wrap = document.createElement('div');
      wrap.className = 'table-wrap';
      const tbl = document.createElement('table');
      tbl.className = 'data-table';
      tbl.innerHTML = `
        <thead>
          <tr>
            <th>${t('ov.colTitle')}</th>
            <th>${t('ov.colUrl')}</th>
            <th style="text-align:right;">${t('ov.colCopy')}</th>
          </tr>
        </thead>
        <tbody></tbody>
      `;
      const tb = tbl.querySelector('tbody');
      tabs.forEach((tab) => {
        const tr = document.createElement('tr');
        const tdTitle = document.createElement('td');
        tdTitle.style.maxWidth = '260px';
        tdTitle.style.overflow = 'hidden';
        tdTitle.style.textOverflow = 'ellipsis';
        tdTitle.style.whiteSpace = 'nowrap';
        tdTitle.style.fontWeight = '500';
        tdTitle.textContent = tab.title || t('common.untitled');

        const tdUrl = document.createElement('td');
        tdUrl.className = 'mono';
        tdUrl.style.maxWidth = '420px';
        tdUrl.style.overflow = 'hidden';
        tdUrl.style.textOverflow = 'ellipsis';
        tdUrl.style.whiteSpace = 'nowrap';
        tdUrl.style.fontSize = '12px';
        tdUrl.style.color = 'var(--ink-secondary)';
        tdUrl.textContent = tab.url || 'about:blank';

        const tdAct = document.createElement('td');
        tdAct.style.textAlign = 'right';
        const cpBtn = document.createElement('button');
        cpBtn.type = 'button';
        cpBtn.className = 'icon-btn';
        cpBtn.title = t('ov.copyLinkTitle');
        cpBtn.innerHTML = icons.copy;
        cpBtn.onclick = () => copyToClipboard(tab.url || '', t('ov.copiedTabUrl'));
        tdAct.appendChild(cpBtn);

        tr.append(tdTitle, tdUrl, tdAct);
        tb.appendChild(tr);
      });
      wrap.appendChild(tbl);
      tabsBody.appendChild(wrap);
    } else {
      tabsSec.hidden = true;
    }

    // Compact Security Baseline Strip
    const pillsEl = container.querySelector('#ov-baseline-pills');
    pillsEl.innerHTML = '';
    (data.securityBaseline || []).forEach((item) => {
      const pill = document.createElement('span');
      pill.className = item.ok ? 'sec-pill' : 'sec-pill is-warn';
      const labelKey = BASELINE_SHORT_KEYS[item.id];
      const shortText = labelKey ? t(labelKey) : (item.label || '');
      pill.title = item.label || shortText;
      pill.innerHTML = `${item.ok ? icons.checkSimple : icons.alert}<span></span>`;
      pill.querySelector('span').textContent = shortText;
      pillsEl.appendChild(pill);
    });
  };

  const loadOverview = async (silent = false, notifySuccess = false) => {
    try {
      const data = await api.overview();
      if (!disposed) {
        renderSnapshot(data);
        if (notifySuccess) showToast(t('ov.refreshedToast'), 'ok');
      }
    } catch (err) {
      if (!silent && !disposed) {
        showToast(err.message || t('ov.loadFail'), 'err');
      }
    }
  };

  container.querySelector('#ov-goto-audit-btn').onclick = () => navigateTo('audit');

  container.querySelector('#ov-wake-btn').onclick = async () => {
    try {
      await api.wakeBrowser();
      showToast(t('ov.adminWakeSent'), 'ok');
      await loadOverview(true);
    } catch (err) {
      showToast(err.message || t('ov.wakeFail'), 'err');
    }
  };

  container.querySelector('#ov-keep1h-btn').onclick = async () => {
    try {
      await api.keepAlive(60, 'standalone/admin');
      showToast(t('ov.adminKeep1hOk'), 'ok');
      await loadOverview(true);
    } catch (err) {
      showToast(err.message || t('ov.keepFail'), 'err');
    }
  };

  container.querySelector('#ov-clear-keep-btn').onclick = async () => {
    try {
      await api.keepAlive(0, 'standalone/admin');
      showToast(t('ov.clearKeepOk'), 'ok');
      await loadOverview(true);
    } catch (err) {
      showToast(err.message || t('ov.clearKeepFail'), 'err');
    }
  };

  container.querySelector('#ov-sleep-btn').onclick = async () => {
    const activeWs = (latestData && latestData.status && latestData.status.activeWs) || 0;
    if (activeWs > 0) {
      const ok = await confirmModal({
        title: t('ov.confirmSleepAdminTitle'),
        message: t('ov.confirmSleepAdminMsg', { n: activeWs }),
        confirmText: t('ov.disconnectAndSleep'),
        danger: true,
      });
      if (!ok) return;
    }
    try {
      await api.sleepBrowser();
      showToast(t('ov.adminSleptOk'), 'ok');
      await loadOverview(true);
    } catch (err) {
      showToast(err.message || t('ov.sleepFail'), 'err');
    }
  };

  const quickInput = container.querySelector('#ov-quick-url');
  container.querySelector('#ov-quick-open-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const url = quickInput.value.trim();
    if (!url) {
      showToast(t('ov.enterUrlWarn'), 'warn');
      quickInput.focus();
      return;
    }
    try {
      await api.openTab(url, 'standalone/admin');
      showToast(t('ov.urlOpenedOk'), 'ok');
      quickInput.value = '';
      await loadOverview(true);
    } catch (err) {
      showToast(err.message || t('ov.urlOpenFail'), 'err');
    }
  });

  container.querySelector('#ov-open-and-enter-btn').onclick = () => {
    const url = quickInput.value.trim();
    if (!url) {
      showToast(t('ov.enterUrlWarn'), 'warn');
      quickInput.focus();
      return;
    }
    quickInput.value = '';
    launchCloudBrowser(url, 'standalone/admin');
  };

  loadOverview(false);
  const pollId = setInterval(() => {
    if (!document.hidden) loadOverview(true);
  }, 3000);
  const tickId = setInterval(paintCountdownOnly, 1000);

  return () => {
    disposed = true;
    clearInterval(pollId);
    clearInterval(tickId);
  };
}
