// Module 5: Dedicated Security Audit Log View (views/audit.js — #/audit)
import { t } from '../i18n.js';

const PAGE_STEP = 60;

const getCategories = () => [
  { id: 'all', label: t('audit.catAll') },
  { id: 'auth', label: t('audit.catAuth') },
  { id: 'keys', label: t('audit.catKeys') },
  { id: 'workspace', label: t('audit.catWorkspace') },
  { id: 'settings', label: t('audit.catSettings') },
];

const ACTION_META_KEYS = {
  SETUP: { cat: 'auth', key: 'audit.actSetup' },
  PASSWORD_CHANGE: { cat: 'auth', key: 'audit.actPwdChange' },
  ADMIN_LOGIN: { cat: 'auth', key: 'audit.actAdminLogin' },
  ADMIN_LOGIN_FAIL: { cat: 'auth', key: 'audit.actAdminLoginFail', tone: 'err' },
  ADMIN_LOGOUT: { cat: 'auth', key: 'audit.actAdminLogout' },
  STANDALONE_LOGIN: { cat: 'auth', key: 'audit.actStandaloneLogin' },
  STANDALONE_LOGIN_FAIL: { cat: 'auth', key: 'audit.actStandaloneLoginFail', tone: 'err' },

  KEY_CREATE: { cat: 'keys', key: 'audit.actKeyCreate' },
  KEY_UPDATE: { cat: 'keys', key: 'audit.actKeyUpdate' },
  KEY_DELETE: { cat: 'keys', key: 'audit.actKeyDelete', tone: 'err' },
  KEY_REVEAL: { cat: 'keys', key: 'audit.actKeyReveal', tone: 'warn' },
  ENV_KEY_POLICY: { cat: 'keys', key: 'audit.actEnvKeyPolicy' },
  APP_POLICY_UPDATE: { cat: 'keys', key: 'audit.actAppPolicyUpdate' },

  SETTINGS_UPDATE: { cat: 'settings', key: 'audit.actSettingsUpdate' },
  font_uploaded: { cat: 'settings', key: 'audit.actFontUploaded' },
  font_deleted: { cat: 'settings', key: 'audit.actFontDeleted', tone: 'warn' },
  chrome_update_check: { cat: 'settings', key: 'audit.actChromeUpdateCheck' },
  chrome_update_started: { cat: 'settings', key: 'audit.actChromeUpdateStarted' },
  chrome_update_done: { cat: 'settings', key: 'audit.actChromeUpdateDone' },
  chrome_update_failed: { cat: 'settings', key: 'audit.actChromeUpdateFailed', tone: 'err' },
  gateway_update_check: { cat: 'settings', key: 'audit.actGatewayUpdateCheck' },

  TICKET_LAUNCH: { cat: 'workspace', key: 'audit.actTicketLaunch' },
  BROWSER_WAKE: { cat: 'workspace', key: 'audit.actBrowserWake' },
  BROWSER_SLEEP: { cat: 'workspace', key: 'audit.actBrowserSleep' },
  BROWSER_KEEPALIVE: { cat: 'workspace', key: 'audit.actBrowserKeepalive' },
  BROWSER_OPEN: { cat: 'workspace', key: 'audit.actBrowserOpen' },
  WORKSPACE_CLEANUP: { cat: 'workspace', key: 'audit.actWorkspaceCleanup' },
  'session.revoke': { cat: 'workspace', key: 'audit.actSessionRevoke', tone: 'warn' },
  PROBE: { cat: 'workspace', key: 'audit.actProbe' },
};

function classifyAuditEntry(entry) {
  const act = (entry && entry.action) || '';
  if (ACTION_META_KEYS[act]) {
    const def = ACTION_META_KEYS[act];
    return { cat: def.cat, label: t(def.key), tone: def.tone || '' };
  }
  const upper = act.toUpperCase();
  if (upper.includes('KEY') || upper.includes('POLICY')) {
    return { cat: 'keys', label: act, tone: upper.includes('REVEAL') ? 'warn' : '' };
  }
  if (upper.includes('SETTING') || upper.includes('FONT') || upper.includes('UPDATE')) {
    return { cat: 'settings', label: act, tone: upper.includes('FAIL') ? 'err' : '' };
  }
  if (upper.includes('LOGIN') || upper.includes('LOGOUT') || upper.includes('PASSWORD') || upper.includes('SETUP')) {
    return { cat: 'auth', label: act, tone: upper.includes('FAIL') ? 'err' : '' };
  }
  return { cat: 'workspace', label: act || t('audit.actFallback') };
}

function categoryLabel(catId) {
  const found = getCategories().find((c) => c.id === catId);
  return found ? found.label : t('audit.catWorkspace');
}

