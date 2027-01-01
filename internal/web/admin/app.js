import { api, onUnauthorized, validNewPasswordLength } from './api.js';
import { icons } from './icons.js';
import {
  t,
  getLangMode,
  getResolvedLang,
  setLangMode,
  normalizeLangMode,
  onLangChange,
  setBrandNameForTitle,
} from './i18n.js';
import { renderOverviewView } from './views/overview.js';
import { renderKeysView } from './views/keys.js';
import { renderProbeView } from './views/probe.js';
import { renderSettingsView } from './views/settings.js';
import { renderAuditView } from './views/audit.js';
import { renderAboutView } from './views/about.js';

const THEME_STORAGE_KEY = 'ange_chrome_admin_theme';
const RADIUS_STORAGE_KEY = 'ange_chrome_admin_radius';
export const LAST_ROUTE_STORAGE_KEY = 'ange_chrome_admin_last_route';
const DEFAULT_UI_RADIUS = 16;
const MIN_UI_RADIUS = 0;
const MAX_UI_RADIUS = 28;
const FALLBACK_BRAND_NAME = 'AnGe-Chrome';
const FALLBACK_LOGO_PATH = '/brand/logo.svg';

const VALID_ROUTES = ['overview', 'keys', 'probe', 'settings', 'audit', 'about'];
const ROUTE_HASHES = {
  overview: '#/overview',
  keys: '#/keys',
  probe: '#/probe',
  settings: '#/settings',
  audit: '#/audit',
  about: '#/about',
};

const ROUTE_NAV_KEYS = {
  overview: 'nav.overview',
  keys: 'nav.keys',
  probe: 'nav.probe',
  settings: 'nav.settings',
  audit: 'nav.audit',
  about: 'nav.about',
};

const mediaDarkQuery = typeof window !== 'undefined' && window.matchMedia
  ? window.matchMedia('(prefers-color-scheme: dark)')
  : null;

function clampRadius(val) {
  const num = Number(val);
  if (!Number.isFinite(num)) return DEFAULT_UI_RADIUS;
  return Math.max(MIN_UI_RADIUS, Math.min(MAX_UI_RADIUS, Math.round(num)));
}

function readStoredRadius() {
  if (typeof localStorage === 'undefined') return DEFAULT_UI_RADIUS;
  try {
    const raw = localStorage.getItem(RADIUS_STORAGE_KEY);
    if (raw !== null && raw !== '') {
      return clampRadius(parseInt(raw, 10));
    }
  } catch (_) {}
  return DEFAULT_UI_RADIUS;
}

const state = {
  bootstrap: null,
  hasUpdate: false,
  route: 'overview',
  routeParam: '',
  sidebarStatus: null,
  sidebarPool: null,
  pollTimer: null,
  countdownTimer: null,
  activeCleanup: null,
  activeLangHandler: null,
  suppressLangBroadcast: false,
  themeMode: 'system',
  theme: 'light',
  savedLangMode: getLangMode(),
  savedRadius: readStoredRadius(),
  currentRadius: readStoredRadius(),
};

export function setGlobalHasUpdate(flag) {
  const next = Boolean(flag);
  state.hasUpdate = next;
  if (state.bootstrap && typeof state.bootstrap === 'object') {
    state.bootstrap.hasUpdate = next;
  }
  paintSidebarUpdateBadge();
}

function paintSidebarUpdateBadge() {
  if (typeof document === 'undefined') return;
  const pill = document.getElementById('side-ver-pill');
  const dot = document.getElementById('side-ver-dot');
  const aboutTabDot = document.getElementById('about-tab-upd-dot');
  if (dot) dot.hidden = !state.hasUpdate;
  if (aboutTabDot) aboutTabDot.hidden = !state.hasUpdate;
  if (pill) {
    pill.classList.toggle('has-update', Boolean(state.hasUpdate));
    pill.title = state.hasUpdate ? t('side.updateAvailableHint') : t('side.openUpdatesHint');
  }
}

export function applyGlobalRadius(val, persist = false) {
  const r = clampRadius(val);
  state.currentRadius = r;
  if (typeof document !== 'undefined' && document.documentElement) {
    document.documentElement.style.setProperty('--ui-radius', `${r}px`);
    document.documentElement.setAttribute('data-ui-radius', String(r));
  }
  if (persist) {
    state.savedRadius = r;
    if (state.bootstrap && typeof state.bootstrap === 'object') {
      state.bootstrap.uiRadius = r;
    }
    if (typeof localStorage !== 'undefined') {
      try {
        localStorage.setItem(RADIUS_STORAGE_KEY, String(r));
      } catch (_) {}
    }
  }
  return r;
}

export function commitGlobalUIPrefs({ uiLang, uiRadius } = {}) {
  if (uiRadius !== undefined && uiRadius !== null) {
    applyGlobalRadius(uiRadius, true);
  }
  if (uiLang !== undefined && uiLang !== null) {
    const cleanLang = normalizeLangMode(uiLang);
    state.savedLangMode = cleanLang;
    if (state.bootstrap && typeof state.bootstrap === 'object') {
      state.bootstrap.uiLang = cleanLang;
    }
    setLangMode(cleanLang, true);
  }
}

export function restoreSavedGlobalUIPrefs({ silentLang = false } = {}) {
  applyGlobalRadius(state.savedRadius, false);
  if (getLangMode() !== state.savedLangMode) {
    const prevSuppress = state.suppressLangBroadcast;
    if (silentLang) state.suppressLangBroadcast = true;
    try {
      setLangMode(state.savedLangMode, false);
    } finally {
      state.suppressLangBroadcast = prevSuppress;
    }
    if (silentLang) {
      syncShellChromeLabels();
    }
  }
}

// Apply stored radius synchronously on module init
applyGlobalRadius(state.savedRadius, false);

function readStoredThemeMode() {
  try {
    const raw = localStorage.getItem(THEME_STORAGE_KEY);
    if (raw === 'light' || raw === 'dark' || raw === 'system') return raw;
  } catch (_) {}
  return 'system';
}

function resolveEffectiveTheme(mode) {
  if (mode === 'light' || mode === 'dark') return mode;
  return mediaDarkQuery && mediaDarkQuery.matches ? 'dark' : 'light';
}

function applyThemeMode(mode, persist = false) {
  const normalized = mode === 'light' || mode === 'dark' ? mode : 'system';
  const resolved = resolveEffectiveTheme(normalized);
  state.themeMode = normalized;
  state.theme = resolved;
  if (typeof document !== 'undefined' && document.documentElement) {
    const root = document.documentElement;
    root.setAttribute('data-theme', resolved);
    root.setAttribute('data-theme-mode', normalized);
    root.style.colorScheme = resolved;
  }
  if (persist) {
    try {
      localStorage.setItem(THEME_STORAGE_KEY, normalized);
    } catch (_) {}
  }
  syncThemeControls();
}

