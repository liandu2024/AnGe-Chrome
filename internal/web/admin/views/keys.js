import { t, translatePolicyBadge } from '../i18n.js';

// Module 2: API Keys Management, Namespace Isolation, Audited Eye-Reveal & Integration Snippets (views/keys.js)

const ENV_KEY_ID = '__env__';
const DEFAULT_API_KEY_LENGTH = 47;
const NAMESPACE_RE = /^[a-z0-9][a-z0-9._-]{0,31}$/;

export function buildExactMaskedSecret(prefix, suffix, masked, secretLength) {
  const totalLen = Number(secretLength) > 0 ? Math.floor(Number(secretLength)) : DEFAULT_API_KEY_LENGTH;
  let p = typeof prefix === 'string' ? prefix : '';
  let sf = typeof suffix === 'string' ? suffix : '';
  if (!p && typeof masked === 'string' && masked.includes('•')) {
    const firstDot = masked.indexOf('•');
    const lastDot = masked.lastIndexOf('•');
    p = masked.slice(0, firstDot);
    sf = masked.slice(lastDot + 1);
  }
  if (p.length + sf.length >= totalLen) {
    if (totalLen <= 2) {
      p = '';
      sf = '';
    } else {
      const keepP = Math.min(p.length, Math.floor((totalLen - 1) / 2));
      const keepS = Math.min(sf.length, totalLen - 1 - keepP);
      p = p.slice(0, keepP);
      sf = keepS > 0 ? sf.slice(-keepS) : '';
    }
  }
  const hiddenCount = Math.max(1, totalLen - p.length - sf.length);
  return {
    prefix: p,
    suffix: sf,
    hiddenCount,
    totalLen: p.length + hiddenCount + sf.length,
    text: p + '•'.repeat(hiddenCount) + sf,
  };
}

// formatServiceBaseUrl resolves the service root URL displayed on each API key row and integration snippet.
// Parameter order is preserved for backward compatibility:
//   - currentOrigin (e.g. window.location.origin) ALWAYS takes first priority whenever non-empty,
//     so accessing /admin via any reachable IP, domain, or non-standard port stays 100% synced with the address bar.
//   - configuredPublicUrl (ANGE_CHROME_PUBLIC_URL) is used only as a fallback when currentOrigin is empty.
export function formatServiceBaseUrl(configuredPublicUrl, currentOrigin = '') {
  const current = typeof currentOrigin === 'string' ? currentOrigin.trim().replace(/\/+$/, '') : '';
  if (current && current !== 'null') {
    return current;
  }
  const configured = typeof configuredPublicUrl === 'string' ? configuredPublicUrl.trim().replace(/\/+$/, '') : '';
  return configured;
}

export function resolveSnippetEndpointMeta(baseUrl, fallbackOrigin = '', fallbackHost = '') {
  const cleanFallbackOrigin = String(fallbackOrigin || '').trim().replace(/\/+$/, '');
  const cleanFallbackHost = String(fallbackHost || '').trim();
  const candidate = String(baseUrl || '').trim().replace(/\/+$/, '');
  if (candidate) {
    try {
      const parsed = new URL(candidate);
      if ((parsed.protocol === 'http:' || parsed.protocol === 'https:') && parsed.host) {
        const pathPrefix = parsed.pathname && parsed.pathname !== '/'
          ? parsed.pathname.replace(/\/+$/, '')
          : '';
        return {
          origin: `${parsed.origin}${pathPrefix}`,
          host: parsed.host,
        };
      }
    } catch (_) {}
  }
  return {
    origin: cleanFallbackOrigin,
    host: cleanFallbackHost,
  };
}

const getPresets = () => [
  {
    id: 'panel',
    title: t('keys.presetPanelTitle'),
    sub: t('keys.presetPanelSub'),
    scopes: ['browser:read', 'browser:launch', 'browser:control', 'browser:probe'],
    caller: 'ange-panel',
  },
  {
    id: 'openbox',
    title: t('keys.presetOpenboxTitle'),
    sub: t('keys.presetOpenboxSub'),
    scopes: ['browser:read', 'browser:probe', 'browser:launch'],
    caller: 'open-box',
  },
  {
    id: 'monitor',
    title: t('keys.presetMonitorTitle'),
    sub: t('keys.presetMonitorSub'),
    scopes: ['browser:read'],
    caller: 'monitor',
  },
];

const getScopeMeta = () => [
  { id: 'browser:read', short: 'read', desc: 'GET /api/v1/health, /status, /tabs' },
  { id: 'browser:launch', short: 'launch', desc: 'POST /api/v1/tickets, /open, /sessions/revoke' },
  { id: 'browser:control', short: 'control', desc: 'POST /api/v1/wake, /sleep, /keepalive' },
  { id: 'browser:probe', short: 'probe', desc: t('keys.scopeProbeDesc') },
];

function validateNamespaceInput(raw) {
  const ns = (raw || '').trim().toLowerCase();
  if (!ns) return { ok: true, value: '' };
  if (ns === 'standalone') {
    return { ok: false, message: t('keys.nsReserved') };
  }
  if (!NAMESPACE_RE.test(ns)) {
    return { ok: false, message: t('keys.nsInvalid') };
  }
  return { ok: true, value: ns };
}