export function renderAuditView(container, ctx) {
  const {
    api,
    icons,
    showToast,
    formatDateTime,
    setTopbar,
  } = ctx;

  let disposed = false;
  let loading = true;
  let loadError = '';
  let allItems = [];
  let activeCat = 'all';
  let searchQuery = '';
  let visibleLimit = PAGE_STEP;

  const getFilteredItems = () => {
    const q = searchQuery.toLowerCase();
    return allItems.filter((item) => {
      const meta = classifyAuditEntry(item);
      if (activeCat !== 'all' && meta.cat !== activeCat) return false;
      if (!q) return true;
      const catName = categoryLabel(meta.cat);
      const hay = `${item.actor || ''} ${item.action || ''} ${meta.label || ''} ${catName} ${item.ip || ''} ${item.detail || ''}`.toLowerCase();
      return hay.includes(q);
    });
  };

  const syncTopbar = (filteredCount) => {
    const badgeText = activeCat === 'all' && !searchQuery
      ? t('audit.totalCount', { total: allItems.length })
      : t('audit.filteredCount', { filtered: filteredCount, total: allItems.length });

    setTopbar({
      title: t('nav.audit'),
      meta: (slot) => {
        const pill = document.createElement('span');
        pill.className = 'badge mono tabular-nums';
        pill.textContent = loading ? t('audit.loadingPill') : badgeText;
        slot.appendChild(pill);
      },
      actions: [
        {
          id: 'audit-export-btn',
          label: t('audit.exportJson'),
          icon: icons.download,
          disabled: loading || filteredCount === 0,
          onClick: () => exportFilteredJSON(),
        },
        {
          id: 'audit-refresh-btn',
          label: t('common.refresh'),
          icon: icons.refresh,
          primary: true,
          disabled: loading,
          onClick: () => fetchAudit(false),
        },
      ],
    });
  };

  const exportFilteredJSON = () => {
    const items = getFilteredItems();
    if (items.length === 0) {
      showToast(t('audit.exportEmptyWarn'), 'warn');
      return;
    }
    const payload = {
      exportedAt: new Date().toISOString(),
      filterCategory: activeCat,
      searchQuery,
      count: items.length,
      items: items.map((a) => {
        const meta = classifyAuditEntry(a);
        return {
          id: a.id,
          timestamp: a.timestamp,
          timeFormatted: formatDateTime(a.timestamp),
          actor: a.actor,
          category: meta.cat,
          categoryLabel: categoryLabel(meta.cat),
          action: a.action,
          eventLabel: meta.label,
          ip: a.ip,
          detail: a.detail,
        };
      }),
    };
    const now = new Date();
    const pad = (n) => String(n).padStart(2, '0');
    const stamp = `${now.getFullYear()}${pad(now.getMonth() + 1)}${pad(now.getDate())}-${pad(now.getHours())}${pad(now.getMinutes())}${pad(now.getSeconds())}`;
    const blob = new Blob([JSON.stringify(payload, null, 2)], { type: 'application/json;charset=utf-8' });
    const blobUrl = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = blobUrl;
    a.download = `ange-chrome-audit-${stamp}.json`;
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    setTimeout(() => URL.revokeObjectURL(blobUrl), 1500);
    showToast(t('audit.exportedToast', { n: items.length }), 'ok');
  };

  container.innerHTML = `
    <div style="display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:12px;">
      <div class="filter-pills" id="audit-cat-pills" role="tablist" aria-label="${t('audit.filterAria')}"></div>
      <div class="input-group" style="max-width:290px;">
        <span class="input-lead-ico">${icons.search}</span>
        <input type="text" class="input with-lead" id="audit-search" placeholder="${t('audit.searchPlaceholder')}" />
      </div>
    </div>

    <section class="card" style="overflow:hidden;">
      <div class="table-wrap">
        <table class="data-table">
          <thead>
            <tr>
              <th>${t('audit.colTime')}</th>
              <th>${t('audit.colActor')}</th>
              <th>${t('audit.colCategory')}</th>
              <th>${t('audit.colEvent')}</th>
              <th>${t('audit.colIp')}</th>
              <th>${t('audit.colDetail')}</th>
            </tr>
          </thead>
          <tbody id="audit-tbody"></tbody>
        </table>
      </div>
      <div id="audit-foot" style="padding:12px var(--card-pad-x);background:var(--surface-well);border-top:1px solid var(--border);display:flex;align-items:center;justify-content:space-between;gap:10px;font-size:12px;color:var(--ink-secondary);" hidden>
        <span class="tabular-nums" id="audit-foot-text"></span>
        <button type="button" class="text-act-btn" id="audit-more-btn" style="color:var(--accent);font-weight:600;">${t('audit.loadMore')}</button>
      </div>
    </section>
  `;

  const pillsWrap = container.querySelector('#audit-cat-pills');
  getCategories().forEach((cat) => {
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = cat.id === activeCat ? 'filter-pill is-active' : 'filter-pill';
    btn.dataset.cat = cat.id;
    btn.textContent = cat.label;
    btn.onclick = () => {
      activeCat = cat.id;
      visibleLimit = PAGE_STEP;
      paintFilterPills();
      paintTable();
    };
    pillsWrap.appendChild(btn);
  });

  const paintFilterPills = () => {
    pillsWrap.querySelectorAll('.filter-pill').forEach((b) => {
      b.classList.toggle('is-active', b.dataset.cat === activeCat);
    });
  };

  const paintTable = () => {
    const tbody = container.querySelector('#audit-tbody');
    const foot = container.querySelector('#audit-foot');
    const footText = container.querySelector('#audit-foot-text');
    const moreBtn = container.querySelector('#audit-more-btn');
    tbody.innerHTML = '';

    const filtered = getFilteredItems();
    syncTopbar(filtered.length);

    if (loading) {
      foot.hidden = true;
      const tr = document.createElement('tr');
      const td = document.createElement('td');
      td.colSpan = 6;
      td.className = 'empty-box';
      td.textContent = t('audit.loadingBox');
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }

    if (loadError) {
      foot.hidden = true;
      const tr = document.createElement('tr');
      const td = document.createElement('td');
      td.colSpan = 6;
      td.className = 'empty-box';
      const msg = document.createElement('div');
      msg.style.marginBottom = '10px';
      msg.style.color = 'var(--err)';
      msg.textContent = loadError;
      const retryBtn = document.createElement('button');
      retryBtn.type = 'button';
      retryBtn.className = 'btn btn-sm';
      retryBtn.innerHTML = `${icons.refresh}<span></span>`;
      retryBtn.querySelector('span').textContent = t('audit.retryLoad');
      retryBtn.onclick = () => fetchAudit(false);
      td.append(msg, retryBtn);
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }

    if (filtered.length === 0) {
      foot.hidden = true;
      const tr = document.createElement('tr');
      const td = document.createElement('td');
      td.colSpan = 6;
      td.className = 'empty-box';
      td.textContent = allItems.length === 0 ? t('audit.emptyAll') : t('audit.emptyFiltered');
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }

    const slice = filtered.slice(0, visibleLimit);
    slice.forEach((a) => {
      const meta = classifyAuditEntry(a);
      const tr = document.createElement('tr');

      const tdTime = document.createElement('td');
      tdTime.className = 'mono nowrap tabular-nums';
      tdTime.style.fontSize = '12.5px';
      tdTime.style.color = 'var(--ink-secondary)';
      tdTime.textContent = formatDateTime(a.timestamp);

      const tdActor = document.createElement('td');
      tdActor.className = 'mono nowrap';
      tdActor.style.fontSize = '12.5px';
      tdActor.style.color = 'var(--ink)';
      tdActor.textContent = a.actor || '-';

      const tdCat = document.createElement('td');
      tdCat.className = 'nowrap';
      const catTag = document.createElement('span');
      catTag.className = meta.cat === 'keys' || meta.cat === 'workspace' ? 'badge accent' : 'scope-tag';
      catTag.textContent = categoryLabel(meta.cat);
      tdCat.appendChild(catTag);

      const tdEvent = document.createElement('td');
      tdEvent.className = 'nowrap';
      const evSpan = document.createElement('span');
      evSpan.style.fontWeight = '500';
      if (meta.tone === 'err') evSpan.style.color = 'var(--err)';
      else if (meta.tone === 'warn') evSpan.style.color = 'var(--warn)';
      else evSpan.style.color = 'var(--ink)';
      evSpan.textContent = meta.label || a.action || '-';
      evSpan.title = a.action || '';
      tdEvent.appendChild(evSpan);

      const tdIp = document.createElement('td');
      tdIp.className = 'mono nowrap tabular-nums';
      tdIp.style.fontSize = '12.5px';
      tdIp.style.color = 'var(--ink-secondary)';
      tdIp.textContent = a.ip || '-';

      const tdDetail = document.createElement('td');
      tdDetail.style.fontSize = '12.5px';
      tdDetail.style.color = 'var(--ink-secondary)';
      tdDetail.textContent = a.detail || '-';

      tr.append(tdTime, tdActor, tdCat, tdEvent, tdIp, tdDetail);
      tbody.appendChild(tr);
    });

    foot.hidden = false;
    footText.textContent = t('audit.footSummary', { shown: slice.length, filtered: filtered.length });
    moreBtn.hidden = slice.length >= filtered.length;
  };

  container.querySelector('#audit-search').addEventListener('input', (e) => {
    searchQuery = e.target.value.trim();
    visibleLimit = PAGE_STEP;
    paintTable();
  });

  container.querySelector('#audit-more-btn').onclick = () => {
    visibleLimit += PAGE_STEP;
    paintTable();
  };

  const fetchAudit = async (silent = true) => {
    loading = true;
    loadError = '';
    paintTable();
    try {
      const data = await api.listAudit('all', 500);
      if (disposed) return;
      allItems = Array.isArray(data.items) ? data.items : [];
      loading = false;
      paintTable();
      if (!silent) showToast(t('audit.refreshedToast'), 'ok');
    } catch (err) {
      if (disposed) return;
      loading = false;
      loadError = err.message || t('audit.loadFail');
      paintTable();
      if (!silent) showToast(loadError, 'err');
    }
  };

  fetchAudit(true);

  return () => {
    disposed = true;
  };
}