function getThemeModeMeta(mode) {
  switch (mode) {
    case 'light':
      return { triggerLabel: t('theme.light'), menuLabel: t('theme.light'), iconKey: 'sun' };
    case 'dark':
      return { triggerLabel: t('theme.dark'), menuLabel: t('theme.dark'), iconKey: 'moon' };
    case 'system':
    default:
      return { triggerLabel: t('theme.systemShort'), menuLabel: t('theme.system'), iconKey: 'monitor' };
  }
}

let globalThemeDDListenersBound = false;

function closeAllThemeDropdowns(exceptWrap = null) {
  if (typeof document === 'undefined') return;
  document.querySelectorAll('.theme-dd').forEach((wrap) => {
    if (exceptWrap && wrap === exceptWrap) return;
    wrap.classList.remove('is-open');
    const trigger = wrap.querySelector('.theme-dd-trigger');
    const menu = wrap.querySelector('.theme-dd-menu');
    if (trigger) trigger.setAttribute('aria-expanded', 'false');
    if (menu) menu.hidden = true;
  });
}

function ensureGlobalThemeDropdownListeners() {
  if (globalThemeDDListenersBound || typeof document === 'undefined') return;
  globalThemeDDListenersBound = true;
  document.addEventListener('click', (e) => {
    const target = e.target;
    if (!target || typeof target.closest !== 'function' || !target.closest('.theme-dd')) {
      closeAllThemeDropdowns();
    }
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') {
      closeAllThemeDropdowns();
    }
  });
}

function syncThemeControls() {
  if (typeof document === 'undefined') return;
  const meta = getThemeModeMeta(state.themeMode);
  document.querySelectorAll('.theme-dd').forEach((wrap) => {
    const trigger = wrap.querySelector('.theme-dd-trigger');
    const menu = wrap.querySelector('.theme-dd-menu');
    const icoEl = wrap.querySelector('[data-theme-dd-ico]');
    const lblEl = wrap.querySelector('[data-theme-dd-label]');
    if (trigger) trigger.setAttribute('aria-label', t('theme.switchAria'));
    if (menu) menu.setAttribute('aria-label', t('theme.menuAria'));
    if (icoEl) icoEl.innerHTML = icons[meta.iconKey];
    if (lblEl) lblEl.textContent = meta.triggerLabel;
  });
  document.querySelectorAll('[data-theme-mode-btn]').forEach((btn) => {
    const m = btn.dataset.themeModeBtn;
    const active = m === state.themeMode;
    btn.classList.toggle('is-active', active);
    btn.setAttribute('aria-checked', String(active));
    const optLbl = btn.querySelector('[data-theme-opt-label]');
    if (optLbl) optLbl.textContent = getThemeModeMeta(m).menuLabel;
  });
}

export function buildThemeDropdownHTML({ direction = 'up', align = 'left' } = {}) {
  const meta = getThemeModeMeta(state.themeMode);
  const dirClass = direction === 'down' ? 'is-down' : 'is-up';
  const alignClass = align === 'right' ? 'is-right' : 'is-left';
  return `
    <div class="theme-dd" data-theme-dd>
      <button type="button" class="theme-dd-trigger" aria-haspopup="menu" aria-expanded="false" aria-label="${t('theme.switchAria')}">
        <span class="theme-dd-ico" data-theme-dd-ico>${icons[meta.iconKey]}</span>
        <span class="theme-dd-label" data-theme-dd-label>${meta.triggerLabel}</span>
        <span class="theme-dd-chevron">${icons.chevronDown}</span>
      </button>
      <div class="theme-dd-menu ${dirClass} ${alignClass}" role="menu" aria-label="${t('theme.menuAria')}" hidden>
        <button type="button" class="theme-dd-item" role="menuitemradio" data-theme-mode-btn="system">
          <span class="theme-dd-opt-main">${icons.monitor}<span data-theme-opt-label>${t('theme.system')}</span></span>
          <span class="theme-dd-check">${icons.checkSimple}</span>
        </button>
        <button type="button" class="theme-dd-item" role="menuitemradio" data-theme-mode-btn="light">
          <span class="theme-dd-opt-main">${icons.sun}<span data-theme-opt-label>${t('theme.light')}</span></span>
          <span class="theme-dd-check">${icons.checkSimple}</span>
        </button>
        <button type="button" class="theme-dd-item" role="menuitemradio" data-theme-mode-btn="dark">
          <span class="theme-dd-opt-main">${icons.moon}<span data-theme-opt-label>${t('theme.dark')}</span></span>
          <span class="theme-dd-check">${icons.checkSimple}</span>
        </button>
      </div>
    </div>
  `;
}

function bindThemeControls(scope) {
  ensureGlobalThemeDropdownListeners();
  scope.querySelectorAll('.theme-dd').forEach((wrap) => {
    const trigger = wrap.querySelector('.theme-dd-trigger');
    const menu = wrap.querySelector('.theme-dd-menu');
    if (trigger && menu) {
      trigger.onclick = (e) => {
        e.stopPropagation();
        const willOpen = menu.hidden;
        closeAllThemeDropdowns(wrap);
        wrap.classList.toggle('is-open', willOpen);
        trigger.setAttribute('aria-expanded', String(willOpen));
        menu.hidden = !willOpen;
      };
    }
    wrap.querySelectorAll('[data-theme-mode-btn]').forEach((btn) => {
      btn.onclick = (e) => {
        e.stopPropagation();
        applyThemeMode(btn.dataset.themeModeBtn, true);
        closeAllThemeDropdowns();
      };
    });
  });
  syncThemeControls();
}

// Initialize theme & subscribe to OS color-scheme changes for 'system' mode
applyThemeMode(readStoredThemeMode(), false);
if (mediaDarkQuery) {
  const onSystemThemeChange = () => {
    if (state.themeMode === 'system') {
      applyThemeMode('system', false);
    }
  };
  if (typeof mediaDarkQuery.addEventListener === 'function') {
    mediaDarkQuery.addEventListener('change', onSystemThemeChange);
  } else if (typeof mediaDarkQuery.addListener === 'function') {
    mediaDarkQuery.addListener(onSystemThemeChange);
  }
}

function resolveBrand() {
  const boot = state.bootstrap || {};
  const name = typeof boot.brandName === 'string' && boot.brandName.trim()
    ? boot.brandName.trim()
    : FALLBACK_BRAND_NAME;
  const logoSrc = typeof boot.logoData === 'string' && boot.logoData.trim()
    ? boot.logoData.trim()
    : (typeof boot.logoPath === 'string' && boot.logoPath.trim()
      ? boot.logoPath.trim()
      : FALLBACK_LOGO_PATH);
  return { name, logoSrc };
}