export function renderKeysView(container, ctx) {
  const {
    api,
    icons,
    showToast,
    copyToClipboard,
    confirmModal,
    openModal,
    closeModal,
    formatRelativeTime,
    setTopbar,
    navigateTo,
  } = ctx;

  let disposed = false;
  let allKeys = [];
  let envKey = null;
  let filterMode = 'all';
  let searchQuery = '';
  let selectedKey = null;
  let snippetTab = 'panel';
  let configuredPublicUrl = (ctx.bootstrap && typeof ctx.bootstrap.publicUrl === 'string')
    ? ctx.bootstrap.publicUrl.trim()
    : '';

  const resolveServiceBaseUrl = () => formatServiceBaseUrl(
    configuredPublicUrl,
    (typeof window !== 'undefined' && window.location && typeof window.location.origin === 'string')
      ? window.location.origin
      : '',
  );

  // Map<id, { plain: string, expiresAtMs: number }>
  const revealedMap = new Map();

  const clearAllRevealed = () => {
    revealedMap.clear();
  };

  const countActiveKeys = () => {
    let active = allKeys.filter((k) => k.enabled && !k.expired).length;
    if (envKey && envKey.configured && !envKey.ignored) active += 1;
    return active;
  };

  const syncTopbar = () => {
    const activeCount = countActiveKeys();
    setTopbar({
      title: t('nav.keys'),
      meta: (slot) => {
        const pill = document.createElement('span');
        pill.className = 'badge accent tabular-nums';
        pill.textContent = t('keys.activePill', { n: activeCount });
        slot.appendChild(pill);
      },
      actions: [
        {
          id: 'keys-create-btn',
          label: t('keys.createBtn'),
          icon: icons.plus,
          primary: true,
          onClick: () => openCreateKeyModal(),
        },
      ],
    });
  };

  container.innerHTML = `
    <div style="display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:12px;">
      <div class="seg-group" id="keys-filter-group" role="group" aria-label="${t('keys.filterAria')}">
        <button type="button" class="seg-btn is-active" data-filter="all">${t('keys.filterAll', { n: 0 })}</button>
        <button type="button" class="seg-btn" data-filter="active">${t('keys.filterActive', { n: 0 })}</button>
        <button type="button" class="seg-btn" data-filter="disabled">${t('keys.filterDisabled', { n: 0 })}</button>
      </div>
      <div class="input-group" style="max-width:300px;">
        <span class="input-lead-ico">${icons.search}</span>
        <input type="text" class="input with-lead" id="keys-search" placeholder="${t('keys.searchPlaceholder')}" />
      </div>
    </div>

    <section class="card" style="overflow:hidden;">
      <div class="table-wrap">
        <table class="data-table">
          <thead>
            <tr>
              <th>${t('keys.colNameNs')}</th>
              <th>${t('keys.colPolicy')}</th>
              <th>${t('keys.colScopes')}</th>
              <th>${t('keys.colLastUsed')}</th>
              <th style="text-align:right;">${t('keys.colActions')}</th>
            </tr>
          </thead>
          <tbody id="keys-tbody">
            <tr><td colspan="5" class="empty-box">${t('keys.loadingList')}</td></tr>
          </tbody>
        </table>
      </div>
    </section>

    <section class="card" style="overflow:hidden;">
      <div class="card-head" style="background:var(--surface-well);">
        <div style="display:flex;flex-wrap:wrap;align-items:center;gap:10px;">
          <div class="seg-group" id="snippet-tabs" role="tablist">
            <button type="button" class="seg-btn is-active" data-tab="panel">AnGe-Panel</button>
            <button type="button" class="seg-btn" data-tab="openbox">Open-Box</button>
            <button type="button" class="seg-btn" data-tab="curl">cURL</button>
          </div>
          <span class="mono" style="font-size:11.5px;color:var(--ink-muted);" id="snippet-key-label"></span>
        </div>
        <div style="display:flex;align-items:center;gap:6px;">
          <button type="button" class="btn btn-sm" id="snippet-copy-masked">
            ${icons.copy}
            <span>${t('keys.copyCode')}</span>
          </button>
          <button type="button" class="btn btn-sm btn-primary" id="snippet-copy-real" hidden>
            ${icons.key}
            <span>${t('keys.copyWithRealKey')}</span>
          </button>
        </div>
      </div>
      <div class="card-pad">
        <pre class="code-well mono" id="snippet-pre"></pre>
      </div>
    </section>
  `;

  syncTopbar();

  const buildSnippetText = (tokenValue) => {
    const fallbackOrigin = (typeof window !== 'undefined' && window.location && window.location.origin) || '';
    const fallbackHost = (typeof window !== 'undefined' && window.location && window.location.host) || '';
    const { origin, host } = resolveSnippetEndpointMeta(resolveServiceBaseUrl(), fallbackOrigin, fallbackHost);
    const tok = tokenValue || (selectedKey ? selectedKey.masked : 'agc_your_api_key_here');

    if (snippetTab === 'panel') {
      return `POST /api/v1/tickets HTTP/1.1
Host: ${host}
Authorization: Bearer ${tok}
Content-Type: application/json

{
  "targetUrl": "https://www.google.com",
  "userId": "u_1001",
  "userName": "Admin",
  "uiMode": "immersive",
  "wakeNow": true,
  "keepAliveMin": 60
}`;
    }
    if (snippetTab === 'openbox') {
      return `POST /api/v1/probe HTTP/1.1
Host: ${host}
Authorization: Bearer ${tok}
Content-Type: application/json

{
  "url": "https://www.google.com",
  "userId": "node-diag",
  "waitMs": 1500,
  "timeoutMs": 20000,
  "screenshot": true
}`;
    }
    return `curl -fsSL -X POST "${origin}/api/v1/tickets" \\
  -H "Authorization: Bearer ${tok}" \\
  -H "Content-Type: application/json" \\
  -d '{"targetUrl":"https://www.google.com","userId":"cli-admin","wakeNow":true}'

curl -fsSL -X POST "${origin}/api/v1/probe" \\
  -H "Authorization: Bearer ${tok}" \\
  -H "Content-Type: application/json" \\
  -d '{"url":"https://www.google.com","userId":"cli-admin","waitMs":1500,"screenshot":false}'`;
  };

  const renderSnippet = () => {
    const labelEl = container.querySelector('#snippet-key-label');
    const copyRealBtn = container.querySelector('#snippet-copy-real');
    if (selectedKey) {
      labelEl.textContent = selectedKey.name;
      copyRealBtn.hidden = selectedKey.sealState === 'unreadable';
    } else {
      labelEl.textContent = '';
      copyRealBtn.hidden = true;
    }
    const rev = selectedKey && revealedMap.get(selectedKey.id);
    container.querySelector('#snippet-pre').textContent = buildSnippetText(rev ? rev.plain : '');
  };

  const doRevealAndMaybeCopy = async (id, name, mode) => {
    try {
      const res = await api.revealKey(id, mode);
      const ttlSec = res.maskAfterSec || 30;
      if (mode === 'view') {
        revealedMap.set(id, {
          plain: res.key,
          expiresAtMs: Date.now() + ttlSec * 1000,
        });
        renderTable();
        renderSnippet();
        showToast(t('keys.revealedToast', { sec: ttlSec }), 'ok');
      } else {
        await copyToClipboard(res.key, t('keys.copiedKeyToast', { name }));
      }
      return res.key;
    } catch (err) {
      showToast(err.message || t('keys.revealFail'), 'err');
      return '';
    }
  };

  const bindKeyRowPairHover = (trMeta, trSecret) => {
    const setHover = (on) => {
      trMeta.classList.toggle('is-group-hover', on);
      trSecret.classList.toggle('is-group-hover', on);
    };
    trMeta.addEventListener('mouseenter', () => setHover(true));
    trMeta.addEventListener('mouseleave', () => setHover(false));
    trSecret.addEventListener('mouseenter', () => setHover(true));
    trSecret.addEventListener('mouseleave', () => setHover(false));
  };

  const buildSecretRowCell = ({ id, name, prefix, suffix, masked, secretLength, sealState }) => {
    const td = document.createElement('td');
    td.colSpan = 5;
    td.className = 'key-secret-cell';

    const credRow = document.createElement('div');
    credRow.className = 'key-cred-row';

    const serviceUrl = resolveServiceBaseUrl();
    const urlLine = document.createElement('div');
    urlLine.className = 'secret-line';

    const urlPrefix = document.createElement('span');
    urlPrefix.className = 'cred-prefix';
    urlPrefix.textContent = t('keys.urlPrefix');

    const urlCode = document.createElement('code');
    urlCode.className = 'secret-code mono';
    urlCode.textContent = serviceUrl;

    const urlCopyBtn = document.createElement('button');
    urlCopyBtn.type = 'button';
    urlCopyBtn.className = 'icon-btn';
    urlCopyBtn.style.width = '24px';
    urlCopyBtn.style.height = '24px';
    urlCopyBtn.innerHTML = icons.copy;
    urlCopyBtn.title = t('keys.copyUrlTitle');
    urlCopyBtn.setAttribute('aria-label', `${name}: ${t('keys.copyUrlTitle')}`);
    urlCopyBtn.onclick = (e) => {
      e.stopPropagation();
      copyToClipboard(serviceUrl, t('keys.copiedUrlToast'));
    };

    urlLine.append(urlPrefix, urlCode, urlCopyBtn);

    const rev = revealedMap.get(id);
    const isRevealed = Boolean(rev && rev.expiresAtMs > Date.now());
    const unreadable = sealState === 'unreadable';
    const maskInfo = buildExactMaskedSecret(prefix, suffix, masked, secretLength);

    const line = document.createElement('div');
    line.className = isRevealed ? 'secret-line is-revealed' : 'secret-line';

    const keyPrefix = document.createElement('span');
    keyPrefix.className = 'cred-prefix';
    keyPrefix.textContent = t('keys.apiKeyPrefix');
    line.appendChild(keyPrefix);

    const code = document.createElement('code');
    code.className = 'secret-code mono';
    if (isRevealed) {
      const plainText = rev.plain || '';
      code.style.minWidth = `${plainText.length || maskInfo.totalLen}ch`;
      code.textContent = plainText;
    } else {
      code.style.minWidth = `${maskInfo.totalLen}ch`;
      const frag = document.createDocumentFragment();
      if (maskInfo.prefix) {
        frag.appendChild(document.createTextNode(maskInfo.prefix));
      }
      for (let i = 0; i < maskInfo.hiddenCount; i++) {
        const dot = document.createElement('span');
        dot.className = 'secret-dot';
        dot.textContent = '•';
        frag.appendChild(dot);
      }
      if (maskInfo.suffix) {
        frag.appendChild(document.createTextNode(maskInfo.suffix));
      }
      code.appendChild(frag);
    }
    line.appendChild(code);

    const eyeBtn = document.createElement('button');
    eyeBtn.type = 'button';
    eyeBtn.className = 'icon-btn';
    eyeBtn.style.width = '24px';
    eyeBtn.style.height = '24px';
    if (unreadable) {
      eyeBtn.disabled = true;
      eyeBtn.title = t('keys.eyeUnreadable');
      eyeBtn.innerHTML = icons.eyeOff;
    } else if (isRevealed) {
      eyeBtn.title = t('keys.eyeHide');
      eyeBtn.innerHTML = icons.eyeOff;
      eyeBtn.onclick = (e) => {
        e.stopPropagation();
        revealedMap.delete(id);
        renderTable();
        renderSnippet();
      };
    } else {
      eyeBtn.title = t('keys.eyeView');
      eyeBtn.innerHTML = icons.eye;
      eyeBtn.onclick = (e) => {
        e.stopPropagation();
        doRevealAndMaybeCopy(id, name, 'view');
      };
    }
    eyeBtn.setAttribute('aria-label', `${name}: ${eyeBtn.title}`);

    const copyBtn = document.createElement('button');
    copyBtn.type = 'button';
    copyBtn.className = 'icon-btn';
    copyBtn.style.width = '24px';
    copyBtn.style.height = '24px';
    copyBtn.innerHTML = icons.copy;
    if (unreadable) {
      copyBtn.disabled = true;
      copyBtn.title = t('keys.copyUnreadable');
    } else {
      copyBtn.title = t('keys.copyKeyTitle');
      copyBtn.onclick = (e) => {
        e.stopPropagation();
        const cur = revealedMap.get(id);
        if (cur && cur.expiresAtMs > Date.now()) {
          copyToClipboard(cur.plain, t('keys.copiedKeyToast', { name }));
        } else {
          doRevealAndMaybeCopy(id, name, 'copy');
        }
      };
    }
    copyBtn.setAttribute('aria-label', `${name}: ${copyBtn.title}`);

    line.append(eyeBtn, copyBtn);

    if (isRevealed) {
      const remSec = Math.max(1, Math.ceil((rev.expiresAtMs - Date.now()) / 1000));
      const badge = document.createElement('span');
      badge.className = 'countdown-pill mono';
      badge.dataset.countdownFor = id;
      badge.textContent = `${remSec}s`;
      line.appendChild(badge);
    }

    credRow.append(urlLine, line);
    td.appendChild(credRow);
    return td;
  };

  const updateFilterCounts = () => {
    let total = allKeys.length;
    let active = allKeys.filter((k) => k.enabled && !k.expired).length;
    let disabled = allKeys.filter((k) => !k.enabled || k.expired).length;
    if (envKey && envKey.configured) {
      total += 1;
      if (!envKey.ignored) active += 1;
      else disabled += 1;
    }
    const labels = {
      all: t('keys.filterAll', { n: total }),
      active: t('keys.filterActive', { n: active }),
      disabled: t('keys.filterDisabled', { n: disabled }),
    };
    container.querySelectorAll('#keys-filter-group .seg-btn').forEach((b) => {
      b.textContent = labels[b.dataset.filter] || b.textContent;
      b.classList.toggle('is-active', b.dataset.filter === filterMode);
    });
    syncTopbar();
  };

  const openEditKeyModal = (keyItem) => {
    openModal((dialog) => {
      const selectedScopes = new Set(keyItem.scopes || []);

      dialog.innerHTML = `
        <div class="modal-head">
          <h3 class="modal-title">${t('keys.editTitle')}</h3>
          <button type="button" class="icon-btn" data-close aria-label="${t('common.close')}">${icons.close}</button>
        </div>
        <form id="edit-key-form" class="modal-form">
          <div class="modal-body modal-body-stack">
            <div class="field">
              <label class="field-label" for="ek-name">${t('keys.fieldName')}</label>
              <input class="input" id="ek-name" type="text" maxlength="64" required />
            </div>
            <div class="field">
              <label class="field-label" for="ek-namespace">${t('keys.fieldNsOpt')}</label>
              <input class="input mono" id="ek-namespace" type="text" maxlength="32" placeholder="${t('keys.editNsPlaceholder')}" />
              <p class="field-hint">${t('keys.editNsHint')}</p>
            </div>
            <div class="field">
              <label class="field-label" for="ek-caller">${t('keys.fieldCallerOpt')}</label>
              <input class="input mono" id="ek-caller" type="text" maxlength="64" placeholder="${t('keys.callerPlaceholder')}" />
            </div>
            <div class="field">
              <span class="field-label">${t('keys.fieldScopes')}</span>
              <div id="ek-scopes" style="display:flex;flex-direction:column;gap:7px;padding:10px 12px;border-radius:var(--r-sm);background:var(--surface-well);border:1px solid var(--border);"></div>
            </div>
          </div>
          <div class="modal-foot">
            <button type="button" class="btn" data-cancel>${t('common.cancel')}</button>
            <button type="submit" class="btn btn-primary">${icons.save}<span>${t('common.save')}</span></button>
          </div>
        </form>
      `;

      const nameInput = dialog.querySelector('#ek-name');
      const nsInput = dialog.querySelector('#ek-namespace');
      const callerInput = dialog.querySelector('#ek-caller');
      const scopesBox = dialog.querySelector('#ek-scopes');

      nameInput.value = keyItem.name || '';
      nsInput.value = keyItem.namespace || '';
      callerInput.value = keyItem.caller || '';

      getScopeMeta().forEach((sm) => {
        const lbl = document.createElement('label');
        lbl.style.display = 'flex';
        lbl.style.alignItems = 'center';
        lbl.style.justifyContent = 'space-between';
        lbl.style.gap = '10px';
        lbl.style.cursor = 'pointer';
        lbl.style.fontSize = '12.5px';

        const left = document.createElement('span');
        left.style.display = 'inline-flex';
        left.style.alignItems = 'center';
        left.style.gap = '8px';

        const cb = document.createElement('input');
        cb.type = 'checkbox';
        cb.checked = selectedScopes.has(sm.id);
        cb.onchange = () => {
          if (cb.checked) selectedScopes.add(sm.id);
          else selectedScopes.delete(sm.id);
        };

        const code = document.createElement('code');
        code.className = 'mono';
        code.style.fontWeight = '600';
        code.textContent = sm.id;
        left.append(cb, code);

        const desc = document.createElement('span');
        desc.className = 'mono';
        desc.style.fontSize = '11px';
        desc.style.color = 'var(--ink-muted)';
        desc.textContent = sm.desc;

        lbl.append(left, desc);
        scopesBox.appendChild(lbl);
      });

      dialog.querySelector('[data-close]').onclick = closeModal;
      dialog.querySelector('[data-cancel]').onclick = closeModal;
      nsInput.focus();

      dialog.querySelector('#edit-key-form').addEventListener('submit', async (e) => {
        e.preventDefault();
        const name = nameInput.value.trim();
        const caller = callerInput.value.trim();
        const nsCheck = validateNamespaceInput(nsInput.value);
        if (!name) {
          showToast(t('keys.nameRequiredWarn'), 'warn');
          nameInput.focus();
          return;
        }
        if (!nsCheck.ok) {
          showToast(nsCheck.message, 'warn');
          nsInput.focus();
          return;
        }
        if (selectedScopes.size === 0) {
          showToast(t('keys.scopeRequiredWarn'), 'warn');
          return;
        }
        const submitBtn = dialog.querySelector('button[type="submit"]');
        submitBtn.disabled = true;
        try {
          await api.updateKey(keyItem.id, {
            name,
            caller,
            namespace: nsCheck.value,
            scopes: Array.from(selectedScopes),
          });
          closeModal();
          showToast(t('keys.updatedToast', { name }), 'ok');
          await loadKeys();
        } catch (err) {
          showToast(err.message || t('keys.updateFail'), 'err');
          submitBtn.disabled = false;
        }
      });
    });
  };

  const formatSyncSummaryText = (cs) => {
    if (!cs || !cs.allowSignin) return t('keys.syncDenySignin');
    if (!cs.syncEnabled) return t('keys.syncSigninNoSync');
    const items = [
      cs.syncExtensions && t('keys.syncItemExt'),
      cs.syncBookmarks && t('keys.syncItemBookmarks'),
      cs.syncPasswords && t('keys.syncItemPasswords'),
      cs.syncHistory && t('keys.syncItemHistory'),
      cs.syncTabs && t('keys.syncItemTabs'),
      cs.syncAutofill && t('keys.syncItemAutofill'),
      cs.syncPreferences && t('keys.syncItemPrefs'),
    ].filter(Boolean);
    if (items.length === 7) return t('keys.syncAllOn');
    if (items.length === 0) return t('keys.syncNoneChecked');
    return t('keys.syncPartial', { items: items.join('/') });
  };

  const buildPolicySummaryCell = (keyId, keyName, hasCustom, summaryList) => {
    const td = document.createElement('td');
    const items = Array.isArray(summaryList) ? summaryList : [];
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'policy-summary-btn';
    btn.onclick = (e) => {
      e.stopPropagation();
      openKeyPolicyModal(keyId, keyName);
    };

    if (!hasCustom) {
      btn.title = t('keys.inheritHintTitle');
      const tag = document.createElement('span');
      tag.className = 'scope-tag';
      tag.textContent = t('keys.inheritGlobal');
      btn.appendChild(tag);
    } else {
      const displayItems = items.length > 0 ? items.map((x) => translatePolicyBadge(x)) : [t('keys.overriddenTag')];
      btn.title = t('keys.customPolicyTitle', { items: displayItems.join(' · ') });
      const wrap = document.createElement('span');
      wrap.className = 'policy-summary-cell';
      displayItems.slice(0, 3).forEach((txt) => {
        const pill = document.createElement('span');
        pill.className = 'policy-pill';
        pill.textContent = txt;
        wrap.appendChild(pill);
      });
      if (displayItems.length > 3) {
        const more = document.createElement('span');
        more.className = 'scope-tag mono';
        more.textContent = `+${displayItems.length - 3}`;
        wrap.appendChild(more);
      }
      btn.appendChild(wrap);
    }
    td.appendChild(btn);
    return td;
  };

  const openKeyPolicyModal = (keyId, fallbackName = '') => {
    openModal((dialog) => {
      dialog.innerHTML = `
        <div class="modal-head">
          <h3 class="modal-title">${t('keys.loadingPolicyTitle')}</h3>
          <button type="button" class="icon-btn" data-close aria-label="${t('common.close')}">${icons.close}</button>
        </div>
        <div class="modal-body">
          <div class="empty-box">${t('keys.loadingPolicyBox')}</div>
        </div>
      `;
      dialog.querySelector('[data-close]').onclick = closeModal;

      (async () => {
        let data;
        try {
          data = await api.getKeyPolicy(keyId);
        } catch (err) {
          closeModal();
          showToast(err.message || t('keys.loadPolicyFail'), 'err');
          return;
        }
        if (!dialog.isConnected) return;

        const ov = data.override || {};
        const eff = data.effective || {};
        const glob = data.globalDefault || {};
        const ns = data.namespace || '';
        const isKeyScoped = Boolean(data.isKeyScoped);
        const sharedKeys = Array.isArray(data.sharedKeys) ? data.sharedKeys : [];

        const normalizeMethod = (v) => (v === 'fullscreen' ? 'fullscreen' : (v === 'kiosk' ? 'kiosk' : (v === 'crop' ? 'crop' : 'app')));
        const normalizeMediaPolicy = (v) => (v === 'autoplay' ? 'autoplay' : 'pause');
        const normalizeScrollbar = (v) => (v === 'classic' ? 'classic' : 'overlay');

        const globExtItems = (Array.isArray(glob.chromeExtensions?.items) ? glob.chromeExtensions.items : [])
          .map((item) => ({
            id: String(item?.id || '').trim().toLowerCase(),
            name: String(item?.name || '').trim(),
            enabled: Boolean(item?.enabled),
            builtin: Boolean(item?.builtin),
          }))
          .filter((item) => item.id.length === 32);
        const globEnabledItems = globExtItems.filter((item) => item.enabled);
        const globalEnabledIds = globEnabledItems.map((item) => item.id);
        const globalEnabledIdSet = new Set(globalEnabledIds);
        const hadSavedCustomExtensions = Array.isArray(ov.enabledExtensionIds);

        const state = {
          customSync: Boolean(ov.chromeSync),
          chromeSync: {
            allowSignin: (ov.chromeSync ? ov.chromeSync.allowSignin : eff.chromeSync?.allowSignin) ?? true,
            syncEnabled: (ov.chromeSync ? ov.chromeSync.syncEnabled : eff.chromeSync?.syncEnabled) ?? true,
            syncExtensions: (ov.chromeSync ? ov.chromeSync.syncExtensions : eff.chromeSync?.syncExtensions) ?? false,
            syncBookmarks: (ov.chromeSync ? ov.chromeSync.syncBookmarks : eff.chromeSync?.syncBookmarks) ?? false,
            syncPasswords: (ov.chromeSync ? ov.chromeSync.syncPasswords : eff.chromeSync?.syncPasswords) ?? true,
            syncHistory: (ov.chromeSync ? ov.chromeSync.syncHistory : eff.chromeSync?.syncHistory) ?? false,
            syncTabs: (ov.chromeSync ? ov.chromeSync.syncTabs : eff.chromeSync?.syncTabs) ?? false,
            syncAutofill: (ov.chromeSync ? ov.chromeSync.syncAutofill : eff.chromeSync?.syncAutofill) ?? true,
            syncPreferences: (ov.chromeSync ? ov.chromeSync.syncPreferences : eff.chromeSync?.syncPreferences) ?? false,
          },

          customUiMode: ov.defaultUiMode !== undefined || ov.immersiveMethod !== undefined || ov.allowClientUiModeOverride !== undefined,
          defaultUiMode: (ov.defaultUiMode ?? eff.defaultUiMode ?? 'immersive') === 'immersive' ? 'immersive' : 'standard',
          immersiveMethod: normalizeMethod(ov.immersiveMethod ?? eff.immersiveMethod),
          hadCustomImmersiveMethod: ov.immersiveMethod !== undefined,
          allowClientUiModeOverride: ov.allowClientUiModeOverride ?? eff.allowClientUiModeOverride ?? true,

          customNewTabMedia: ov.newTabMediaPolicy !== undefined,
          newTabMediaPolicy: normalizeMediaPolicy(ov.newTabMediaPolicy ?? eff.newTabMediaPolicy),

          customExtensions: hadSavedCustomExtensions,
          enabledExtensionIds: hadSavedCustomExtensions
            ? ov.enabledExtensionIds
              .map((v) => String(v || '').trim().toLowerCase())
              .filter((id) => globalEnabledIdSet.has(id))
            : [...globalEnabledIds],
          extensionsTouched: hadSavedCustomExtensions,

          customSidebar: ov.hideSelkiesSidebar !== undefined,
          showSidebar: !(ov.hideSelkiesSidebar ?? eff.hideSelkiesSidebar ?? true),

          customMobileAdapt: ov.mobileAutoAdapt !== undefined,
          mobileAutoAdapt: Boolean(ov.mobileAutoAdapt ?? eff.mobileAutoAdapt ?? true),

          customPrivate: ov.allowPrivateUrls !== undefined,
          allowPrivateUrls: Boolean(ov.allowPrivateUrls ?? eff.allowPrivateUrls ?? false),

          customNotifications: ov.allowNotifications !== undefined,
          allowNotifications: Boolean(ov.allowNotifications ?? eff.allowNotifications ?? false),

          customSingleTab: ov.singleTabMode !== undefined,
          singleTabMode: Boolean(ov.singleTabMode ?? eff.singleTabMode ?? false),

          customScrollbar: ov.scrollbarStyle !== undefined,
          scrollbarStyle: normalizeScrollbar(ov.scrollbarStyle ?? eff.scrollbarStyle),

          customProxies: Array.isArray(ov.allowedProbeProxies),
          allowedProbeProxies: Array.isArray(ov.allowedProbeProxies)
            ? [...ov.allowedProbeProxies]
            : (Array.isArray(eff.allowedProbeProxies) ? [...eff.allowedProbeProxies] : []),

          customLifecycle: ov.idleTimeoutMin !== undefined || ov.keepAliveMaxMin !== undefined,
          idleTimeoutMin: (ov.idleTimeoutMin ?? eff.idleTimeoutMin ?? 15),
          keepAliveMaxMin: (ov.keepAliveMaxMin ?? eff.keepAliveMaxMin ?? 360),
        };

        const globalMethodLabel = glob.immersiveMethod === 'fullscreen'
          ? t('method.fullscreenTitle')
          : (glob.immersiveMethod === 'kiosk'
            ? t('method.kioskTitle')
            : (glob.immersiveMethod === 'crop' ? t('method.cropTitle') : t('method.appShort')));
        const globalUiDesc = glob.defaultUiMode === 'immersive'
          ? t('keys.globUiImmersive', { method: globalMethodLabel })
          : t('keys.globUiStandard', { method: globalMethodLabel });
        const globalNewTabMediaDesc = glob.newTabMediaPolicy === 'autoplay' ? t('media.autoplayTitle') : t('media.pauseTitle');
        const globalExtensionsDesc = globEnabledItems.length > 0
          ? t('keys.globExtList', {
              count: globEnabledItems.length,
              names: globEnabledItems.slice(0, 2).map((item) => item.name || item.id).join(t('keys.globExtSep')),
              more: globEnabledItems.length > 2 ? t('keys.globExtMore') : '',
            })
          : t('keys.globExtNone');
        const globalSidebarDesc = glob.hideSelkiesSidebar ? t('keys.globSidebarHide') : t('keys.globSidebarShow');
        const globalMobileAdaptDesc = (glob.mobileAutoAdapt ?? true) ? t('common.enabled') : t('common.disabled');
        const globalPrivateDesc = glob.allowPrivateUrls ? t('keys.globPrivateAllow') : t('keys.globPrivateDeny');
        const globalNotificationsDesc = glob.allowNotifications ? t('keys.globNotificationsAllow') : t('keys.globNotificationsBlock');
        const globalSingleTabDesc = glob.singleTabMode ? t('keys.globSingleTabOn') : t('keys.globSingleTabOff');
        const globalScrollbarDesc = glob.scrollbarStyle === 'classic'
          ? t('keys.globScrollbarClassic')
          : t('keys.globScrollbarOverlay');
        const globalProxiesDesc = Array.isArray(glob.allowedProbeProxies) && glob.allowedProbeProxies.length > 0
          ? t('keys.globProxiesList', { count: glob.allowedProbeProxies.length, list: glob.allowedProbeProxies.join(', ') })
          : t('keys.globProxiesEmpty');
        const globalLifecycleDesc = t('keys.globLifecycle', {
          sleep: (glob.idleTimeoutMin ?? 15) === 0
            ? t('keys.globNoAutoSleep')
            : t('keys.globSleepMin', { min: glob.idleTimeoutMin ?? 15 }),
          keep: glob.keepAliveMaxMin ?? 360,
        });

        const inhTxt = t('keys.inheritGlobal');
        const cusTxt = t('keys.customOverride');
        const inhPre = t('keys.inheritPrefix');

        dialog.innerHTML = `
          <div class="modal-head">
            <div>
              <h3 class="modal-title" id="kp-modal-title"></h3>
              <p class="field-hint" style="margin-top:2px;">${t('keys.policyModalHint')}</p>
            </div>
            <button type="button" class="icon-btn" data-close aria-label="${t('common.close')}">${icons.close}</button>
          </div>

          <form id="kp-form" class="modal-form">
            <div class="modal-body">
              <div class="policy-scope-bar">
                <div style="display:flex;flex-wrap:wrap;align-items:center;gap:8px;">
                  <span id="kp-scope-badge"></span>
                  <span class="field-hint" style="margin:0;" id="kp-scope-sub"></span>
                </div>
                <button type="button" class="btn btn-sm" id="kp-reset-all-btn">
                  ${icons.refresh}
                  <span>${t('keys.resetAllInherit')}</span>
                </button>
              </div>

              <div class="policy-blocks-stack">
            <!-- 1. UI Mode & Hidebar -->
            <div class="policy-block" id="kp-block-ui">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('keys.blkUiTitle')}</span>
                <div class="seg-group" data-mode-toggle="customUiMode">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customUiMode">
                ${inhPre}<strong id="kp-inh-ui"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customUiMode">
                <div style="display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:10px;">
                  <span class="field-label">${t('keys.defaultUiMode')}</span>
                  <div class="seg-group" id="kp-ui-seg">
                    <button type="button" class="seg-btn is-active" data-uimode="immersive">${t('mode.immersiveSlash')}</button>
                    <button type="button" class="seg-btn" data-uimode="standard">${t('mode.standard')}</button>
                  </div>
                </div>
                <div id="kp-immersive-method-wrap" style="display:flex;flex-direction:column;gap:8px;">
                  <span class="field-label">${t('keys.immersiveMethod')}</span>
                  <div class="choice-grid-2" id="kp-immersive-method-group" role="radiogroup" aria-label="${t('keys.immersiveMethod')}">
                    <button type="button" class="choice-card is-active" data-method="app" role="radio" aria-checked="true">
                      <div>
                        <div class="choice-card-title">${t('method.appTitle')}</div>
                        <div class="choice-card-desc">${t('method.appDesc')}</div>
                      </div>
                      <span class="choice-radio" aria-hidden="true"></span>
                    </button>
                    <button type="button" class="choice-card" data-method="crop" role="radio" aria-checked="false">
                      <div>
                        <div class="choice-card-title">${t('method.cropTitle')}</div>
                        <div class="choice-card-desc">${t('method.cropDesc')}</div>
                      </div>
                      <span class="choice-radio" aria-hidden="true"></span>
                    </button>
                    <button type="button" class="choice-card" data-method="fullscreen" role="radio" aria-checked="false">
                      <div>
                        <div class="choice-card-title">${t('method.fullscreenTitle')}</div>
                        <div class="choice-card-desc">${t('method.fullscreenDesc')}</div>
                      </div>
                      <span class="choice-radio" aria-hidden="true"></span>
                    </button>
                    <button type="button" class="choice-card" data-method="kiosk" role="radio" aria-checked="false">
                      <div>
                        <div class="choice-card-title">${t('method.kioskTitle')}</div>
                        <div class="choice-card-desc">${t('method.kioskDesc')}</div>
                      </div>
                      <span class="choice-radio" aria-hidden="true"></span>
                    </button>
                  </div>
                  <p class="field-hint" style="margin:0;">${t('method.switchHint')}</p>
                </div>
                <div class="stream-switch-item">
                  <div>
                    <div style="font-size:13px;font-weight:500;">${t('keys.allowUiOverride')}</div>
                    <p class="field-hint">${t('keys.allowUiOverrideHint')}</p>
                  </div>
                  <button type="button" class="switch" id="kp-ui-override" role="switch" aria-checked="true"></button>
                </div>
              </div>
            </div>

            <!-- 2. New Tab Media -->
            <div class="policy-block" id="kp-block-media-policy">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('media.cardTitle')}</span>
                <div class="seg-group" data-mode-toggle="customNewTabMedia">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customNewTabMedia">
                ${inhPre}<strong id="kp-inh-media-policy"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customNewTabMedia">
                <div class="choice-grid-2" id="kp-media-policy-group" role="radiogroup" aria-label="${t('media.cardTitle')}">
                  <button type="button" class="choice-card is-active" data-media-policy="pause" role="radio" aria-checked="true">
                    <div>
                      <div class="choice-card-title">${t('media.pauseTitle')}</div>
                      <div class="choice-card-desc">${t('media.pauseDesc')}</div>
                    </div>
                    <span class="choice-radio" aria-hidden="true"></span>
                  </button>
                  <button type="button" class="choice-card" data-media-policy="autoplay" role="radio" aria-checked="false">
                    <div>
                      <div class="choice-card-title">${t('media.autoplayTitle')}</div>
                      <div class="choice-card-desc">${t('media.autoplayDesc')}</div>
                    </div>
                    <span class="choice-radio" aria-hidden="true"></span>
                  </button>
                </div>
              </div>
            </div>

            <!-- 2b. Common Chrome Extensions -->
            <div class="policy-block" id="kp-block-extensions">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('keys.blkExtTitle')}</span>
                <div class="seg-group" data-mode-toggle="customExtensions">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customExtensions">
                ${inhPre}<strong id="kp-inh-extensions"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customExtensions">
                <div class="kp-ext-toolbar" id="kp-ext-toolbar">
                  <span class="field-label tabular-nums" id="kp-ext-selected-count"></span>
                  <div class="kp-ext-actions">
                    <button type="button" class="text-act-btn" id="kp-ext-select-all">${t('keys.selectAll')}</button>
                    <button type="button" class="text-act-btn" id="kp-ext-select-none">${t('keys.selectNone')}</button>
                  </div>
                </div>
                <div class="kp-ext-list" id="kp-ext-list"></div>
                <p class="field-hint" style="margin:0;">${t('keys.extHotHint')}</p>
              </div>
            </div>

            <!-- 3. Cloud Control Sidebar -->
            <div class="policy-block" id="kp-block-sidebar">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('keys.blkSidebarTitle')}</span>
                <div class="seg-group" data-mode-toggle="customSidebar">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customSidebar">
                ${inhPre}<strong id="kp-inh-sidebar"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customSidebar">
                <div class="stream-switch-item">
                  <div>
                    <div style="font-size:13px;font-weight:500;">${t('keys.showSidebar')}</div>
                    <p class="field-hint">${t('keys.showSidebarHint')}</p>
                  </div>
                  <button type="button" class="switch" id="kp-show-sidebar" role="switch" aria-checked="false"></button>
                </div>
              </div>
            </div>

            <!-- 4. Mobile Auto-Adapt -->
            <div class="policy-block" id="kp-block-mobile-adapt">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('keys.blkMobileTitle')}</span>
                <div class="seg-group" data-mode-toggle="customMobileAdapt">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customMobileAdapt">
                ${inhPre}<strong id="kp-inh-mobile-adapt"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customMobileAdapt">
                <div class="stream-switch-item">
                  <div>
                    <div style="font-size:13px;font-weight:500;">${t('keys.blkMobileTitle')}</div>
                    <p class="field-hint">${t('keys.mobileAdaptHint')}</p>
                  </div>
                  <button type="button" class="switch" id="kp-mobile-adapt" role="switch" aria-checked="true"></button>
                </div>
              </div>
            </div>

            <!-- 5. Allow Private URLs -->
            <div class="policy-block" id="kp-block-private">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('keys.blkPrivateTitle')}</span>
                <div class="seg-group" data-mode-toggle="customPrivate">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customPrivate">
                ${inhPre}<strong id="kp-inh-private"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customPrivate">
                <div class="stream-switch-item">
                  <div>
                    <div style="font-size:13px;font-weight:500;">${t('keys.allowPrivateAddr')}</div>
                    <p class="field-hint">${t('keys.allowPrivateHint')}</p>
                  </div>
                  <button type="button" class="switch" id="kp-allow-private" role="switch" aria-checked="false"></button>
                </div>
              </div>
            </div>

            <!-- 5b. Web Notifications -->
            <div class="policy-block" id="kp-block-notifications">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('keys.blkNotificationsTitle')}</span>
                <div class="seg-group" data-mode-toggle="customNotifications">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customNotifications">
                ${inhPre}<strong id="kp-inh-notifications"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customNotifications">
                <div class="stream-switch-item">
                  <div>
                    <div style="font-size:13px;font-weight:500;">${t('keys.blkNotificationsTitle')}</div>
                    <p class="field-hint">${t('keys.allowNotificationsHint')}</p>
                  </div>
                  <button type="button" class="switch" id="kp-allow-notifications" role="switch" aria-checked="false"></button>
                </div>
              </div>
            </div>

            <!-- 5b-2. Single-Tab Mode -->
            <div class="policy-block" id="kp-block-single-tab">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('keys.blkSingleTabTitle')}</span>
                <div class="seg-group" data-mode-toggle="customSingleTab">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customSingleTab">
                ${inhPre}<strong id="kp-inh-single-tab"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customSingleTab">
                <div class="stream-switch-item">
                  <div>
                    <div style="font-size:13px;font-weight:500;">${t('keys.blkSingleTabTitle')}</div>
                    <p class="field-hint">${t('keys.singleTabModeHint')}</p>
                  </div>
                  <button type="button" class="switch" id="kp-single-tab-mode" role="switch" aria-checked="false"></button>
                </div>
              </div>
            </div>

            <!-- 5c. Default Scrollbar Style -->
            <div class="policy-block" id="kp-block-scrollbar">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('keys.blkScrollbarTitle')}</span>
                <div class="seg-group" data-mode-toggle="customScrollbar">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customScrollbar">
                ${inhPre}<strong id="kp-inh-scrollbar"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customScrollbar">
                <div class="stream-switch-item">
                  <div>
                    <div style="font-size:13px;font-weight:500;">${t('keys.blkScrollbarTitle')}</div>
                    <p class="field-hint">${t('keys.scrollbarHint')}</p>
                  </div>
                  <div class="seg-group" id="kp-scrollbar-seg" role="radiogroup" aria-label="${t('keys.blkScrollbarTitle')}">
                    <button type="button" class="seg-btn" data-scrollbar="overlay" role="radio" aria-checked="true">${t('st.scrollbarOverlay')}</button>
                    <button type="button" class="seg-btn" data-scrollbar="classic" role="radio" aria-checked="false">${t('st.scrollbarClassic')}</button>
                  </div>
                </div>
              </div>
            </div>

            <!-- 6. Idle Sleep & KeepAlive -->
            <div class="policy-block" id="kp-block-lifecycle">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('keys.blkLifecycleTitle')}</span>
                <div class="seg-group" data-mode-toggle="customLifecycle">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customLifecycle">
                ${inhPre}<strong id="kp-inh-lifecycle"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customLifecycle">
                <div class="split-grid-2">
                  <div class="field">
                    <label class="field-label" for="kp-idle-min">${t('keys.idleMinLabel')}</label>
                    <input type="number" class="input mono" id="kp-idle-min" min="0" max="1440" value="15" />
                  </div>
                  <div class="field">
                    <label class="field-label" for="kp-keep-max">${t('keys.keepMaxLabel')}</label>
                    <input type="number" class="input mono" id="kp-keep-max" min="1" max="1440" value="360" />
                  </div>
                </div>
              </div>
            </div>

            <!-- 7. Probe Proxy Allowlist -->
            <div class="policy-block" id="kp-block-proxies">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('keys.blkProxiesTitle')}</span>
                <div class="seg-group" data-mode-toggle="customProxies">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customProxies">
                ${inhPre}<strong id="kp-inh-proxies"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customProxies">
                <div style="display:flex;align-items:center;justify-content:space-between;gap:8px;">
                  <label class="field-label" for="kp-proxy-input">${t('keys.proxyInputLabel')}</label>
                  <button type="button" class="text-act-btn" id="kp-proxy-clear">${t('common.clear')}</button>
                </div>
                <div class="tag-box" id="kp-proxy-tags">
                  <input type="text" class="tag-inline-input mono" id="kp-proxy-input" placeholder="${t('keys.proxyInputPlaceholder')}" />
                </div>
              </div>
            </div>

            <!-- 8. Google Account & Cloud Sync -->
            <div class="policy-block" id="kp-block-sync">
              <div class="policy-block-head">
                <span class="policy-block-title">${t('keys.blkSyncTitle')}</span>
                <div class="seg-group" data-mode-toggle="customSync">
                  <button type="button" class="seg-btn" data-val="inherit">${inhTxt}</button>
                  <button type="button" class="seg-btn" data-val="custom">${cusTxt}</button>
                </div>
              </div>
              <div class="policy-inherit-bar" data-inherit-for="customSync">
                ${inhPre}<strong id="kp-inh-sync"></strong>
              </div>
              <div class="policy-block-body" data-body-for="customSync">
                <div class="split-grid-2">
                  <div class="stream-switch-item">
                    <span style="font-size:13px;font-weight:500;">${t('keys.allowGoogleSignin')}</span>
                    <button type="button" class="switch" id="kp-sync-signin" role="switch" aria-checked="true"></button>
                  </div>
                  <div class="stream-switch-item" id="kp-sync-enabled-box">
                    <span style="font-size:13px;font-weight:500;">${t('keys.enableDataSync')}</span>
                    <button type="button" class="switch" id="kp-sync-enabled" role="switch" aria-checked="true"></button>
                  </div>
                </div>
                <div class="policy-sync-grid">
                  <div class="stream-switch-item" data-kp-sync-row>
                    <span style="font-size:12.5px;">${t('keys.syncExtFull')}</span>
                    <button type="button" class="switch" data-sync-key="syncExtensions" role="switch" aria-checked="false"></button>
                  </div>
                  <div class="stream-switch-item" data-kp-sync-row>
                    <span style="font-size:12.5px;">${t('keys.syncBookmarksShort')}</span>
                    <button type="button" class="switch" data-sync-key="syncBookmarks" role="switch" aria-checked="false"></button>
                  </div>
                  <div class="stream-switch-item" data-kp-sync-row>
                    <span style="font-size:12.5px;">${t('keys.syncPasswordsShort')}</span>
                    <button type="button" class="switch" data-sync-key="syncPasswords" role="switch" aria-checked="true"></button>
                  </div>
                  <div class="stream-switch-item" data-kp-sync-row>
                    <span style="font-size:12.5px;">${t('keys.syncHistoryFull')}</span>
                    <button type="button" class="switch" data-sync-key="syncHistory" role="switch" aria-checked="false"></button>
                  </div>
                  <div class="stream-switch-item" data-kp-sync-row>
                    <span style="font-size:12.5px;">${t('keys.syncTabsShort')}</span>
                    <button type="button" class="switch" data-sync-key="syncTabs" role="switch" aria-checked="false"></button>
                  </div>
                  <div class="stream-switch-item" data-kp-sync-row>
                    <span style="font-size:12.5px;">${t('keys.syncAutofillFull')}</span>
                    <button type="button" class="switch" data-sync-key="syncAutofill" role="switch" aria-checked="true"></button>
                  </div>
                  <div class="stream-switch-item" data-kp-sync-row>
                    <span style="font-size:12.5px;">${t('keys.syncPrefsFull')}</span>
                    <button type="button" class="switch" data-sync-key="syncPreferences" role="switch" aria-checked="false"></button>
                  </div>
                </div>
              </div>
            </div>

              </div>
            </div>

            <div class="modal-foot">
              <button type="button" class="btn" data-cancel>${t('common.cancel')}</button>
              <button type="submit" class="btn btn-primary" id="kp-save-btn">${icons.save}<span>${t('keys.savePolicy')}</span></button>
            </div>
          </form>
        `;

        const resolvedKeyName = keyId === ENV_KEY_ID ? t('keys.envMasterName') : (data.keyName || fallbackName);
        dialog.querySelector('#kp-modal-title').textContent = t('keys.policyModalTitle', { name: resolvedKeyName });
        dialog.querySelector('[data-close]').onclick = closeModal;
        dialog.querySelector('[data-cancel]').onclick = closeModal;

        const scopeBadge = dialog.querySelector('#kp-scope-badge');
        const scopeSub = dialog.querySelector('#kp-scope-sub');
        scopeBadge.className = isKeyScoped ? 'scope-tag mono' : 'badge accent mono';
        scopeBadge.textContent = ns;
        scopeSub.textContent = isKeyScoped
          ? t('keys.scopeKeyIndependent')
          : (sharedKeys.length > 1 ? t('keys.scopeNsShared', { n: sharedKeys.length }) : t('keys.scopeNsIndependent'));

        dialog.querySelector('#kp-inh-sync').textContent = formatSyncSummaryText(glob.chromeSync);
        dialog.querySelector('#kp-inh-ui').textContent = globalUiDesc;
        dialog.querySelector('#kp-inh-sidebar').textContent = globalSidebarDesc;
        dialog.querySelector('#kp-inh-mobile-adapt').textContent = globalMobileAdaptDesc;
        dialog.querySelector('#kp-inh-private').textContent = globalPrivateDesc;
        dialog.querySelector('#kp-inh-notifications').textContent = globalNotificationsDesc;
        dialog.querySelector('#kp-inh-single-tab').textContent = globalSingleTabDesc;
        dialog.querySelector('#kp-inh-scrollbar').textContent = globalScrollbarDesc;
        dialog.querySelector('#kp-inh-proxies').textContent = globalProxiesDesc;
        dialog.querySelector('#kp-inh-lifecycle').textContent = globalLifecycleDesc;
        dialog.querySelector('#kp-inh-media-policy').textContent = globalNewTabMediaDesc;
        dialog.querySelector('#kp-inh-extensions').textContent = globalExtensionsDesc;

        const uiSegBtns = Array.from(dialog.querySelectorAll('#kp-ui-seg .seg-btn'));
        const methodWrap = dialog.querySelector('#kp-immersive-method-wrap');
        const methodBtns = Array.from(dialog.querySelectorAll('#kp-immersive-method-group .choice-card'));
        const mediaPolicyBtns = Array.from(dialog.querySelectorAll('#kp-media-policy-group .choice-card'));
        const extToolbar = dialog.querySelector('#kp-ext-toolbar');
        const extCountEl = dialog.querySelector('#kp-ext-selected-count');
        const extSelectAllBtn = dialog.querySelector('#kp-ext-select-all');
        const extSelectNoneBtn = dialog.querySelector('#kp-ext-select-none');
        const extListEl = dialog.querySelector('#kp-ext-list');
        const uiOverrideSw = dialog.querySelector('#kp-ui-override');
        const showSidebarSw = dialog.querySelector('#kp-show-sidebar');
        const mobileAdaptSw = dialog.querySelector('#kp-mobile-adapt');
        const allowPrivateSw = dialog.querySelector('#kp-allow-private');
        const allowNotificationsSw = dialog.querySelector('#kp-allow-notifications');
        const singleTabModeSw = dialog.querySelector('#kp-single-tab-mode');
        const scrollbarSegBtns = Array.from(dialog.querySelectorAll('#kp-scrollbar-seg .seg-btn'));
        const proxyTagBox = dialog.querySelector('#kp-proxy-tags');
        const proxyInput = dialog.querySelector('#kp-proxy-input');
        const idleInput = dialog.querySelector('#kp-idle-min');
        const keepInput = dialog.querySelector('#kp-keep-max');

        idleInput.value = String(state.idleTimeoutMin ?? 15);
        keepInput.value = String(state.keepAliveMaxMin ?? 360);

        const blockPairs = [
          ['customUiMode', '#kp-block-ui'],
          ['customNewTabMedia', '#kp-block-media-policy'],
          ['customExtensions', '#kp-block-extensions'],
          ['customSidebar', '#kp-block-sidebar'],
          ['customMobileAdapt', '#kp-block-mobile-adapt'],
          ['customPrivate', '#kp-block-private'],
          ['customNotifications', '#kp-block-notifications'],
          ['customSingleTab', '#kp-block-single-tab'],
          ['customScrollbar', '#kp-block-scrollbar'],
          ['customLifecycle', '#kp-block-lifecycle'],
          ['customProxies', '#kp-block-proxies'],
          ['customSync', '#kp-block-sync'],
        ];

        const buildStoreDetailHref = (extId) => ['https:', '', ['chromewebstore', 'google', 'com'].join('.'), 'detail', extId].join('/');

        const paintExtensions = () => {
          extListEl.innerHTML = '';
          if (globExtItems.length === 0) {
            extToolbar.hidden = true;
            const emptyBox = document.createElement('div');
            emptyBox.className = 'kp-ext-empty';
            const hint = document.createElement('span');
            hint.textContent = t('keys.globExtEmpty');
            const jumpBtn = document.createElement('button');
            jumpBtn.type = 'button';
            jumpBtn.className = 'btn btn-sm';
            jumpBtn.textContent = t('keys.goToSettings');
            jumpBtn.onclick = () => {
              closeModal();
              if (typeof navigateTo === 'function') navigateTo('settings');
            };
            emptyBox.append(hint, jumpBtn);
            extListEl.appendChild(emptyBox);
            return;
          }

          extToolbar.hidden = false;
          const selectedSet = new Set(state.enabledExtensionIds);
          const checkedCount = globalEnabledIds.filter((id) => selectedSet.has(id)).length;
          extCountEl.textContent = t('keys.extEnabledCount', { checked: checkedCount, total: globalEnabledIds.length });
          extSelectAllBtn.disabled = globalEnabledIds.length === 0 || checkedCount === globalEnabledIds.length;
          extSelectNoneBtn.disabled = globalEnabledIds.length === 0 || checkedCount === 0;

          globExtItems.forEach((item) => {
            const row = document.createElement('div');
            row.className = item.enabled ? 'stream-switch-item' : 'stream-switch-item is-disabled';

            const meta = document.createElement('div');
            meta.className = 'kp-ext-item-meta';

            const titleRow = document.createElement('div');
            titleRow.className = 'kp-ext-title-row';

            const miniIconWrap = document.createElement('span');
            miniIconWrap.className = 'kp-ext-icon-wrap';
            const miniFallback = document.createElement('span');
            miniFallback.className = 'kp-ext-icon-fallback';
            miniFallback.innerHTML = item.id === 'bgnkhhnnamicmpeenaelnjfhikgbkllg'
              ? (icons.shield || icons.puzzle || icons.box)
              : (icons.puzzle || icons.box);
            const miniImg = document.createElement('img');
            miniImg.className = 'kp-ext-logo-img';
            miniImg.src = `/admin/api/extensions/${item.id}/icon`;
            miniImg.alt = '';
            miniImg.loading = 'lazy';
            miniImg.decoding = 'async';
            miniImg.onload = () => {
              miniIconWrap.classList.add('has-real-logo');
            };
            miniImg.onerror = () => {
              miniIconWrap.classList.remove('has-real-logo');
              miniImg.remove();
            };
            miniIconWrap.append(miniFallback, miniImg);
            titleRow.appendChild(miniIconWrap);

            const nameSpan = document.createElement('span');
            nameSpan.className = 'kp-ext-name';
            nameSpan.textContent = item.name || item.id;
            titleRow.appendChild(nameSpan);
            if (!item.enabled) {
              const offBadge = document.createElement('span');
              offBadge.className = 'ext-tag';
              offBadge.textContent = t('keys.globDisabledTag');
              titleRow.appendChild(offBadge);
            }

            const idLink = document.createElement('a');
            idLink.className = 'ext-id-link kp-ext-id mono';
            idLink.href = buildStoreDetailHref(item.id);
            idLink.target = '_blank';
            idLink.rel = 'noopener noreferrer';
            idLink.textContent = item.id;

            meta.append(titleRow, idLink);

            const sw = document.createElement('button');
            sw.type = 'button';
            sw.className = 'switch';
            sw.setAttribute('role', 'switch');
            if (item.enabled) {
              const isChecked = selectedSet.has(item.id);
              sw.setAttribute('aria-checked', String(isChecked));
              sw.onclick = () => {
                const nextSet = new Set(state.enabledExtensionIds);
                if (nextSet.has(item.id)) nextSet.delete(item.id);
                else nextSet.add(item.id);
                state.enabledExtensionIds = globalEnabledIds.filter((id) => nextSet.has(id));
                state.extensionsTouched = true;
                paintExtensions();
              };
            } else {
              sw.setAttribute('aria-checked', 'false');
              sw.disabled = true;
            }

            row.append(meta, sw);
            extListEl.appendChild(row);
          });
        };

        const paintProxyChips = () => {
          proxyTagBox.querySelectorAll('.proxy-chip').forEach((el) => el.remove());
          state.allowedProbeProxies.forEach((entry, idx) => {
            const chip = document.createElement('span');
            chip.className = 'proxy-chip mono';
            const txt = document.createElement('span');
            txt.textContent = entry;
            const del = document.createElement('button');
            del.type = 'button';
            del.className = 'chip-del';
            del.innerHTML = icons.close;
            del.onclick = () => {
              state.allowedProbeProxies.splice(idx, 1);
              paintProxyChips();
            };
            chip.append(txt, del);
            proxyTagBox.insertBefore(chip, proxyInput);
          });
        };

        const commitProxyInput = () => {
          const raw = proxyInput.value.trim();
          if (!raw) return;
          raw.split(',').forEach((part) => {
            const item = part.trim();
            if (item && !state.allowedProbeProxies.includes(item)) {
              state.allowedProbeProxies.push(item);
            }
          });
          proxyInput.value = '';
          paintProxyChips();
        };

        const paintAll = () => {
          blockPairs.forEach(([flag, blockSel]) => {
            const isCustom = Boolean(state[flag]);
            const blk = dialog.querySelector(blockSel);
            blk.classList.toggle('is-custom', isCustom);
            dialog.querySelector(`[data-inherit-for="${flag}"]`).hidden = isCustom;
            dialog.querySelector(`[data-body-for="${flag}"]`).hidden = !isCustom;
            dialog.querySelectorAll(`[data-mode-toggle="${flag}"] .seg-btn`).forEach((b) => {
              b.classList.toggle('is-active', (b.dataset.val === 'custom') === isCustom);
            });
          });

          const syncSigninSw = dialog.querySelector('#kp-sync-signin');
          const syncEnabledSw = dialog.querySelector('#kp-sync-enabled');
          const syncEnabledBox = dialog.querySelector('#kp-sync-enabled-box');
          syncSigninSw.setAttribute('aria-checked', String(Boolean(state.chromeSync.allowSignin)));
          const effSyncEnabled = Boolean(state.chromeSync.allowSignin && state.chromeSync.syncEnabled);
          syncEnabledSw.setAttribute('aria-checked', String(effSyncEnabled));
          syncEnabledSw.disabled = !state.chromeSync.allowSignin;
          syncEnabledBox.classList.toggle('is-disabled', !state.chromeSync.allowSignin);

          const subDisabled = !state.chromeSync.allowSignin || !state.chromeSync.syncEnabled;
          dialog.querySelectorAll('[data-sync-key]').forEach((sw) => {
            const k = sw.dataset.syncKey;
            sw.setAttribute('aria-checked', String(Boolean(state.chromeSync[k])));
            sw.disabled = subDisabled;
            const row = sw.closest('[data-kp-sync-row]');
            if (row) row.classList.toggle('is-disabled', subDisabled);
          });

          uiSegBtns.forEach((b) => {
            b.classList.toggle('is-active', b.dataset.uimode === state.defaultUiMode);
          });
          const methodEditable = state.defaultUiMode === 'immersive';
          methodWrap.style.opacity = methodEditable ? '1' : '0.52';
          methodBtns.forEach((btn) => {
            const active = btn.dataset.method === state.immersiveMethod;
            btn.classList.toggle('is-active', active);
            btn.setAttribute('aria-checked', String(active));
            btn.disabled = !methodEditable;
          });
          uiOverrideSw.setAttribute('aria-checked', String(Boolean(state.allowClientUiModeOverride)));

          mediaPolicyBtns.forEach((btn) => {
            const active = btn.dataset.mediaPolicy === state.newTabMediaPolicy;
            btn.classList.toggle('is-active', active);
            btn.setAttribute('aria-checked', String(active));
          });

          paintExtensions();
          showSidebarSw.setAttribute('aria-checked', String(Boolean(state.showSidebar)));
          mobileAdaptSw.setAttribute('aria-checked', String(Boolean(state.mobileAutoAdapt)));
          allowPrivateSw.setAttribute('aria-checked', String(Boolean(state.allowPrivateUrls)));
          allowNotificationsSw.setAttribute('aria-checked', String(Boolean(state.allowNotifications)));
          singleTabModeSw.setAttribute('aria-checked', String(Boolean(state.singleTabMode)));
          scrollbarSegBtns.forEach((b) => {
            const active = b.dataset.scrollbar === state.scrollbarStyle;
            b.classList.toggle('is-active', active);
            b.setAttribute('aria-checked', String(active));
          });
          paintProxyChips();
        };

        dialog.querySelectorAll('[data-mode-toggle]').forEach((grp) => {
          const flag = grp.dataset.modeToggle;
          grp.querySelectorAll('.seg-btn').forEach((btn) => {
            btn.onclick = () => {
              const nextCustom = btn.dataset.val === 'custom';
              if (flag === 'customExtensions' && nextCustom && !state.extensionsTouched) {
                state.enabledExtensionIds = [...globalEnabledIds];
              }
              state[flag] = nextCustom;
              paintAll();
            };
          });
        });

        extSelectAllBtn.onclick = () => {
          state.enabledExtensionIds = [...globalEnabledIds];
          state.extensionsTouched = true;
          paintExtensions();
        };
        extSelectNoneBtn.onclick = () => {
          state.enabledExtensionIds = [];
          state.extensionsTouched = true;
          paintExtensions();
        };

        uiSegBtns.forEach((b) => {
          b.onclick = () => {
            state.defaultUiMode = b.dataset.uimode === 'immersive' ? 'immersive' : 'standard';
            paintAll();
          };
        });
        methodBtns.forEach((btn) => {
          btn.onclick = () => {
            if (state.defaultUiMode !== 'immersive') return;
            state.immersiveMethod = normalizeMethod(btn.dataset.method);
            state.hadCustomImmersiveMethod = true;
            paintAll();
          };
        });
        uiOverrideSw.onclick = () => {
          state.allowClientUiModeOverride = !state.allowClientUiModeOverride;
          paintAll();
        };
        mediaPolicyBtns.forEach((btn) => {
          btn.onclick = () => {
            state.newTabMediaPolicy = normalizeMediaPolicy(btn.dataset.mediaPolicy);
            paintAll();
          };
        });
        showSidebarSw.onclick = () => {
          state.showSidebar = !state.showSidebar;
          paintAll();
        };
        mobileAdaptSw.onclick = () => {
          state.mobileAutoAdapt = !state.mobileAutoAdapt;
          paintAll();
        };
        allowPrivateSw.onclick = () => {
          state.allowPrivateUrls = !state.allowPrivateUrls;
          paintAll();
        };
        allowNotificationsSw.onclick = () => {
          state.allowNotifications = !state.allowNotifications;
          paintAll();
        };
        singleTabModeSw.onclick = () => {
          state.singleTabMode = !state.singleTabMode;
          paintAll();
        };
        scrollbarSegBtns.forEach((b) => {
          b.onclick = () => {
            state.scrollbarStyle = normalizeScrollbar(b.dataset.scrollbar);
            paintAll();
          };
        });

        dialog.querySelector('#kp-sync-signin').onclick = () => {
          state.chromeSync.allowSignin = !state.chromeSync.allowSignin;
          paintAll();
        };
        dialog.querySelector('#kp-sync-enabled').onclick = () => {
          if (!state.chromeSync.allowSignin) return;
          state.chromeSync.syncEnabled = !state.chromeSync.syncEnabled;
          paintAll();
        };
        dialog.querySelectorAll('[data-sync-key]').forEach((sw) => {
          sw.onclick = () => {
            if (!state.chromeSync.allowSignin || !state.chromeSync.syncEnabled) return;
            const k = sw.dataset.syncKey;
            state.chromeSync[k] = !state.chromeSync[k];
            paintAll();
          };
        });

        proxyInput.addEventListener('keydown', (e) => {
          if (e.key === 'Enter' || e.key === ',') {
            e.preventDefault();
            commitProxyInput();
          } else if (e.key === 'Backspace' && !proxyInput.value && state.allowedProbeProxies.length > 0) {
            state.allowedProbeProxies.pop();
            paintProxyChips();
          }
        });
        proxyInput.addEventListener('blur', commitProxyInput);
        dialog.querySelector('#kp-proxy-clear').onclick = () => {
          state.allowedProbeProxies = [];
          proxyInput.value = '';
          paintProxyChips();
        };

        const resetAllBtn = dialog.querySelector('#kp-reset-all-btn');
        resetAllBtn.onclick = async () => {
          blockPairs.forEach(([flag]) => {
            state[flag] = false;
          });
          state.enabledExtensionIds = [...globalEnabledIds];
          state.extensionsTouched = false;
          paintAll();
          if (!data.hasCustomPolicy) {
            showToast(t('keys.switchedAllInherit'), 'ok');
            return;
          }
          resetAllBtn.disabled = true;
          try {
            const res = await api.updateKeyPolicy(keyId, {});
            if (res && (res.sidebarChanged || res.immersiveMethodChanged || res.mobileAutoAdaptChanged || res.newTabMediaPolicyChanged || res.singleTabModeChanged || res.extensionsChanged || res.notificationsChanged || res.scrollbarStyleChanged) && res.namespace) {
              try {
                localStorage.setItem(`ange_chrome_policy_updated:${res.namespace}`, String(Date.now()));
              } catch (_) {}
            }
            closeModal();
            await loadKeys();
            if (res && Number(res.activeAffectedCount) > 0) {
              showToast(t('st.savedActiveNoticeToast', { n: res.activeAffectedCount }), 'ok');
            } else {
              showToast(t('keys.restoredAllInherit'), 'ok');
            }
          } catch (err) {
            showToast(err.message || t('keys.restoreInheritFail'), 'err');
            resetAllBtn.disabled = false;
          }
        };

        dialog.querySelector('#kp-form').addEventListener('submit', async (e) => {
          e.preventDefault();
          if (state.customProxies) commitProxyInput();
          const payload = {};
          if (state.customSync) {
            payload.chromeSync = {
              configured: true,
              allowSignin: Boolean(state.chromeSync.allowSignin),
              syncEnabled: Boolean(state.chromeSync.allowSignin && state.chromeSync.syncEnabled),
              syncExtensions: Boolean(state.chromeSync.syncExtensions),
              syncBookmarks: Boolean(state.chromeSync.syncBookmarks),
              syncPasswords: Boolean(state.chromeSync.syncPasswords),
              syncHistory: Boolean(state.chromeSync.syncHistory),
              syncTabs: Boolean(state.chromeSync.syncTabs),
              syncAutofill: Boolean(state.chromeSync.syncAutofill),
              syncPreferences: Boolean(state.chromeSync.syncPreferences),
            };
          }
          if (state.customUiMode) {
            payload.defaultUiMode = state.defaultUiMode;
            if (state.defaultUiMode === 'immersive' || state.hadCustomImmersiveMethod) {
              payload.immersiveMethod = normalizeMethod(state.immersiveMethod);
            }
            payload.allowClientUiModeOverride = Boolean(state.allowClientUiModeOverride);
          }
          if (state.customNewTabMedia) {
            payload.newTabMediaPolicy = normalizeMediaPolicy(state.newTabMediaPolicy);
          }
          if (state.customExtensions) {
            const selectedSet = new Set(state.enabledExtensionIds);
            payload.enabledExtensionIds = globalEnabledIds.filter((id) => selectedSet.has(id));
          }
          if (state.customSidebar) {
            payload.hideSelkiesSidebar = !Boolean(state.showSidebar);
          }
          if (state.customMobileAdapt) {
            payload.mobileAutoAdapt = Boolean(state.mobileAutoAdapt);
          }
          if (state.customPrivate) {
            payload.allowPrivateUrls = Boolean(state.allowPrivateUrls);
          }
          if (state.customNotifications) {
            payload.allowNotifications = Boolean(state.allowNotifications);
          }
          if (state.customSingleTab) {
            payload.singleTabMode = Boolean(state.singleTabMode);
          }
          if (state.customScrollbar) {
            payload.scrollbarStyle = normalizeScrollbar(state.scrollbarStyle);
          }
          if (state.customProxies) {
            payload.allowedProbeProxies = [...state.allowedProbeProxies];
          }
          if (state.customLifecycle) {
            const idleVal = parseInt(idleInput.value, 10);
            if (!Number.isFinite(idleVal) || idleVal < 0 || idleVal > 1440) {
              showToast(t('keys.idleRangeWarn'), 'warn');
              idleInput.focus();
              return;
            }
            const keepVal = parseInt(keepInput.value, 10);
            if (!Number.isFinite(keepVal) || keepVal < 1 || keepVal > 1440) {
              showToast(t('keys.keepRangeWarn'), 'warn');
              keepInput.focus();
              return;
            }
            payload.idleTimeoutMin = idleVal;
            payload.keepAliveMaxMin = keepVal;
          }

          const saveBtn = dialog.querySelector('#kp-save-btn');
          saveBtn.disabled = true;
          try {
            const res = await api.updateKeyPolicy(keyId, payload);
            if (res && (res.sidebarChanged || res.immersiveMethodChanged || res.mobileAutoAdaptChanged || res.newTabMediaPolicyChanged || res.singleTabModeChanged || res.extensionsChanged || res.notificationsChanged || res.scrollbarStyleChanged) && res.namespace) {
              try {
                localStorage.setItem(`ange_chrome_policy_updated:${res.namespace}`, String(Date.now()));
              } catch (_) {}
            }
            closeModal();
            await loadKeys();
            if (res && Number(res.activeAffectedCount) > 0) {
              showToast(t('st.savedActiveNoticeToast', { n: res.activeAffectedCount }), 'ok');
            } else {
              showToast(t('keys.policySavedToast'), 'ok');
            }
          } catch (err) {
            showToast(err.message || t('keys.policySaveFail'), 'err');
            saveBtn.disabled = false;
          }
        });

        paintAll();
      })();
    }, { wide: true });
  };

  const renderTable = () => {
    updateFilterCounts();
    const tbody = container.querySelector('#keys-tbody');
    tbody.innerHTML = '';

    const q = searchQuery.toLowerCase();
    let rowCount = 0;

    // 1. Optional .env built-in master key row
    if (envKey && envKey.configured) {
      const envActive = !envKey.ignored;
      const matchesFilter =
        filterMode === 'all' ||
        (filterMode === 'active' && envActive) ||
        (filterMode === 'disabled' && !envActive);
      const envSummaryHay = Array.isArray(envKey.policySummary) ? envKey.policySummary.join(' ').toLowerCase() : '';
      const envLabel = t('keys.envMasterName');
      const matchesSearch =
        !q ||
        envLabel.toLowerCase().includes(q) ||
        'env'.includes(q) ||
        envSummaryHay.includes(q) ||
        (envKey.effectiveNamespace || '').toLowerCase().includes(q) ||
        (envKey.masked || '').toLowerCase().includes(q);

      if (matchesFilter && matchesSearch) {
        rowCount++;
        const trMeta = document.createElement('tr');
        trMeta.className = 'key-meta-row';
        const trSecret = document.createElement('tr');
        trSecret.className = 'key-secret-row';
        bindKeyRowPairHover(trMeta, trSecret);

        const tdName = document.createElement('td');
        tdName.className = 'nowrap';
        const inlineRow = document.createElement('div');
        inlineRow.className = 'key-title-inline';
        const envNameSpan = document.createElement('span');
        envNameSpan.style.fontWeight = '500';
        envNameSpan.style.color = envActive ? 'var(--ink)' : 'var(--ink-muted)';
        envNameSpan.textContent = envLabel;
        const envTag = document.createElement('span');
        envTag.className = 'ver-pill mono';
        envTag.textContent = 'ENV';
        const envNsSpan = document.createElement('span');
        envNsSpan.className = 'mono';
        envNsSpan.style.fontSize = '11.5px';
        envNsSpan.style.color = 'var(--ink-muted)';
        envNsSpan.textContent = envKey.effectiveNamespace || 'key___env__';
        inlineRow.append(envNameSpan, envTag, envNsSpan);
        tdName.appendChild(inlineRow);

        const tdPolicy = buildPolicySummaryCell(
          ENV_KEY_ID,
          envLabel,
          Boolean(envKey.hasCustomPolicy),
          envKey.policySummary,
        );

        const tdScopes = document.createElement('td');
        tdScopes.className = 'nowrap';
        tdScopes.innerHTML = envActive
          ? `<div style="display:flex;align-items:center;gap:6px;"><span class="dot ok"></span><span class="scope-tag mono">${t('keys.allPermissions')}</span></div>`
          : `<div style="display:flex;align-items:center;gap:6px;"><span class="dot"></span><span class="scope-tag">${t('keys.ignoredTag')}</span></div>`;

        const tdLast = document.createElement('td');
        tdLast.className = 'nowrap tabular-nums';
        tdLast.style.fontSize = '12.5px';
        tdLast.style.color = 'var(--ink-secondary)';
        tdLast.textContent = envKey.lastUsedAt
          ? t('keys.usedCount', { rel: formatRelativeTime(envKey.lastUsedAt), n: envKey.useCount || 0 })
          : t('keys.neverUsed');

        const tdOps = document.createElement('td');
        tdOps.className = 'nowrap';
        tdOps.style.textAlign = 'right';
        const wrap = document.createElement('div');
        wrap.style.display = 'inline-flex';
        wrap.style.alignItems = 'center';
        wrap.style.gap = '6px';

        const policyBtn = document.createElement('button');
        policyBtn.type = 'button';
        policyBtn.className = 'text-act-btn';
        if (envKey.hasCustomPolicy) policyBtn.style.color = 'var(--accent)';
        policyBtn.textContent = t('keys.policyBtn');
        policyBtn.onclick = () => openKeyPolicyModal(ENV_KEY_ID, envLabel);

        const toggleEnvBtn = document.createElement('button');
        toggleEnvBtn.type = 'button';
        toggleEnvBtn.className = 'text-act-btn';
        toggleEnvBtn.textContent = envKey.ignored ? t('keys.enableEnv') : t('keys.ignoreEnv');
        toggleEnvBtn.onclick = async () => {
          const nextIgnore = !envKey.ignored;
          if (nextIgnore) {
            const ok = await confirmModal({
              title: t('keys.confirmIgnoreEnvTitle'),
              message: t('keys.confirmIgnoreEnvMsg'),
              confirmText: t('keys.confirmIgnoreEnvBtn'),
              danger: true,
            });
            if (!ok) return;
          }
          try {
            await api.setEnvPolicy(nextIgnore);
            showToast(nextIgnore ? t('keys.envIgnoredToast') : t('keys.envRestoredToast'), 'ok');
            await loadKeys();
          } catch (err) {
            showToast(err.message || t('keys.switchPolicyFail'), 'err');
          }
        };

        wrap.append(policyBtn, toggleEnvBtn);
        tdOps.appendChild(wrap);

        trMeta.append(tdName, tdPolicy, tdScopes, tdLast, tdOps);
        trSecret.appendChild(
          buildSecretRowCell({
            id: ENV_KEY_ID,
            name: envLabel,
            prefix: envKey.prefix || '',
            suffix: envKey.suffix || '',
            masked: envKey.masked || 'agc_env••••••••',
            secretLength: envKey.secretLength || 0,
            sealState: 'ok',
          }),
        );
        tbody.append(trMeta, trSecret);
      }
    }

    // 2. Named API keys
    allKeys.forEach((k) => {
      const isActive = k.enabled && !k.expired;
      if (filterMode === 'active' && !isActive) return;
      if (filterMode === 'disabled' && isActive) return;
      if (q) {
        const sumText = Array.isArray(k.policySummary) ? k.policySummary.join(' ') : '';
        const hay = `${k.name} ${k.caller || ''} ${k.namespace || ''} ${k.effectiveNamespace || ''} ${sumText} ${k.prefix} ${k.suffix}`.toLowerCase();
        if (!hay.includes(q)) return;
      }
      rowCount++;

      const selectThisKey = () => {
        selectedKey = k;
        if ((k.scopes || []).includes('browser:probe') && !(k.scopes || []).includes('browser:control')) {
          snippetTab = 'openbox';
        } else if ((k.scopes || []).includes('browser:launch')) {
          snippetTab = 'panel';
        }
        syncSnippetTabButtons();
        renderSnippet();
      };

      const trMeta = document.createElement('tr');
      trMeta.className = 'key-meta-row';
      trMeta.style.cursor = 'pointer';
      trMeta.onclick = selectThisKey;

      const trSecret = document.createElement('tr');
      trSecret.className = 'key-secret-row';
      trSecret.style.cursor = 'pointer';
      trSecret.onclick = selectThisKey;

      bindKeyRowPairHover(trMeta, trSecret);

      const tdName = document.createElement('td');
      tdName.className = 'nowrap';
      const inlineRow = document.createElement('div');
      inlineRow.className = 'key-title-inline';

      const titleSpan = document.createElement('span');
      titleSpan.style.fontWeight = '500';
      titleSpan.style.color = isActive ? 'var(--ink)' : 'var(--ink-muted)';
      titleSpan.textContent = k.name;

      const nsSpan = document.createElement('span');
      nsSpan.className = 'mono';
      nsSpan.style.fontSize = '11.5px';
      nsSpan.style.color = k.namespace ? 'var(--accent)' : 'var(--ink-muted)';
      nsSpan.textContent = k.namespace || k.effectiveNamespace || `key_${k.id}`;

      inlineRow.append(titleSpan, nsSpan);
      tdName.appendChild(inlineRow);

      const tdPolicy = buildPolicySummaryCell(
        k.id,
        k.name,
        Boolean(k.hasCustomPolicy),
        k.policySummary,
      );

      const tdScopes = document.createElement('td');
      tdScopes.className = 'nowrap';
      const scWrap = document.createElement('div');
      scWrap.style.display = 'inline-flex';
      scWrap.style.alignItems = 'center';
      scWrap.style.gap = '5px';

      const stDot = document.createElement('span');
      stDot.className = k.expired ? 'dot err' : (k.enabled ? 'dot ok' : 'dot');
      stDot.title = k.expired ? t('keys.statusExpired') : (k.enabled ? t('keys.statusEnabled') : t('keys.statusDisabled'));
      scWrap.appendChild(stDot);

      (k.scopes || []).forEach((sc) => {
        const sp = document.createElement('span');
        sp.className = 'scope-tag mono';
        sp.textContent = sc.replace('browser:', '');
        scWrap.appendChild(sp);
      });
      tdScopes.appendChild(scWrap);

      const tdLast = document.createElement('td');
      tdLast.className = 'nowrap tabular-nums';
      tdLast.style.fontSize = '12.5px';
      tdLast.style.color = 'var(--ink-secondary)';
      tdLast.textContent = k.lastUsedAt
        ? (k.useCount
          ? t('keys.usedCount', { rel: formatRelativeTime(k.lastUsedAt), n: k.useCount })
          : formatRelativeTime(k.lastUsedAt))
        : t('keys.neverUsed');

      const tdOps = document.createElement('td');
      tdOps.className = 'nowrap';
      tdOps.style.textAlign = 'right';
      const opsBox = document.createElement('div');
      opsBox.style.display = 'inline-flex';
      opsBox.style.alignItems = 'center';
      opsBox.style.gap = '4px';

      const policyBtn = document.createElement('button');
      policyBtn.type = 'button';
      policyBtn.className = 'text-act-btn';
      if (k.hasCustomPolicy) {
        policyBtn.style.color = 'var(--accent)';
        policyBtn.style.fontWeight = '600';
      }
      policyBtn.textContent = t('keys.policyBtn');
      policyBtn.onclick = (e) => {
        e.stopPropagation();
        openKeyPolicyModal(k.id, k.name);
      };

      const editBtn = document.createElement('button');
      editBtn.type = 'button';
      editBtn.className = 'text-act-btn';
      editBtn.textContent = t('common.edit');
      editBtn.onclick = (e) => {
        e.stopPropagation();
        openEditKeyModal(k);
      };

      const toggleBtn = document.createElement('button');
      toggleBtn.type = 'button';
      toggleBtn.className = 'text-act-btn';
      toggleBtn.textContent = k.enabled ? t('common.disable') : t('common.enable');
      toggleBtn.onclick = async (e) => {
        e.stopPropagation();
        try {
          await api.updateKey(k.id, { enabled: !k.enabled });
          showToast(
            t('keys.toggledKeyToast', {
              state: k.enabled ? t('keys.stateDisabledVerb') : t('keys.stateEnabledVerb'),
              name: k.name,
            }),
            'ok',
          );
          await loadKeys();
        } catch (err) {
          showToast(err.message || t('keys.toggleKeyFail'), 'err');
        }
      };

      const delBtn = document.createElement('button');
      delBtn.type = 'button';
      delBtn.className = 'text-act-btn danger';
      delBtn.textContent = t('keys.revokeBtn');
      delBtn.onclick = async (e) => {
        e.stopPropagation();
        const ok = await confirmModal({
          title: t('keys.confirmRevokeTitle'),
          message: t('keys.confirmRevokeMsg', { name: k.name, masked: k.masked }),
          confirmText: t('keys.confirmRevokeBtn'),
          danger: true,
        });
        if (!ok) return;
        try {
          await api.deleteKey(k.id);
          revealedMap.delete(k.id);
          if (selectedKey && selectedKey.id === k.id) selectedKey = null;
          showToast(t('keys.revokedKeyToast', { name: k.name }), 'ok');
          await loadKeys();
        } catch (err) {
          showToast(err.message || t('keys.revokeKeyFail'), 'err');
        }
      };

      opsBox.append(policyBtn, editBtn, toggleBtn, delBtn);
      tdOps.appendChild(opsBox);

      trMeta.append(tdName, tdPolicy, tdScopes, tdLast, tdOps);
      trSecret.appendChild(
        buildSecretRowCell({
          id: k.id,
          name: k.name,
          prefix: k.prefix || '',
          suffix: k.suffix || '',
          masked: k.masked || '',
          secretLength: k.secretLength || DEFAULT_API_KEY_LENGTH,
          sealState: k.sealState,
        }),
      );
      tbody.append(trMeta, trSecret);
    });

    if (rowCount === 0) {
      tbody.innerHTML = `<tr><td colspan="5" class="empty-box">${t('keys.emptyMatch')}</td></tr>`;
    }
  };

  const syncSnippetTabButtons = () => {
    container.querySelectorAll('#snippet-tabs .seg-btn').forEach((b) => {
      b.classList.toggle('is-active', b.dataset.tab === snippetTab);
    });
  };

  const openCreateKeyModal = () => {
    openModal((dialog) => {
      let activePreset = 'panel';
      const presets = getPresets();
      const selectedScopes = new Set(presets[0].scopes);

      dialog.innerHTML = `
        <div class="modal-head">
          <h3 class="modal-title">${t('keys.createModalTitle')}</h3>
          <button type="button" class="icon-btn" data-close aria-label="${t('common.close')}">${icons.close}</button>
        </div>
        <form id="create-key-form" class="modal-form">
          <div class="modal-body modal-body-stack">
            <div class="field">
              <label class="field-label" for="ck-name">${t('keys.fieldName')}</label>
              <input class="input" id="ck-name" type="text" maxlength="64" placeholder="${t('keys.createNamePlaceholder')}" required />
            </div>
            <div class="split-grid-2">
              <div class="field">
                <label class="field-label" for="ck-namespace">${t('keys.fieldNsOpt')}</label>
                <input class="input mono" id="ck-namespace" type="text" maxlength="32" placeholder="${t('keys.createNsPlaceholder')}" />
              </div>
              <div class="field">
                <label class="field-label" for="ck-exp">${t('keys.fieldExpiry')}</label>
                <select class="select" id="ck-exp">
                  <option value="0">${t('keys.expNever')}</option>
                  <option value="30">${t('keys.expDays', { n: 30 })}</option>
                  <option value="90">${t('keys.expDays', { n: 90 })}</option>
                  <option value="365">${t('keys.expDays', { n: 365 })}</option>
                </select>
              </div>
            </div>
            <input id="ck-caller" type="hidden" value="ange-panel" />
            <div class="field">
              <span class="field-label">${t('keys.fieldPreset')}</span>
              <div class="preset-grid" id="ck-presets"></div>
            </div>
            <div class="field">
              <span class="field-label">${t('keys.fieldFineScopes')}</span>
              <div id="ck-scopes" style="display:flex;flex-direction:column;gap:7px;padding:10px 12px;border-radius:var(--r-sm);background:var(--surface-well);border:1px solid var(--border);"></div>
            </div>
          </div>
          <div class="modal-foot">
            <button type="button" class="btn" data-cancel>${t('common.cancel')}</button>
            <button type="submit" class="btn btn-primary">${icons.key}<span>${t('keys.issueBtn')}</span></button>
          </div>
        </form>
      `;

      const callerInput = dialog.querySelector('#ck-caller');
      const nsInput = dialog.querySelector('#ck-namespace');
      const presetBox = dialog.querySelector('#ck-presets');
      const scopesBox = dialog.querySelector('#ck-scopes');

      const paintScopesAndPresets = () => {
        presetBox.innerHTML = '';
        presets.forEach((p) => {
          const btn = document.createElement('button');
          btn.type = 'button';
          btn.className = p.id === activePreset ? 'preset-btn is-active' : 'preset-btn';
          btn.innerHTML = `<span class="preset-btn-title">${p.title}</span><span class="preset-btn-sub">${p.sub}</span>`;
          btn.onclick = () => {
            activePreset = p.id;
            selectedScopes.clear();
            p.scopes.forEach((s) => selectedScopes.add(s));
            callerInput.value = p.caller;
            paintScopesAndPresets();
          };
          presetBox.appendChild(btn);
        });

        scopesBox.innerHTML = '';
        getScopeMeta().forEach((sm) => {
          const lbl = document.createElement('label');
          lbl.style.display = 'flex';
          lbl.style.alignItems = 'center';
          lbl.style.justifyContent = 'space-between';
          lbl.style.gap = '10px';
          lbl.style.cursor = 'pointer';
          lbl.style.fontSize = '12.5px';

          const left = document.createElement('span');
          left.style.display = 'inline-flex';
          left.style.alignItems = 'center';
          left.style.gap = '8px';

          const cb = document.createElement('input');
          cb.type = 'checkbox';
          cb.checked = selectedScopes.has(sm.id);
          cb.onchange = () => {
            if (cb.checked) selectedScopes.add(sm.id);
            else selectedScopes.delete(sm.id);
            activePreset = '';
            paintScopesAndPresets();
          };

          const code = document.createElement('code');
          code.className = 'mono';
          code.style.fontWeight = '600';
          code.textContent = sm.id;
          left.append(cb, code);

          const desc = document.createElement('span');
          desc.className = 'mono';
          desc.style.fontSize = '11px';
          desc.style.color = 'var(--ink-muted)';
          desc.textContent = sm.desc;

          lbl.append(left, desc);
          scopesBox.appendChild(lbl);
        });
      };

      paintScopesAndPresets();
      dialog.querySelector('[data-close]').onclick = closeModal;
      dialog.querySelector('[data-cancel]').onclick = closeModal;
      dialog.querySelector('#ck-name').focus();

      dialog.querySelector('#create-key-form').addEventListener('submit', async (e) => {
        e.preventDefault();
        const name = dialog.querySelector('#ck-name').value.trim();
        const caller = callerInput.value.trim();
        const nsCheck = validateNamespaceInput(nsInput.value);
        const expiresInDays = parseInt(dialog.querySelector('#ck-exp').value, 10) || 0;
        if (!name) {
          showToast(t('keys.nameRequiredWarn'), 'warn');
          return;
        }
        if (!nsCheck.ok) {
          showToast(nsCheck.message, 'warn');
          nsInput.focus();
          return;
        }
        if (selectedScopes.size === 0) {
          showToast(t('keys.scopeRequiredWarn'), 'warn');
          return;
        }
        const submitBtn = dialog.querySelector('button[type="submit"]');
        submitBtn.disabled = true;
        try {
          const payload = {
            name,
            caller,
            scopes: Array.from(selectedScopes),
            expiresInDays,
          };
          if (nsCheck.value) payload.namespace = nsCheck.value;
          const res = await api.createKey(payload);
          closeModal();
          if (res.item && res.key) {
            revealedMap.set(res.item.id, {
              plain: res.key,
              expiresAtMs: Date.now() + 30 * 1000,
            });
            selectedKey = res.item;
          }
          showToast(t('keys.issuedToast', { name }), 'ok');
          await loadKeys();
        } catch (err) {
          showToast(err.message || t('keys.issueFail'), 'err');
          submitBtn.disabled = false;
        }
      });
    });
  };

  const loadKeys = async () => {
    try {
      const data = await api.listKeys();
      if (disposed) return;
      if (typeof data.publicUrl === 'string') {
        configuredPublicUrl = data.publicUrl.trim();
        if (ctx.bootstrap && typeof ctx.bootstrap === 'object') {
          ctx.bootstrap.publicUrl = data.publicUrl;
        }
      }
      allKeys = Array.isArray(data.keys) ? data.keys : [];
      envKey = data.envKey || {
        configured: Boolean(data.envKeyConfigured),
        ignored: Boolean(data.ignoreEnvApiSecret),
        masked: data.envKeyMasked || '',
        secretLength: data.envKeySecretLength || 0,
        effectiveNamespace: 'key___env__',
        useCount: 0,
      };
      if (!selectedKey && allKeys.length > 0) {
        selectedKey = allKeys[0];
      } else if (selectedKey) {
        selectedKey = allKeys.find((k) => k.id === selectedKey.id) || allKeys[0] || null;
      }
      renderTable();
      renderSnippet();
    } catch (err) {
      if (!disposed) showToast(err.message || t('keys.loadFail'), 'err');
    }
  };

  container.querySelector('#keys-search').addEventListener('input', (e) => {
    searchQuery = e.target.value.trim();
    renderTable();
  });

  container.querySelectorAll('#keys-filter-group .seg-btn').forEach((btn) => {
    btn.onclick = () => {
      filterMode = btn.dataset.filter;
      renderTable();
    };
  });

  container.querySelectorAll('#snippet-tabs .seg-btn').forEach((btn) => {
    btn.onclick = () => {
      snippetTab = btn.dataset.tab;
      syncSnippetTabButtons();
      renderSnippet();
    };
  });

  container.querySelector('#snippet-copy-masked').onclick = () => {
    copyToClipboard(container.querySelector('#snippet-pre').textContent, t('keys.copiedSnippet'));
  };

  container.querySelector('#snippet-copy-real').onclick = async () => {
    if (!selectedKey) return;
    const cur = revealedMap.get(selectedKey.id);
    let plain = cur && cur.expiresAtMs > Date.now() ? cur.plain : '';
    if (!plain) {
      try {
        const res = await api.revealKey(selectedKey.id, 'copy');
        plain = res.key;
      } catch (err) {
        showToast(err.message || t('keys.getRealKeyFail'), 'err');
        return;
      }
    }
    await copyToClipboard(buildSnippetText(plain), t('keys.copiedRealSnippet', { name: selectedKey.name }));
  };

  // 1s ticker updates 30s auto-remask countdown badges and scrubs expired plaintexts
  const countdownId = setInterval(() => {
    if (revealedMap.size === 0) return;
    const now = Date.now();
    let expiredAny = false;
    for (const [id, entry] of revealedMap.entries()) {
      if (now >= entry.expiresAtMs) {
        revealedMap.delete(id);
        expiredAny = true;
      } else {
        const badge = container.querySelector(`[data-countdown-for="${id}"]`);
        if (badge) {
          badge.textContent = `${Math.max(1, Math.ceil((entry.expiresAtMs - now) / 1000))}s`;
        }
      }
    }
    if (expiredAny) {
      renderTable();
      renderSnippet();
    }
  }, 1000);

  loadKeys();

  return () => {
    disposed = true;
    clearInterval(countdownId);
    clearAllRevealed();
  };
}
