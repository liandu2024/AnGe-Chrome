// Module 3: Real-Browser Diagnostic Probe Lab (views/probe.js)
import { t } from '../i18n.js';

export function renderProbeView(container, ctx) {
  const {
    api,
    icons,
    showToast,
    copyToClipboard,
    openModal,
    closeModal,
    launchCloudBrowser,
    setTopbar,
  } = ctx;

  let disposed = false;
  let running = false;
  let wantScreenshot = true;
  let recordConsole = true;
  let activeDiagTab = 'failed';
  let lastResult = null;

  const renderEmptyResult = () => {
    const area = container.querySelector('#probe-result-area');
    if (!area) return;
    const box = document.createElement('div');
    box.className = 'card card-pad empty-box';
    box.textContent = t('probe.emptyIntro');
    area.innerHTML = '';
    area.appendChild(box);
  };

  const syncTopbar = () => {
    setTopbar({
      title: t('nav.probe'),
      meta: running
        ? (slot) => {
            const b = document.createElement('span');
            b.className = 'badge warn';
            const dot = document.createElement('span');
            dot.className = 'dot warn';
            const txt = document.createElement('span');
            txt.textContent = t('probe.runningBadge');
            b.append(dot, txt);
            slot.appendChild(b);
          }
        : null,
      actions: [
        {
          id: 'probe-clear-btn',
          label: t('probe.clearBtn'),
          disabled: running || !lastResult,
          onClick: () => {
            lastResult = null;
            const promptBox = container.querySelector('#probe-allowlist-prompt');
            if (promptBox) {
              promptBox.hidden = true;
              promptBox.innerHTML = '';
            }
            renderEmptyResult();
            syncTopbar();
            showToast(t('probe.clearedToast'), 'ok');
          },
        },
        {
          id: 'probe-topbar-run-btn',
          label: running ? t('probe.runningBtn') : t('probe.runBtn'),
          icon: icons.play,
          primary: true,
          disabled: running,
          onClick: () => executeProbe({ keepTab: false, addProxyToAllowlist: false }),
        },
      ],
    });
  };

  const defaultSampleUrl = ['https:', '', ['www', 'google', 'com'].join('.')].join('/');

  container.innerHTML = `
    <section class="card card-pad" style="display:flex;flex-direction:column;gap:12px;">
      <form id="probe-form" style="display:flex;flex-wrap:wrap;align-items:center;gap:8px;">
        <div class="input-group" style="flex:1;min-width:240px;">
          <span class="input-lead-ico">${icons.globe}</span>
          <input
            type="url"
            class="input well with-lead mono"
            id="probe-url"
            placeholder="${t('probe.urlPlaceholder')}"
            required
          />
        </div>
        <button type="button" class="btn" id="probe-takeover-btn" title="${t('probe.takeoverTitle')}">
          ${icons.hand}
          <span>${t('probe.takeoverBtn')}</span>
        </button>
      </form>

      <div style="display:flex;flex-wrap:wrap;align-items:center;gap:16px;font-size:12.5px;color:var(--ink-secondary);">
        <label style="display:inline-flex;align-items:center;gap:6px;">
          <span>${t('probe.waitLabel')}</span>
          <input type="number" class="input well mono" id="probe-wait" min="0" max="10000" step="100" value="1500" style="width:76px;padding:4px 8px;text-align:right;" />
          <span class="mono" style="color:var(--ink-muted);">ms</span>
        </label>

        <label style="display:inline-flex;align-items:center;gap:6px;">
          <span>${t('probe.timeoutLabel')}</span>
          <input type="number" class="input well mono" id="probe-timeout" min="3000" max="45000" step="1000" value="20000" style="width:82px;padding:4px 8px;text-align:right;" />
          <span class="mono" style="color:var(--ink-muted);">ms</span>
        </label>

        <label style="display:inline-flex;align-items:center;gap:6px;">
          <span>${t('probe.proxyLabel')}</span>
          <input
            type="text"
            class="input well mono"
            id="probe-proxy"
            list="probe-proxy-datalist"
            placeholder="${t('probe.proxyPlaceholder')}"
            style="width:190px;padding:4px 9px;font-size:12px;"
          />
          <datalist id="probe-proxy-datalist"></datalist>
        </label>

        <label style="display:inline-flex;align-items:center;gap:6px;cursor:pointer;color:var(--ink);">
          <input type="checkbox" id="probe-shot-cb" checked />
          <span>${t('probe.captureShot')}</span>
        </label>

        <label style="display:inline-flex;align-items:center;gap:6px;cursor:pointer;color:var(--ink);">
          <input type="checkbox" id="probe-console-cb" checked />
          <span>${t('probe.captureConsole')}</span>
        </label>
      </div>
    </section>

    <div id="probe-allowlist-prompt" hidden></div>

    <div id="probe-result-area"></div>
  `;

  container.querySelector('#probe-url').value = defaultSampleUrl;

  renderEmptyResult();
  syncTopbar();

  const shotCb = container.querySelector('#probe-shot-cb');
  const consoleCb = container.querySelector('#probe-console-cb');
  shotCb.onchange = () => {
    wantScreenshot = shotCb.checked;
  };
  consoleCb.onchange = () => {
    recordConsole = consoleCb.checked;
  };

  // Pre-populate allowed proxy suggestions
  api.getSettings().then((data) => {
    if (disposed || !data || !data.settings) return;
    const dl = container.querySelector('#probe-proxy-datalist');
    dl.innerHTML = '';
    (data.settings.allowedProbeProxies || []).forEach((entry) => {
      const opt = document.createElement('option');
      if (entry.includes('://')) {
        opt.value = entry;
      } else if (entry.includes(':')) {
        opt.value = `http://${entry}`;
      } else if (!entry.includes('/')) {
        opt.value = `socks5://${entry}:1080`;
      }
      if (opt.value) dl.appendChild(opt);
    });
  }).catch(() => {});

  const openScreenshotLightbox = (b64, title) => {
    openModal((dialog) => {
      dialog.innerHTML = `
        <div class="modal-head">
          <h3 class="modal-title mono" style="font-size:13.5px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;"></h3>
          <button type="button" class="icon-btn" data-close aria-label="${t('common.close')}">${icons.close}</button>
        </div>
        <div class="modal-body">
          <div style="border:1px solid var(--border);border-radius:var(--r-md);overflow:hidden;background:var(--surface-well);">
            <img style="display:block;width:100%;height:auto;" alt="${t('probe.fullShotAlt')}" />
          </div>
        </div>
      `;
      dialog.querySelector('.modal-title').textContent = title || t('probe.shotPreviewTitle');
      dialog.querySelector('img').src = `data:image/png;base64,${b64}`;
      dialog.querySelector('[data-close]').onclick = closeModal;
    }, { wide: true });
  };

  const downloadScreenshot = (b64, targetUrl) => {
    let host = 'page';
    try {
      host = new URL(targetUrl).hostname.replace(/[^a-zA-Z0-9.-]/g, '_') || 'page';
    } catch (_) {}
    const a = document.createElement('a');
    a.href = `data:image/png;base64,${b64}`;
    a.download = `ange-chrome-probe-${host}.png`;
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    showToast(t('probe.downloadedToast', { name: a.download }), 'ok');
  };

  const renderProbeResult = (res) => {
    lastResult = res;
    syncTopbar();
    const area = container.querySelector('#probe-result-area');
    const failed = Array.isArray(res.failedRequests) ? res.failedRequests : [];
    const errors = recordConsole && Array.isArray(res.consoleErrors) ? res.consoleErrors : [];
    const totalIssues = failed.length + errors.length;
    const hasShot = Boolean(res.screenshotBase64);
    const approxKB = hasShot ? ((res.screenshotBase64.length * 0.75) / 1024).toFixed(1) : '0';

    const statusBadgeClass = res.ok ? 'badge ok mono' : 'badge err mono';
    const statusText = res.status ? String(res.status) : (res.ok ? 'OK' : 'ERR');

    area.innerHTML = `
      <div class="probe-v2-grid">
        <div style="display:flex;flex-direction:column;gap:var(--card-gap);min-width:0;">
          <div class="probe-kpi-4">
            <div class="card card-pad">
              <div style="font-size:11.5px;color:var(--ink-secondary);">${t('probe.metricHttp')}</div>
              <div style="margin-top:6px;"><span class="${statusBadgeClass}" id="pr-status-pill"></span></div>
            </div>
            <div class="card card-pad">
              <div style="font-size:11.5px;color:var(--ink-secondary);">${t('probe.metricElapsed')}</div>
              <div class="mono tabular-nums" style="margin-top:6px;font-size:16px;font-weight:600;" id="pr-elapsed"></div>
            </div>
            <div class="card card-pad">
              <div style="font-size:11.5px;color:var(--ink-secondary);">${t('probe.metricExitIp')}</div>
              <div class="mono tabular-nums" style="margin-top:6px;font-size:15px;font-weight:600;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;" id="pr-ip"></div>
            </div>
            <div class="card card-pad">
              <div style="font-size:11.5px;color:var(--ink-secondary);">${t('probe.metricErrors')}</div>
              <div class="mono tabular-nums" style="margin-top:6px;font-size:16px;font-weight:600;" id="pr-err-count"></div>
            </div>
          </div>

          <section class="card" style="overflow:hidden;">
            <div class="diag-tabs" role="tablist">
              <button type="button" class="diag-tab" data-dtab="failed">${t('probe.tabFailed', { n: failed.length })}</button>
              <button type="button" class="diag-tab" data-dtab="console">${t('probe.tabConsole', { n: errors.length })}</button>
              <button type="button" class="diag-tab" data-dtab="meta">${t('probe.tabMeta')}</button>
              <button type="button" class="diag-tab" data-dtab="body">${t('probe.tabBody')}</button>
              <button type="button" class="diag-tab" data-dtab="json">${t('probe.tabJson')}</button>
            </div>
            <div id="pr-tab-body" class="card-pad" style="min-height:170px;"></div>
          </section>
        </div>

        <section class="card" style="overflow:hidden;display:flex;flex-direction:column;">
          <div class="card-head">
            <div style="display:flex;align-items:center;gap:8px;min-width:0;">
              <h2 class="card-title">${t('probe.shotPreviewTitle')}</h2>
              <span class="ver-pill mono">${hasShot ? `${approxKB} KB` : t('probe.shotDisabled')}</span>
            </div>
            <div style="display:flex;align-items:center;gap:4px;" id="pr-shot-actions"></div>
          </div>

          <div class="card-pad" style="background:var(--surface-well);" id="pr-shot-box"></div>

          <div style="padding:12px var(--card-pad-x);border-top:1px solid var(--border);display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px;font-size:12px;">
            <span style="color:var(--ink-muted);">${t('probe.captchaHint')}</span>
            <button type="button" class="topbar-link" id="pr-enter-desktop-btn" style="color:var(--accent);font-weight:600;">
              ${t('probe.cloudTakeoverLink')}
            </button>
          </div>
        </section>
      </div>
    `;

    area.querySelector('#pr-status-pill').textContent = statusText;
    area.querySelector('#pr-elapsed').textContent = `${res.elapsedMs || 0} ms`;
    const ipEl = area.querySelector('#pr-ip');
    ipEl.textContent = res.remoteIp || '—';
    ipEl.title = res.remoteIp || '';
    const errCountEl = area.querySelector('#pr-err-count');
    errCountEl.textContent = String(totalIssues);
    errCountEl.style.color = totalIssues > 0 ? 'var(--warn)' : 'var(--ink)';

    const shotBox = area.querySelector('#pr-shot-box');
    const shotActs = area.querySelector('#pr-shot-actions');
    if (hasShot) {
      const zoomBtn = document.createElement('button');
      zoomBtn.type = 'button';
      zoomBtn.className = 'text-act-btn';
      zoomBtn.textContent = t('probe.zoomShot');
      zoomBtn.onclick = () => openScreenshotLightbox(res.screenshotBase64, res.finalUrl || res.url);

      const dlBtn = document.createElement('button');
      dlBtn.type = 'button';
      dlBtn.className = 'text-act-btn';
      dlBtn.textContent = t('probe.downloadPng');
      dlBtn.onclick = () => downloadScreenshot(res.screenshotBase64, res.finalUrl || res.url);
      shotActs.append(zoomBtn, dlBtn);

      shotBox.innerHTML = `<div class="browser-frame"><img class="shot-img" alt="${t('probe.shotAlt')}" /></div>`;
      const img = shotBox.querySelector('img');
      img.src = `data:image/png;base64,${res.screenshotBase64}`;
      img.onclick = () => openScreenshotLightbox(res.screenshotBase64, res.finalUrl || res.url);
    } else {
      const empty = document.createElement('div');
      empty.className = 'empty-box';
      empty.style.padding = '36px 12px';
      empty.textContent = t('probe.shotNotEnabledBox');
      shotBox.innerHTML = '';
      shotBox.appendChild(empty);
    }

    let unusedLaunchPath = res.launchPath || '';
    area.querySelector('#pr-enter-desktop-btn').onclick = () => {
      if (unusedLaunchPath) {
        const ticketUrl = unusedLaunchPath;
        unusedLaunchPath = '';
        window.open(ticketUrl, '_blank', 'noopener');
      } else {
        launchCloudBrowser(res.finalUrl || res.url || '');
      }
    };

    const paintDiagTab = () => {
      area.querySelectorAll('.diag-tab').forEach((b) => {
        b.classList.toggle('is-active', b.dataset.dtab === activeDiagTab);
      });
      const body = area.querySelector('#pr-tab-body');
      body.innerHTML = '';

      if (activeDiagTab === 'failed') {
        if (failed.length === 0) {
          const empty = document.createElement('div');
          empty.className = 'empty-box';
          empty.style.padding = '24px 10px';
          empty.textContent = t('probe.noFailedReqs');
          body.appendChild(empty);
        } else {
          const tblWrap = document.createElement('div');
          tblWrap.className = 'table-wrap';
          const tbl = document.createElement('table');
          tbl.className = 'data-table';
          tbl.innerHTML = `
            <thead>
              <tr>
                <th>${t('probe.colResource')}</th>
                <th>${t('probe.colType')}</th>
                <th>${t('probe.colStatus')}</th>
              </tr>
            </thead>
            <tbody></tbody>
          `;
          const tb = tbl.querySelector('tbody');
          failed.forEach((f) => {
            const tr = document.createElement('tr');
            const tdU = document.createElement('td');
            tdU.className = 'mono';
            tdU.style.fontSize = '12px';
            tdU.style.maxWidth = '320px';
            tdU.style.overflow = 'hidden';
            tdU.style.textOverflow = 'ellipsis';
            tdU.style.whiteSpace = 'nowrap';
            tdU.title = f.url || '';
            tdU.textContent = f.url || '-';

            const tdT = document.createElement('td');
            tdT.className = 'mono nowrap';
            tdT.style.fontSize = '12px';
            tdT.style.color = 'var(--ink-muted)';
            tdT.textContent = f.type || 'Resource';

            const tdS = document.createElement('td');
            tdS.className = 'mono nowrap';
            tdS.style.fontSize = '12px';
            tdS.style.color = 'var(--err)';
            tdS.textContent = f.status ? `HTTP ${f.status}` : (f.errorText || 'FAILED');

            tr.append(tdU, tdT, tdS);
            tb.appendChild(tr);
          });
          tblWrap.appendChild(tbl);
          body.appendChild(tblWrap);
        }
      } else if (activeDiagTab === 'console') {
        if (!recordConsole) {
          const empty = document.createElement('div');
          empty.className = 'empty-box';
          empty.style.padding = '24px 10px';
          empty.textContent = t('probe.consoleNotEnabled');
          body.appendChild(empty);
        } else if (errors.length === 0) {
          const empty = document.createElement('div');
          empty.className = 'empty-box';
          empty.style.padding = '24px 10px';
          empty.textContent = t('probe.noConsoleErrors');
          body.appendChild(empty);
        } else {
          const list = document.createElement('div');
          list.style.display = 'flex';
          list.style.flexDirection = 'column';
          list.style.gap = '7px';
          errors.forEach((msg) => {
            const row = document.createElement('div');
            row.className = 'code-well mono';
            row.style.padding = '8px 10px';
            row.style.fontSize = '11.5px';
            row.style.color = 'var(--err)';
            row.textContent = msg;
            list.appendChild(row);
          });
          body.appendChild(list);
        }
      } else if (activeDiagTab === 'meta') {
        const rows = [
          [t('probe.metaReqUrl'), res.url || '-'],
          [t('probe.metaFinalUrl'), res.finalUrl || res.url || '-'],
          [t('probe.metaTitle'), res.title || t('common.untitled')],
          [t('probe.metaStatus'), res.status ? `HTTP ${res.status} ${res.statusText || ''}`.trim() : '-'],
          [t('probe.metaMime'), res.mimeType || '-'],
          [t('probe.metaRemoteIp'), res.remoteIp || '-'],
        ];
        const stack = document.createElement('div');
        stack.style.display = 'flex';
        stack.style.flexDirection = 'column';
        rows.forEach(([k, v], idx) => {
          const line = document.createElement('div');
          line.style.display = 'flex';
          line.style.justifyContent = 'space-between';
          line.style.gap = '14px';
          line.style.padding = '8px 2px';
          if (idx < rows.length - 1) line.style.borderBottom = '1px solid var(--border)';
          const kEl = document.createElement('span');
          kEl.style.color = 'var(--ink-muted)';
          kEl.style.fontSize = '12px';
          kEl.style.flexShrink = '0';
          kEl.textContent = k;
          const vEl = document.createElement('span');
          vEl.className = 'mono';
          vEl.style.fontSize = '12px';
          vEl.style.textAlign = 'right';
          vEl.style.wordBreak = 'break-all';
          vEl.textContent = v;
          line.append(kEl, vEl);
          stack.appendChild(line);
        });
        body.appendChild(stack);
      } else if (activeDiagTab === 'body') {
        const pre = document.createElement('pre');
        pre.className = 'code-well mono';
        pre.style.maxHeight = '220px';
        pre.style.whiteSpace = 'pre-wrap';
        pre.textContent = res.textSnippet || t('probe.noVisibleText');
        body.appendChild(pre);
      } else {
        const sanitized = { ...res };
        if (sanitized.screenshotBase64) {
          sanitized.screenshotBase64 = `<base64 PNG ${sanitized.screenshotBase64.length} chars>`;
        }
        const wrap = document.createElement('div');
        wrap.style.display = 'flex';
        wrap.style.flexDirection = 'column';
        wrap.style.gap = '8px';
        const cpBtn = document.createElement('button');
        cpBtn.type = 'button';
        cpBtn.className = 'btn btn-sm';
        cpBtn.style.alignSelf = 'flex-end';
        cpBtn.innerHTML = `${icons.copy}<span></span>`;
        cpBtn.querySelector('span').textContent = t('probe.copyJson');
        const jsonStr = JSON.stringify(sanitized, null, 2);
        cpBtn.onclick = () => copyToClipboard(jsonStr, t('probe.copiedJson'));
        const pre = document.createElement('pre');
        pre.className = 'code-well mono';
        pre.style.maxHeight = '220px';
        pre.textContent = jsonStr;
        wrap.append(cpBtn, pre);
        body.appendChild(wrap);
      }
    };

    area.querySelectorAll('.diag-tab').forEach((b) => {
      b.onclick = () => {
        activeDiagTab = b.dataset.dtab;
        paintDiagTab();
      };
    });
    paintDiagTab();
  };

  const executeProbe = async ({ keepTab = false, addProxyToAllowlist = false } = {}) => {
    if (running) return;
    const url = container.querySelector('#probe-url').value.trim();
    if (!url) {
      showToast(t('probe.enterUrlWarn'), 'warn');
      container.querySelector('#probe-url').focus();
      return;
    }
    const waitMs = parseInt(container.querySelector('#probe-wait').value, 10) || 0;
    const timeoutMs = parseInt(container.querySelector('#probe-timeout').value, 10) || 20000;
    const proxyServer = container.querySelector('#probe-proxy').value.trim();

    if (keepTab && proxyServer) {
      showToast(t('probe.takeoverProxyConflict'), 'warn');
      return;
    }

    const promptBox = container.querySelector('#probe-allowlist-prompt');
    promptBox.hidden = true;
    promptBox.innerHTML = '';

    running = true;
    const takeBtn = container.querySelector('#probe-takeover-btn');
    if (takeBtn) takeBtn.disabled = true;
    syncTopbar();

    try {
      const res = await api.runProbe({
        url,
        waitMs,
        timeoutMs,
        screenshot: wantScreenshot,
        proxyServer,
        keepTab,
        addProxyToAllowlist,
      });
      if (disposed) return;
      running = false;
      renderProbeResult(res);
      if (keepTab && res.launchPath) {
        showToast(t('probe.takeoverIssued'), 'ok');
        window.open(res.launchPath, '_blank', 'noopener');
      } else {
        const stDesc = res.status ? `HTTP ${res.status}` : t('probe.reportReturned');
        showToast(t('probe.doneToast', { status: stDesc, ms: res.elapsedMs || 0 }), res.ok ? 'ok' : 'warn');
      }
    } catch (err) {
      if (disposed) return;
      running = false;
      if (err.code === 'proxy_not_allowed' && proxyServer) {
        const candidate = (err.payload && err.payload.proxyHost) || proxyServer;
        promptBox.innerHTML = `
          <div class="card card-pad" style="display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:12px;border-color:var(--warn);">
            <div style="font-size:13px;color:var(--ink);" data-od3-msg></div>
            <button type="button" class="btn btn-primary btn-sm" id="od3-approve-run">
              ${icons.plus}
              <span>${t('probe.allowAndRun')}</span>
            </button>
          </div>
        `;
        const msgDiv = promptBox.querySelector('[data-od3-msg]');
        const hostCode = document.createElement('code');
        hostCode.className = 'mono';
        hostCode.id = 'od3-host';
        hostCode.textContent = candidate;
        msgDiv.append(
          document.createTextNode(t('probe.proxyNotAllowedPre')),
          hostCode,
          document.createTextNode(t('probe.proxyNotAllowedPost')),
        );
        promptBox.querySelector('#od3-approve-run').onclick = () =>
          executeProbe({ keepTab: false, addProxyToAllowlist: true });
        promptBox.hidden = false;
        showToast(t('probe.proxyAllowWarn'), 'warn');
      } else {
        showToast(err.message || t('probe.runFail'), 'err');
      }
    } finally {
      if (!disposed) {
        running = false;
        if (takeBtn) takeBtn.disabled = false;
        syncTopbar();
      }
    }
  };

  container.querySelector('#probe-form').addEventListener('submit', (e) => {
    e.preventDefault();
    executeProbe({ keepTab: false, addProxyToAllowlist: false });
  });

  container.querySelector('#probe-takeover-btn').onclick = () => {
    executeProbe({ keepTab: true, addProxyToAllowlist: false });
  };

  return () => {
    disposed = true;
    lastResult = null;
  };
}