function hydrateBrandElements(scope) {
  const { name, logoSrc } = resolveBrand();
  scope.querySelectorAll('img[data-brand-logo]').forEach((img) => {
    img.src = logoSrc;
    img.alt = name;
  });
  scope.querySelectorAll('[data-brand-name]').forEach((el) => {
    el.textContent = name;
  });
  if (typeof document !== 'undefined' && logoSrc) {
    const favEl = document.getElementById('admin-favicon') || document.querySelector('link[rel="icon"]');
    if (favEl) favEl.href = logoSrc;
  }
}

// Top-center floating Toast bar
let toastTimer = null;
let toastExitTimer = null;
export function showToast(message, kind = 'ok') {
  const el = document.getElementById('floating-toast');
  const iconEl = document.getElementById('toast-icon');
  const textEl = document.getElementById('toast-text');
  if (!el || !textEl) return;

  el.dataset.kind = kind === 'ok' ? 'ok' : 'err';
  clearTimeout(toastTimer);
  clearTimeout(toastExitTimer);
  el.classList.remove('is-closing');
  iconEl.innerHTML = kind === 'ok' ? icons.check : icons.alert;
  textEl.textContent = message;
  el.hidden = false;

  const dismiss = () => {
    clearTimeout(toastTimer);
    el.classList.add('is-closing');
    toastExitTimer = setTimeout(() => { el.hidden = true; }, 200);
  };
  el.onclick = dismiss;
  toastTimer = setTimeout(dismiss, 3000);
}

// Clipboard helper with LAN HTTP fallback
export async function copyToClipboard(text, successMsg) {
  const okMsg = successMsg || t('common.copied');
  if (!text) {
    showToast(t('common.copyEmpty'), 'warn');
    return false;
  }
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      showToast(okMsg, 'ok');
      return true;
    }
  } catch (_) {}

  const ta = document.createElement('textarea');
  try {
    ta.value = text;
    ta.setAttribute('readonly', 'readonly');
    ta.style.position = 'fixed';
    ta.style.top = '-9999px';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.focus();
    ta.select();
    const ok = document.execCommand('copy');
    if (ok) {
      showToast(okMsg, 'ok');
      return true;
    }
  } catch (_) {
    // The same manual-copy fallback applies when execCommand throws.
  } finally {
    ta.value = '';
    ta.remove();
  }
  showToast(t('common.copyFallback'), 'warn');
  return false;
}

// Custom Modal & Confirm Dialog (Zero native alert/confirm/prompt)
let modalDismiss = null;
export function closeModal() {
  const modalRoot = document.getElementById('modal-root');
  if (!modalRoot) return;
  modalRoot.hidden = true;
  modalRoot.innerHTML = '';
  const dismiss = modalDismiss;
  modalDismiss = null;
  if (dismiss) dismiss();
}

export function openModal(buildFn, { wide = false, onDismiss = null } = {}) {
  closeModal();
  modalDismiss = onDismiss;
  const modalRoot = document.getElementById('modal-root');
  const dialog = document.createElement('div');
  dialog.className = wide ? 'modal-dialog wide' : 'modal-dialog';
  dialog.addEventListener('click', (e) => e.stopPropagation());
  modalRoot.appendChild(dialog);
  modalRoot.onclick = () => closeModal();
  buildFn(dialog, closeModal);
  modalRoot.hidden = false;
}

export function confirmModal({
  title,
  message = '',
  confirmText,
  cancelText,
  danger = false,
} = {}) {
  const resolvedTitle = title || t('common.confirmTitle');
  const resolvedConfirm = confirmText || t('common.confirm');
  const resolvedCancel = cancelText || t('common.cancel');
  return new Promise((resolve) => {
    const finish = (val) => {
      resolve(val);
      closeModal();
    };

    openModal((dialog) => {
      dialog.innerHTML = `
        <div class="modal-head">
          <h3 class="modal-title"></h3>
          <button type="button" class="icon-btn" data-close></button>
        </div>
        <div class="modal-body">
          <p style="margin:0;color:var(--ink-secondary);font-size:13px;line-height:1.6;" data-msg></p>
        </div>
        <div class="modal-foot">
          <button type="button" class="btn" data-cancel></button>
          <button type="button" class="btn ${danger ? 'btn-danger' : 'btn-primary'}" data-ok></button>
        </div>
      `;
      const closeBtn = dialog.querySelector('[data-close]');
      closeBtn.setAttribute('aria-label', t('common.close'));
      closeBtn.innerHTML = icons.close;
      dialog.querySelector('.modal-title').textContent = resolvedTitle;
      dialog.querySelector('[data-msg]').textContent = message;
      dialog.querySelector('[data-cancel]').textContent = resolvedCancel;
      dialog.querySelector('[data-ok]').textContent = resolvedConfirm;

      closeBtn.onclick = () => finish(false);
      dialog.querySelector('[data-cancel]').onclick = () => finish(false);
      dialog.querySelector('[data-ok]').onclick = () => finish(true);
    }, { onDismiss: () => resolve(false) });
  });
}

// Strict Eye + Copy Password Input Binder (active ONLY when input length >= 1)
export function createPasswordInput({ id = '', placeholder = '', autocomplete = 'current-password' } = {}) {
  const wrap = document.createElement('div');
  wrap.className = 'pwd-wrap';
  wrap.innerHTML = `
    <input class="input" type="password" autocomplete="${autocomplete}" />
    <div class="pwd-actions" hidden>
      <button type="button" class="icon-btn" data-toggle>${icons.eye}</button>
      <button type="button" class="icon-btn" data-copy>${icons.copy}</button>
    </div>
  `;
  const input = wrap.querySelector('input');
  if (id) input.id = id;
  input.placeholder = placeholder;

  const actions = wrap.querySelector('.pwd-actions');
  const toggleBtn = wrap.querySelector('[data-toggle]');
  const copyBtn = wrap.querySelector('[data-copy]');
  toggleBtn.title = t('pwd.show');
  copyBtn.title = t('pwd.copyTitle');

  const syncActions = () => {
    const hasVal = input.value.length > 0;
    actions.hidden = !hasVal;
    if (!hasVal && input.type !== 'password') {
      input.type = 'password';
      toggleBtn.innerHTML = icons.eye;
    }
    toggleBtn.title = input.type === 'password' ? t('pwd.show') : t('pwd.hide');
    copyBtn.title = t('pwd.copyTitle');
  };

  input.addEventListener('input', syncActions);

  toggleBtn.addEventListener('click', () => {
    if (!input.value) return;
    if (input.type === 'password') {
      input.type = 'text';
      toggleBtn.innerHTML = icons.eyeOff;
      toggleBtn.title = t('pwd.hide');
    } else {
      input.type = 'password';
      toggleBtn.innerHTML = icons.eye;
      toggleBtn.title = t('pwd.show');
    }
    input.focus();
  });

  copyBtn.addEventListener('click', async () => {
    const value = input.value;
    if (!value || await copyToClipboard(value, t('pwd.copied'))) return;
    if (!input.isConnected || input.value !== value) return;
    if (input.type === 'password') toggleBtn.click();
    input.select();
  });

  return { wrap, input, syncLabels: syncActions, reset: () => { input.value = ''; syncActions(); } };
}

export function formatDurationClock(sec) {
  if (sec === null || sec === undefined || sec < 0) return '--:--';
  const s = Math.max(0, Math.floor(sec));
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const rem = s % 60;
  const pad = (n) => String(n).padStart(2, '0');
  if (h > 0) return `${h}:${pad(m)}:${pad(rem)}`;
  return `${pad(m)}:${pad(rem)}`;
}

export function formatRelativeTime(unixSec) {
  if (!unixSec) return t('time.never');
  const diff = Math.floor(Date.now() / 1000) - unixSec;
  if (diff < 10) return t('time.justNow');
  if (diff < 60) return t('time.secAgo', { n: diff });
  if (diff < 3600) return t('time.minAgo', { n: Math.floor(diff / 60) });
  if (diff < 86400) return t('time.hourAgo', { n: Math.floor(diff / 3600) });
  return t('time.dayAgo', { n: Math.floor(diff / 86400) });
}

export function formatDateTime(unixSec) {
  if (!unixSec) return '-';
  const d = new Date(unixSec * 1000);
  const pad = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export function formatBytes(bytes) {
  if (!bytes || bytes <= 0) return '0 B';
  const mib = bytes / (1024 * 1024);
  if (mib >= 1) return `${mib.toFixed(1)} MiB`;
  return `${(bytes / 1024).toFixed(0)} KiB`;
}

let launchingBrowser = false;

function reserveBrowserPopup() {
  const popup = window.open('about:blank', '_blank');
  if (popup) {
    try {
      const { name: brandName } = resolveBrand();
      popup.document.title = brandName
        ? t('launch.openingTitleBrand', { brand: brandName })
        : t('launch.openingTitle');
      const statusDiv = popup.document.createElement('div');
      statusDiv.style.cssText =
        'font-family:-apple-system,BlinkMacSystemFont,sans-serif;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;color:#52525b;font-size:14px;';
      statusDiv.textContent = t('launch.issuingTicket');
      popup.document.body.innerHTML = '';
      popup.document.body.appendChild(statusDiv);
    } catch (_) {}
  }
  return popup;
}

function openBrowserTicket(popup, url, successMessage) {
  if (!url) {
    if (popup && !popup.closed) popup.close();
    showToast(t('launch.missingUrl'), 'err');
    return;
  }

  if (popup && !popup.closed) {
    try {
      popup.opener = null;
    } catch (_) {}
    popup.location.replace(url);
    popup.focus();
    showToast(successMessage, 'ok');
  } else {
    openModal((dialog) => {
      dialog.innerHTML = `
        <div class="modal-head">
          <h3 class="modal-title" data-title></h3>
          <button type="button" class="icon-btn" data-close>${icons.close}</button>
        </div>
        <div class="modal-body">
          <p style="margin:0;color:var(--ink-secondary);font-size:13px;line-height:1.6;" data-hint></p>
        </div>
        <div class="modal-foot">
          <button type="button" class="btn" data-close data-cancel-txt></button>
          <a class="btn btn-primary" target="_blank" rel="noopener noreferrer" data-open-link>
            <span data-open-txt></span>
            ${icons.external}
          </a>
        </div>
      `;
      dialog.querySelector('[data-title]').textContent = t('launch.modalTitle');
      dialog.querySelector('button[data-close]').setAttribute('aria-label', t('common.close'));
      dialog.querySelector('[data-hint]').textContent = t('launch.popupBlockedHint');
      dialog.querySelector('[data-cancel-txt]').textContent = t('common.cancel');
      dialog.querySelector('[data-open-txt]').textContent = t('launch.openBtn');
      const link = dialog.querySelector('[data-open-link]');
      link.href = url;
      link.onclick = () => closeModal();
      dialog.querySelectorAll('[data-close]').forEach((el) => {
        el.onclick = () => closeModal();
      });
    });
  }
}

export async function launchCloudBrowser(targetUrl = '', workspaceKey = '', uiMode = '') {
  if (launchingBrowser) return;
  launchingBrowser = true;

  let popup;
  try {
    popup = reserveBrowserPopup();
    const currentTheme = state.theme || document.documentElement.getAttribute('data-theme') || 'light';
    const res = await api.launchBrowser(targetUrl, currentTheme, workspaceKey, uiMode);
    const url = res.launchUrl || res.launchPath;
    openBrowserTicket(popup, url, t('launch.openedToast'));
  } catch (err) {
    if (popup && !popup.closed) popup.close();
    showToast(err.message || t('launch.failed'), 'err');
  } finally {
    launchingBrowser = false;
  }
}

// Unified Persistent 56px Topbar Slot API
export function setTopbar({ title = '', meta = null, actions = [] } = {}) {
  const titleEl = document.getElementById('topbar-title');
  const metaEl = document.getElementById('topbar-meta');
  const actionsEl = document.getElementById('topbar-actions');
  if (titleEl) titleEl.textContent = title;
  if (metaEl) {
    metaEl.innerHTML = '';
    if (typeof meta === 'function') {
      meta(metaEl);
    } else if (meta instanceof Node) {
      metaEl.appendChild(meta);
    } else if (typeof meta === 'string' && meta) {
      metaEl.innerHTML = meta;
    }
  }
  if (actionsEl) {
    actionsEl.innerHTML = '';
    actions.forEach((act) => {
      if (!act) return;
      if (act instanceof Node) {
        actionsEl.appendChild(act);
        return;
      }
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = act.primary
        ? 'btn btn-primary'
        : (act.danger ? 'btn btn-ghost-danger' : 'btn');
      if (act.id) btn.id = act.id;
      if (act.disabled) btn.disabled = true;
      if (act.hidden) btn.hidden = true;
      if (act.title) btn.title = act.title;
      const iconHtml = act.icon ? act.icon : '';
      const trailHtml = act.trailingIcon ? act.trailingIcon : '';
      btn.innerHTML = `${iconHtml}<span></span>${trailHtml}`;
      btn.querySelector('span').textContent = act.label || '';
      if (typeof act.onClick === 'function') {
        btn.onclick = act.onClick;
      }
      actionsEl.appendChild(btn);
    });
  }
}

function stopTimersAndCleanup() {
  if (state.pollTimer) {
    clearInterval(state.pollTimer);
    state.pollTimer = null;
  }
  if (state.countdownTimer) {
    clearInterval(state.countdownTimer);
    state.countdownTimer = null;
  }
  state.activeLangHandler = null;
  if (typeof state.activeCleanup === 'function') {
    state.activeCleanup();
    state.activeCleanup = null;
  }
}

function matchRouteFromHash(rawHash) {
  const raw = String(rawHash || '').replace(/^#\/?/, '').trim();
  if (!raw) return null;
  let namePart = raw;
  let queryParam = '';
  const qIdx = raw.indexOf('?');
  if (qIdx >= 0) {
    namePart = raw.slice(0, qIdx);
    queryParam = raw.slice(qIdx + 1);
  }
  let slashParam = '';
  const sIdx = namePart.indexOf('/');
  if (sIdx >= 0) {
    slashParam = namePart.slice(sIdx + 1);
    namePart = namePart.slice(0, sIdx);
  }
  const name = namePart.trim();
  const param = (queryParam || slashParam || '').trim().replace(/^\/+|\/+$/g, '');
  if ((name === 'settings' && param === 'audit') || name === 'audit') {
    return { name: 'audit', param: '' };
  }
  if (name === 'settings' && param === 'updates') {
    return { name: 'about', param: 'updates' };
  }
  if (VALID_ROUTES.includes(name)) {
    return { name, param };
  }
  return null;
}

export function parseHashRoute(rawHash = (typeof window !== 'undefined' && window.location ? window.location.hash : '')) {
  return matchRouteFromHash(rawHash) || { name: 'overview', param: '' };
}

export function formatRouteHash(route, param = '') {
  let cleanRoute = VALID_ROUTES.includes(route) ? route : 'overview';
  let cleanParam = String(param || '').trim().replace(/^\/+|\/+$/g, '');
  if (cleanRoute === 'settings' && cleanParam === 'audit') {
    cleanRoute = 'audit';
    cleanParam = '';
  } else if (cleanRoute === 'settings' && cleanParam === 'updates') {
    cleanRoute = 'about';
    cleanParam = 'updates';
  }
  const baseHash = ROUTE_HASHES[cleanRoute] || `#/${cleanRoute}`;
  return cleanParam ? `${baseHash}?${cleanParam}` : baseHash;
}

function persistLastRoute(route, param = '') {
  if (typeof sessionStorage === 'undefined') return;
  try {
    sessionStorage.setItem(LAST_ROUTE_STORAGE_KEY, formatRouteHash(route, param));
  } catch (_) {}
}

function readPersistedLastRoute() {
  if (typeof sessionStorage === 'undefined') return null;
  try {
    const stored = sessionStorage.getItem(LAST_ROUTE_STORAGE_KEY);
    return matchRouteFromHash(stored);
  } catch (_) {
    return null;
  }
}

export function syncRouteParam(param = '') {
  const cleanParam = String(param || '').trim().replace(/^\/+|\/+$/g, '');
  state.routeParam = cleanParam;
  const nextHash = formatRouteHash(state.route, cleanParam);
  persistLastRoute(state.route, cleanParam);
  if (typeof window !== 'undefined' && window.location && window.location.hash !== nextHash) {
    if (typeof history !== 'undefined' && typeof history.replaceState === 'function') {
      history.replaceState(null, '', nextHash);
    }
  }
}

export function navigateTo(route, param = '') {
  let cleanRoute = VALID_ROUTES.includes(route) ? route : 'overview';
  let cleanParam = String(param || '').trim().replace(/^\/+|\/+$/g, '');
  if (cleanRoute === 'settings' && cleanParam === 'audit') {
    cleanRoute = 'audit';
    cleanParam = '';
  } else if (cleanRoute === 'settings' && cleanParam === 'updates') {
    cleanRoute = 'about';
    cleanParam = 'updates';
  }
  state.route = cleanRoute;
  state.routeParam = cleanParam;
  const nextHash = formatRouteHash(cleanRoute, cleanParam);
  persistLastRoute(cleanRoute, cleanParam);
  if (typeof window !== 'undefined' && window.location && window.location.hash !== nextHash) {
    if (typeof history !== 'undefined' && typeof history.replaceState === 'function') {
      history.replaceState(null, '', nextHash);
    }
  }
  renderActiveWorkspaceView();
}

function renderSetupView(root, preserved = null) {
  stopTimersAndCleanup();
  const ver = (state.bootstrap && state.bootstrap.version) || '0.4.8';
  root.innerHTML = `
    <div class="auth-shell">
      <div class="auth-card">
        <div class="auth-head">
          <div class="brand-row">
            <span class="brand-mark"><img class="brand-logo-img" data-brand-logo alt="" width="24" height="24" /></span>
            <span class="brand-name" data-brand-name>AnGe-Chrome</span>
            <span class="ver-pill mono" data-version></span>
          </div>
          ${buildThemeDropdownHTML({ direction: 'down', align: 'right' })}
        </div>
        <h1 class="auth-title" data-setup-title></h1>
        <p class="auth-sub" data-setup-sub></p>
        <form id="setup-form" style="display:flex;flex-direction:column;gap:14px;">
          <div class="field" id="setup-pwd-field">
            <label class="field-label" for="setup-pwd" data-setup-pwd-lbl></label>
          </div>
          <div class="field" id="setup-confirm-field">
            <label class="field-label" for="setup-pwd-confirm" data-setup-confirm-lbl></label>
          </div>
          <button type="submit" class="btn btn-primary" style="width:100%;margin-top:4px;padding:9px 14px;">
            ${icons.shield}
            <span data-setup-submit></span>
          </button>
        </form>
      </div>
    </div>
  `;
  root.querySelector('[data-setup-title]').textContent = t('auth.setupTitle');
  root.querySelector('[data-setup-sub]').textContent = t('auth.setupSub');
  root.querySelector('[data-setup-pwd-lbl]').textContent = t('auth.adminPwd');
  root.querySelector('[data-setup-confirm-lbl]').textContent = t('auth.confirmPwd');
  root.querySelector('[data-setup-submit]').textContent = t('auth.setupSubmit');
  root.querySelector('[data-version]').textContent = `v${ver}`;
  hydrateBrandElements(root);
  bindThemeControls(root);

  const pwd1 = createPasswordInput({
    id: 'setup-pwd',
    placeholder: t('auth.pwdMinPlaceholder'),
    autocomplete: 'new-password',
  });
  const pwd2 = createPasswordInput({
    id: 'setup-pwd-confirm',
    placeholder: t('auth.pwdRepeatPlaceholder'),
    autocomplete: 'new-password',
  });
  if (preserved) {
    if (preserved.v1) {
      pwd1.input.value = preserved.v1;
      pwd1.syncLabels();
    }
    if (preserved.v2) {
      pwd2.input.value = preserved.v2;
      pwd2.syncLabels();
    }
  }
  root.querySelector('#setup-pwd-field').appendChild(pwd1.wrap);
  root.querySelector('#setup-confirm-field').appendChild(pwd2.wrap);
  pwd1.input.focus();

  const form = root.querySelector('#setup-form');
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const v1 = pwd1.input.value;
    const v2 = pwd2.input.value;
    if (!validNewPasswordLength(v1)) {
      showToast(t('auth.pwdMinWarn'), 'warn');
      pwd1.input.focus();
      return;
    }
    if (v1 !== v2) {
      showToast(t('auth.pwdMismatch'), 'warn');
      pwd2.input.focus();
      return;
    }
    const submitBtn = form.querySelector('button[type="submit"]');
    submitBtn.disabled = true;
    try {
      await api.setup(v1);
      showToast(t('auth.setupOk'), 'ok');
      await reloadBootstrap();
    } catch (err) {
      showToast(err.message || t('auth.setupFail'), 'err');
      submitBtn.disabled = false;
    }
  });
}

function renderLoginView(root, preservedPwd = '') {
  stopTimersAndCleanup();
  const ver = (state.bootstrap && state.bootstrap.version) || '0.4.8';
  root.innerHTML = `
    <div class="auth-shell">
      <div class="auth-card">
        <div class="auth-head">
          <div class="brand-row">
            <span class="brand-mark"><img class="brand-logo-img" data-brand-logo alt="" width="24" height="24" /></span>
            <span class="brand-name" data-brand-name>AnGe-Chrome</span>
            <span class="ver-pill mono" data-version></span>
          </div>
          ${buildThemeDropdownHTML({ direction: 'down', align: 'right' })}
        </div>
        <h1 class="auth-title" data-login-title></h1>
        <p class="auth-sub" data-login-sub></p>
        <form id="login-form" style="display:flex;flex-direction:column;gap:14px;">
          <div class="field" id="login-pwd-field">
            <label class="field-label" for="login-pwd" data-login-pwd-lbl></label>
          </div>
          <button type="submit" class="btn btn-primary" style="width:100%;margin-top:4px;padding:9px 14px;">
            ${icons.lock}
            <span data-login-submit></span>
          </button>
        </form>
      </div>
    </div>
  `;
  root.querySelector('[data-login-title]').textContent = t('auth.loginTitle');
  root.querySelector('[data-login-sub]').textContent = t('auth.loginSub');
  root.querySelector('[data-login-pwd-lbl]').textContent = t('auth.adminPwd');
  root.querySelector('[data-login-submit]').textContent = t('auth.loginSubmit');
  root.querySelector('[data-version]').textContent = `v${ver}`;
  hydrateBrandElements(root);
  bindThemeControls(root);

  const pwd = createPasswordInput({
    id: 'login-pwd',
    placeholder: t('auth.loginPlaceholder'),
    autocomplete: 'current-password',
  });
  if (preservedPwd) {
    pwd.input.value = preservedPwd;
    pwd.syncLabels();
  }
  root.querySelector('#login-pwd-field').appendChild(pwd.wrap);
  pwd.input.focus();

  const form = root.querySelector('#login-form');
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    if (!pwd.input.value) {
      showToast(t('auth.loginEmptyWarn'), 'warn');
      pwd.input.focus();
      return;
    }
    const btn = form.querySelector('button[type="submit"]');
    btn.disabled = true;
    try {
      await api.login(pwd.input.value);
      showToast(t('auth.loginOk'), 'ok');
      await reloadBootstrap();
    } catch (err) {
      showToast(err.message || t('auth.loginFail'), 'err');
      btn.disabled = false;
    }
  });
}

function syncShellChromeLabels() {
  if (typeof document === 'undefined') return;
  const nav = document.querySelector('#sidebar .nav-list');
  if (nav) nav.setAttribute('aria-label', t('nav.mainAria'));
  document.querySelectorAll('#sidebar .nav-link').forEach((btn) => {
    const r = btn.dataset.route;
    const lblSpan = btn.querySelector('span');
    if (lblSpan && ROUTE_NAV_KEYS[r]) {
      lblSpan.textContent = t(ROUTE_NAV_KEYS[r]);
    }
  });
  const launchSpan = document.querySelector('#side-launch-btn span');
  if (launchSpan) launchSpan.textContent = t('side.adminBrowser');
  const logoutSpan = document.querySelector('#side-logout-btn span');
  if (logoutSpan) logoutSpan.textContent = t('side.logout');
  const menuBtn = document.getElementById('mobile-menu-open');
  if (menuBtn) menuBtn.setAttribute('aria-label', t('nav.openMenuAria'));
  paintSidebarUpdateBadge();
  syncThemeControls();
  if (state.sidebarStatus) {
    paintSidebarStatus();
  } else {
    const txt = document.getElementById('side-status-text');
    if (txt) {
      txt.textContent = t('side.poolStatus', {
        active: 0,
        max: (state.bootstrap && state.bootstrap.maxActiveBrowsers) || 2,
        conns: 0,
      });
    }
  }
}

function renderConsoleShell(root) {
  const ver = (state.bootstrap && state.bootstrap.version) || '0.4.8';
  const initPoolStatus = t('side.poolStatus', {
    active: 0,
    max: (state.bootstrap && state.bootstrap.maxActiveBrowsers) || 2,
    conns: 0,
  });
  root.innerHTML = `
    <div class="console-layout">
      <div class="sidebar-overlay" id="sidebar-overlay"></div>

      <aside class="sidebar" id="sidebar">
        <div class="sidebar-top">
          <div class="sidebar-brand">
            <div class="brand-row">
              <span class="brand-mark"><img class="brand-logo-img" data-brand-logo alt="" width="24" height="24" /></span>
              <span class="brand-name" data-brand-name>AnGe-Chrome</span>
            </div>
            <button type="button" class="ver-pill ver-pill-btn mono" id="side-ver-pill">
              <span class="ver-update-dot" id="side-ver-dot" hidden></span>
              <span data-version></span>
            </button>
          </div>
          <nav class="nav-list" aria-label="${t('nav.mainAria')}">
            <button type="button" class="nav-link" data-route="overview">${icons.overview}<span>${t('nav.overview')}</span></button>
            <button type="button" class="nav-link" data-route="keys">${icons.key}<span>${t('nav.keys')}</span></button>
            <button type="button" class="nav-link" data-route="probe">${icons.probe}<span>${t('nav.probe')}</span></button>
            <button type="button" class="nav-link" data-route="settings">${icons.settings}<span>${t('nav.settings')}</span></button>
            <button type="button" class="nav-link" data-route="audit">${icons.audit}<span>${t('nav.audit')}</span></button>
            <button type="button" class="nav-link" data-route="about">${icons.info}<span>${t('nav.about')}</span></button>
          </nav>
        </div>

        <div class="sidebar-foot">
          <div class="side-pool-line">
            <span class="dot" id="side-status-dot"></span>
            <span class="mono tabular-nums" id="side-status-text"></span>
          </div>
          <button type="button" class="side-browser-btn" id="side-launch-btn">
            <span>${t('side.adminBrowser')}</span>
            ${icons.external}
          </button>
          <div class="side-foot-bar">
            ${buildThemeDropdownHTML({ direction: 'up', align: 'left' })}
            <button type="button" class="side-logout-btn" id="side-logout-btn">
              ${icons.logout}
              <span>${t('side.logout')}</span>
            </button>
          </div>
        </div>
      </aside>

      <div class="workspace-col">
        <header class="workspace-topbar" id="workspace-topbar">
          <div class="topbar-left">
            <button type="button" class="icon-btn topbar-menu-btn" id="mobile-menu-open" aria-label="${t('nav.openMenuAria')}">${icons.menu}</button>
            <h1 class="topbar-title" id="topbar-title">${t('nav.overview')}</h1>
            <div class="topbar-meta" id="topbar-meta"></div>
          </div>
          <div class="topbar-actions" id="topbar-actions"></div>
        </header>
        <main class="workspace-scroll" id="workspace-scroll">
          <div class="workspace-inner" id="view-container"></div>
        </main>
      </div>
    </div>
  `;

  root.querySelector('[data-version]').textContent = `v${ver}`;
  hydrateBrandElements(root);
  bindThemeControls(root);

  root.querySelector('#side-status-text').textContent = initPoolStatus;
  const sidebar = root.querySelector('#sidebar');
  const overlay = root.querySelector('#sidebar-overlay');
  const closeDrawer = () => {
    sidebar.classList.remove('is-open');
    overlay.classList.remove('is-open');
  };
  root.querySelector('#mobile-menu-open').onclick = () => {
    sidebar.classList.add('is-open');
    overlay.classList.add('is-open');
  };
  overlay.onclick = closeDrawer;

  const verPillBtn = root.querySelector('#side-ver-pill');
  if (verPillBtn) {
    verPillBtn.onclick = () => {
      closeDrawer();
      navigateTo('about', 'updates');
    };
  }
  paintSidebarUpdateBadge();

  root.querySelectorAll('.nav-link').forEach((btn) => {
    btn.onclick = () => {
      closeDrawer();
      navigateTo(btn.dataset.route);
    };
  });

  root.querySelector('#side-launch-btn').onclick = () => launchCloudBrowser('', 'standalone/admin');

  const logoutBtn = root.querySelector('#side-logout-btn');
  logoutBtn.onclick = async () => {
    logoutBtn.disabled = true;
    try {
      await api.logout();
    } catch (err) {
      logoutBtn.disabled = false;
      showToast(err.message || t('api.networkError'), 'err');
      return;
    }
    closeModal();
    stopTimersAndCleanup();
    state.bootstrap = null;
    root.replaceChildren();
    showToast(t('auth.loggedOut'), 'ok');
    await reloadBootstrap();
  };

  const currentHash = (window.location.hash || '').replace(/^#\/?/, '').trim();
  const explicitRoute = currentHash ? matchRouteFromHash(window.location.hash) : null;
  const initialRoute = explicitRoute || (!currentHash ? readPersistedLastRoute() : null) || { name: 'overview', param: '' };
  state.route = initialRoute.name;
  state.routeParam = initialRoute.param;
  const syncedHash = formatRouteHash(state.route, state.routeParam);
  persistLastRoute(state.route, state.routeParam);
  if (window.location.hash !== syncedHash) {
    history.replaceState(null, '', syncedHash);
  }
  renderActiveWorkspaceView();
  startSidebarTicker();

  // Initial background status fetch so sidebar pool status populates immediately even on non-overview routes
  if (state.route !== 'overview') {
    api.overview().then((ov) => {
      if (ov && ov.status) updateSidebarStatus(ov.status, ov.pool || null);
    }).catch(() => {});
  }
}

export function updateSidebarStatus(status, pool = null) {
  state.sidebarStatus = status ? { ...status, fetchedAtMs: Date.now() } : null;
  if (pool !== undefined) {
    state.sidebarPool = pool;
  }
  paintSidebarStatus();
}

function paintSidebarStatus() {
  const dot = document.getElementById('side-status-dot');
  const txt = document.getElementById('side-status-text');
  if (!dot || !txt || !state.sidebarStatus) return;

  const pool = state.sidebarPool;
  const st = state.sidebarStatus;
  dot.className = 'dot';

  if (pool && pool.maxActiveBrowsers) {
    const active = pool.activeBrowsers ?? 0;
    const max = pool.maxActiveBrowsers ?? 2;
    const conns = pool.totalActiveWs ?? st.activeWs ?? 0;
    if (st.state === 'ERROR') {
      dot.classList.add('err');
    } else if (st.state === 'WAKING' || st.state === 'DRAINING') {
      dot.classList.add('warn');
    } else if (active > 0) {
      dot.classList.add('ok');
    }
    txt.textContent = t('side.poolStatus', { active, max, conns });
    return;
  }

  const active = st.state === 'READY' || st.state === 'WAKING' || st.state === 'DRAINING' ? 1 : 0;
  const conns = st.activeWs || 0;
  if (st.state === 'READY') dot.classList.add('ok');
  else if (st.state === 'WAKING' || st.state === 'DRAINING') dot.classList.add('warn');
  else if (st.state === 'ERROR') dot.classList.add('err');
  txt.textContent = t('side.poolStatus', { active, max: 1, conns });
}

function startSidebarTicker() {
  if (state.countdownTimer) clearInterval(state.countdownTimer);
  state.countdownTimer = setInterval(() => {
    paintSidebarStatus();
  }, 1000);

  if (state.pollTimer) clearInterval(state.pollTimer);
  state.pollTimer = setInterval(async () => {
    if (document.hidden || state.route === 'overview') return;
    try {
      const ov = await api.overview();
      if (ov && ov.status) updateSidebarStatus(ov.status, ov.pool || null);
    } catch (_) {}
  }, 6000);
}

function renderActiveWorkspaceView({ preserveScroll = false } = {}) {
  closeModal();
  state.activeLangHandler = null;
  if (typeof state.activeCleanup === 'function') {
    state.activeCleanup();
    state.activeCleanup = null;
  }

  document.querySelectorAll('.nav-link').forEach((btn) => {
    const active = btn.dataset.route === state.route;
    btn.classList.toggle('is-active', active);
    if (active) btn.setAttribute('aria-current', 'page');
    else btn.removeAttribute('aria-current');
  });

  const container = document.getElementById('view-container');
  const scrollArea = document.getElementById('workspace-scroll');
  if (!container) return;
  const prevScrollTop = scrollArea ? scrollArea.scrollTop : 0;
  container.innerHTML = '';
  if (scrollArea && !preserveScroll) scrollArea.scrollTop = 0;

  const ctx = {
    api,
    icons,
    t,
    getLangMode,
    getResolvedLang,
    setLangMode,
    applyGlobalRadius,
    commitGlobalUIPrefs,
    restoreSavedGlobalUIPrefs,
    setViewLangHandler: (fn) => {
      state.activeLangHandler = typeof fn === 'function' ? fn : null;
    },
    showToast,
    copyToClipboard,
    confirmModal,
    openModal,
    closeModal,
    createPasswordInput,
    formatDurationClock,
    formatRelativeTime,
    formatDateTime,
    formatBytes,
    launchCloudBrowser,
    reserveBrowserPopup,
    openBrowserTicket,
    navigateTo,
    syncRouteParam,
    updateSidebarStatus,
    setGlobalHasUpdate,
    setTopbar,
    routeParam: state.routeParam,
    bootstrap: state.bootstrap,
  };

  let cleanup = null;
  switch (state.route) {
    case 'keys':
      cleanup = renderKeysView(container, ctx);
      break;
    case 'probe':
      cleanup = renderProbeView(container, ctx);
      break;
    case 'settings':
      cleanup = renderSettingsView(container, ctx);
      break;
    case 'audit':
      cleanup = renderAuditView(container, ctx);
      break;
    case 'about':
      cleanup = renderAboutView(container, ctx);
      break;
    case 'overview':
    default:
      cleanup = renderOverviewView(container, ctx);
      break;
  }
  state.activeCleanup = cleanup;
  if (scrollArea && preserveScroll) {
    scrollArea.scrollTop = prevScrollTop;
  }
}

onLangChange(() => {
  if (state.suppressLangBroadcast || typeof document === 'undefined') return;
  const root = document.getElementById('app-root');
  if (!root || !state.bootstrap) return;

  if (!state.bootstrap.initialized) {
    const p1 = root.querySelector('#setup-pwd');
    const p2 = root.querySelector('#setup-pwd-confirm');
    renderSetupView(root, { v1: p1 ? p1.value : '', v2: p2 ? p2.value : '' });
    return;
  }
  if (!state.bootstrap.authenticated) {
    const p = root.querySelector('#login-pwd');
    renderLoginView(root, p ? p.value : '');
    return;
  }

  syncShellChromeLabels();
  if (typeof state.activeLangHandler === 'function') {
    state.activeLangHandler();
  } else {
    renderActiveWorkspaceView({ preserveScroll: true });
  }
});

let bootstrapAttempt = 0;
async function reloadBootstrap() {
  const attempt = ++bootstrapAttempt;
  const root = document.getElementById('app-root');
  try {
    const boot = await api.bootstrap();
    if (attempt !== bootstrapAttempt) return;
    if (typeof boot.initialized !== 'boolean' || typeof boot.authenticated !== 'boolean') {
      throw new Error(t('boot.unreachableSub'));
    }
    state.bootstrap = boot;
    state.hasUpdate = Boolean(boot && boot.hasUpdate);
    const { name: brandName, logoSrc } = resolveBrand();
    setBrandNameForTitle(brandName);

    const bootRadius = boot && boot.uiRadius !== undefined && boot.uiRadius !== null
      ? clampRadius(boot.uiRadius)
      : DEFAULT_UI_RADIUS;
    const bootLang = boot && boot.uiLang ? normalizeLangMode(boot.uiLang) : 'auto';

    state.suppressLangBroadcast = true;
    try {
      commitGlobalUIPrefs({ uiLang: bootLang, uiRadius: bootRadius });
    } finally {
      state.suppressLangBroadcast = false;
    }

    const favEl = document.getElementById('admin-favicon') || document.querySelector('link[rel="icon"]');
    if (favEl && logoSrc) {
      favEl.href = logoSrc;
    }
    if (!boot.initialized) {
      renderSetupView(root);
    } else if (!boot.authenticated) {
      renderLoginView(root);
    } else {
      renderConsoleShell(root);
    }
  } catch (err) {
    if (attempt !== bootstrapAttempt) return;
    closeModal();
    stopTimersAndCleanup();
    state.bootstrap = null;
    root.innerHTML = `
      <div class="auth-shell">
        <div class="auth-card">
          <h1 class="auth-title" data-boot-title></h1>
          <button type="button" class="btn btn-primary" id="retry-boot"></button>
        </div>
      </div>
    `;
    root.querySelector('[data-boot-title]').textContent = t('boot.unreachableTitle');
    showToast(err.message || t('boot.unreachableSub'), 'err');
    const retryBtn = root.querySelector('#retry-boot');
    retryBtn.textContent = t('boot.retryBtn');
    retryBtn.onclick = reloadBootstrap;
  }
}

onUnauthorized((message) => {
  if (!state.bootstrap?.authenticated) return;
  showToast(message, 'err');
  closeModal();
  stopTimersAndCleanup();
  state.bootstrap = null;
  document.getElementById('app-root').replaceChildren();
  reloadBootstrap();
});

if (typeof window !== 'undefined' && typeof document !== 'undefined') {
  document.addEventListener('invalid', (e) => {
    e.preventDefault();
    showToast(e.target.validationMessage, 'err');
  }, true);
  window.addEventListener('hashchange', () => {
    if (!state.bootstrap || !state.bootstrap.authenticated) return;
    const parsed = parseHashRoute();
    persistLastRoute(parsed.name, parsed.param);
    if (parsed.name !== state.route || parsed.param !== state.routeParam) {
      state.route = parsed.name;
      state.routeParam = parsed.param;
      renderActiveWorkspaceView();
    }
  });

  reloadBootstrap();
}
