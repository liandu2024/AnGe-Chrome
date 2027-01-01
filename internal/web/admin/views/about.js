import { t } from '../i18n.js';

const ANGE_CHROME_REPO_URL = 'https://github.com/liandu2024/AnGe-Chrome';
const ANGE_CHROME_RELEASES_URL = 'https://github.com/liandu2024/AnGe-Chrome/releases';
const ANGE_PANEL_SITE_URL = 'https://panel.angeworld.cc';
const ANGE_PANEL_REPO_URL = 'https://github.com/liandu2024/AnGe-Panel';
const OPEN_BOX_REPO_URL = 'https://github.com/liandu2024/Open-Box';

const ANGE_PANEL_LOGO_SVG = `
<svg viewBox="0 0 512 512" width="40" height="40" fill="none" role="img" aria-label="AnGe-Panel">
  <defs>
    <linearGradient id="ange-panel-promo-teal" x1="256.35" y1="60" x2="463.55" y2="452" gradientUnits="userSpaceOnUse">
      <stop offset="0%" stop-color="#14B8A6"/>
      <stop offset="48%" stop-color="#0F766E"/>
      <stop offset="100%" stop-color="#115E59"/>
    </linearGradient>
  </defs>
  <path d="M188.03 80.16C193.35 67.84 205.39 60 218.83 60H254.11C264.75 60 272.03 70.64 268.11 80.44L135.67 430.72C130.77 443.6 118.45 452 104.59 452H70.99C51.39 452 38.37 431.56 46.63 413.64L188.03 80.16Z" fill="var(--ink)"/>
  <path d="M286.59 71.76C290.09 64.62 297.37 60 305.35 60H316.27C329.71 60 341.89 67.84 347.21 80.16L466.07 412.52C473.63 431 460.19 452 440.17 452H217.15C198.59 452 183.55 436.96 183.55 418.4V396C183.55 377.44 198.59 362.4 217.15 362.4H344.27L261.39 156.88C258.59 150.02 258.87 142.18 261.95 135.46L286.59 71.76Z" fill="url(#ange-panel-promo-teal)"/>
</svg>
`;

const RUNTIME_DOCKER_COLOR_SVG = `
<svg viewBox="0 0 256 185" width="32" height="24" preserveAspectRatio="xMidYMid" aria-hidden="true">
  <path fill="#2396ED" d="M250.716 70.497c-5.765-4-18.976-5.5-29.304-3.5-1.2-10-6.725-18.749-16.333-26.499l-5.524-4-3.844 5.75c-4.803 7.5-7.205 18-6.485 28 .24 3.499 1.441 9.749 5.044 15.249-3.362 2-10.328 4.5-19.455 4.5H1.155l-.48 2c-1.682 9.999-1.682 41.248 18.014 65.247 14.892 18.249 36.99 27.499 66.053 27.499 62.93 0 109.528-30.25 131.386-84.997 8.647.25 27.142 0 36.51-18.75.24-.5.72-1.5 2.401-5.249l.961-2zM139.986 0h-26.42v24.999h26.42zm0 29.999h-26.42v24.999h26.42zm-31.225 0h-26.42v24.999h26.42zm-31.225 0H51.115v24.999h26.421zM46.311 59.998H19.89v24.999h26.42zm31.225 0H51.115v24.999h26.421zm31.225 0h-26.42v24.999h26.42zm31.226 0h-26.422v24.999h26.422zm31.225 0H144.79v24.999h26.422z"/>
</svg>
`;

const RUNTIME_STREAM_COLOR_SVG = `
<svg viewBox="0 0 32 32" width="32" height="32" fill="none" aria-hidden="true">
  <defs>
    <linearGradient id="ag-stream-bg" x1="3" y1="5" x2="29" y2="23" gradientUnits="userSpaceOnUse">
      <stop offset="0%" stop-color="#2DD4BF"/>
      <stop offset="55%" stop-color="#0F766E"/>
      <stop offset="100%" stop-color="#115E59"/>
    </linearGradient>
  </defs>
  <rect x="3" y="5" width="26" height="18" rx="4" fill="url(#ag-stream-bg)"/>
  <path d="M13.5 10.6L20 14L13.5 17.4V10.6Z" fill="#FFFFFF"/>
  <rect x="11" y="25" width="10" height="2.4" rx="1.2" fill="#64748B"/>
  <rect x="14.6" y="23" width="2.8" height="2.2" fill="#64748B"/>
  <circle cx="25.5" cy="7.5" r="3.2" fill="#F43F5E" stroke="var(--surface-well)" stroke-width="1.5"/>
</svg>
`;

const RUNTIME_GATEWAY_COLOR_SVG = `
<svg viewBox="0 0 32 32" width="32" height="32" fill="none" aria-hidden="true">
  <defs>
    <linearGradient id="ag-gw-shield" x1="17" y1="15" x2="29" y2="29" gradientUnits="userSpaceOnUse">
      <stop offset="0%" stop-color="#2DD4BF"/>
      <stop offset="100%" stop-color="#0F766E"/>
    </linearGradient>
  </defs>
  <rect x="3" y="5" width="22" height="8.5" rx="2.5" fill="#334155"/>
  <circle cx="7.5" cy="9.25" r="1.6" fill="#10B981"/>
  <rect x="11.5" y="8.25" width="9.5" height="2" rx="1" fill="#94A3B8"/>
  <rect x="3" y="15.5" width="22" height="8.5" rx="2.5" fill="#475569"/>
  <circle cx="7.5" cy="19.75" r="1.6" fill="#F59E0B"/>
  <rect x="11.5" y="18.75" width="6.5" height="2" rx="1" fill="#CBD5E1"/>
  <path d="M23.5 14.5L29 16.8V21.2C29 24.7 26.6 27.6 23.5 28.8C20.4 27.6 18 24.7 18 21.2V16.8L23.5 14.5Z" fill="url(#ag-gw-shield)" stroke="var(--surface-well)" stroke-width="1.3" stroke-linejoin="round"/>
  <path d="M21.3 21.6L22.9 23.2L25.9 20" stroke="#FFFFFF" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round"/>
</svg>
`;

const BRAND_GITHUB_COLOR_SVG = `
<svg viewBox="0 0 24 24" width="15" height="15" fill="var(--ink)" aria-hidden="true">
  <path d="M12 2C6.477 2 2 6.484 2 12.017c0 4.425 2.865 8.18 6.839 9.504.5.092.682-.217.682-.483 0-.237-.008-.868-.013-1.703-2.782.605-3.369-1.343-3.369-1.343-.454-1.158-1.11-1.466-1.11-1.466-.908-.62.069-.608.069-.608 1.003.07 1.53 1.032 1.53 1.032.892 1.53 2.341 1.088 2.91.832.092-.647.35-1.088.636-1.338-2.22-.253-4.555-1.113-4.555-4.951 0-1.093.39-1.988 1.029-2.688-.103-.253-.446-1.272.098-2.65 0 0 .84-.27 2.75 1.026A9.564 9.564 0 0 1 12 6.844a9.59 9.59 0 0 1 2.504.337c1.909-1.296 2.747-1.027 2.747-1.027.546 1.379.202 2.398.1 2.651.64.7 1.028 1.595 1.028 2.688 0 3.848-2.339 4.695-4.566 4.943.359.309.678.92.678 1.855 0 1.338-.012 2.419-.012 2.747 0 .268.18.58.688.482A10.02 10.02 0 0 0 22 12.017C22 6.484 17.522 2 12 2Z"/>
</svg>
`;

const BRAND_YOUTUBE_COLOR_SVG = `
<svg viewBox="0 0 24 24" width="16" height="16" fill="none" aria-hidden="true">
  <rect x="2" y="4.8" width="20" height="14.4" rx="4" fill="#FF0000"/>
  <path d="M10 9.1L15.6 12L10 14.9V9.1Z" fill="#FFFFFF"/>
</svg>
`;

const BRAND_TELEGRAM_COLOR_SVG = `
<svg viewBox="0 0 24 24" width="16" height="16" fill="none" aria-hidden="true">
  <defs>
    <linearGradient id="ag-tg-blue" x1="12" y1="2" x2="12" y2="22" gradientUnits="userSpaceOnUse">
      <stop offset="0%" stop-color="#2AABEE"/>
      <stop offset="100%" stop-color="#229ED9"/>
    </linearGradient>
  </defs>
  <circle cx="12" cy="12" r="10" fill="url(#ag-tg-blue)"/>
  <path fill="#FFFFFF" d="M16.95 7.45L15.16 15.9c-.13.6-.49.74-.99.46l-2.74-2.02-1.32 1.27c-.15.15-.27.27-.56.27l.2-2.79 5.08-4.59c.22-.2-.05-.31-.34-.11l-6.28 3.95-2.7-.85c-.59-.18-.6-.59.12-.87l10.56-4.07c.49-.18.92.12.76.89Z"/>
</svg>
`;

const BRAND_MARKET_FALLBACK_SVG = `
<svg viewBox="0 0 24 24" width="16" height="16" fill="none" aria-hidden="true">
  <path d="M5 7L6.8 3h10.4L19 7v12a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V7Z" fill="#0F766E"/>
  <path d="M5 7h14v2.2H5V7Z" fill="#2DD4BF"/>
  <path d="M9 11a3 3 0 0 0 6 0" stroke="#FFFFFF" stroke-width="1.8" stroke-linecap="round"/>
</svg>
`;

const buildOpenSourceLicensesText = () => [
  t('about.licenseHeader'),
  '',
  '1. Go Standard Library',
  '   License: BSD-3-Clause',
  '   Copyright (c) The Go Authors',
  '',
  '2. Selkies-GStreamer WebRTC Streaming Engine',
  '   License: MPL-2.0 (Mozilla Public License 2.0)',
  '   Copyright (c) Selkies Contributors',
  '',
  '3. LinuxServer.io Docker Chrome Base Image',
  '   License: GPL-3.0',
  '   Copyright (c) LinuxServer.io',
  '',
  '4. wollomatic/socket-proxy',
  '   License: MIT',
  '   Copyright (c) Matthias Wollnik',
].join('\n');

export const ABOUT_SUBTAB_STORAGE_KEY = 'ange_chrome_admin_about_subtab';

const MANUAL_UPGRADE_CMD = 'cd /opt/ange-chrome && ./scripts/upgrade.sh';
const CRON_UPGRADE_CMD = 'cd /opt/ange-chrome && sudo ./scripts/upgrade.sh --enable-auto-update --weekly --time 04:00';

const normalizeUpdatesConfig = (raw) => {
  const src = raw && typeof raw === 'object' ? raw : {};
  const freq = src.chromeScheduleFreq === 'daily' ? 'daily' : 'weekly';
  const wd = Number.isInteger(src.chromeScheduleWeekday) && src.chromeScheduleWeekday >= 0 && src.chromeScheduleWeekday <= 6
    ? src.chromeScheduleWeekday
    : 0;
  const hr = Number.isInteger(src.chromeScheduleHour) && src.chromeScheduleHour >= 0 && src.chromeScheduleHour <= 23
    ? src.chromeScheduleHour
    : 4;
  return {
    chromeAutoUpdate: src.chromeAutoUpdate !== false,
    chromeScheduleFreq: freq,
    chromeScheduleWeekday: wd,
    chromeScheduleHour: hr,
    chromePruneOldImages: src.chromePruneOldImages !== false,
  };
};

export function renderAboutView(container, ctx) {
  const {
    api,
    icons,
    showToast,
    copyToClipboard,
    formatRelativeTime,
    syncRouteParam,
    setGlobalHasUpdate,
    setTopbar,
    openModal,
    routeParam,
    bootstrap,
  } = ctx;
  const boot = bootstrap || {};

  let disposed = false;
  const validSubTabs = ['about', 'updates'];
  const readStoredSubTab = () => {
    if (typeof sessionStorage === 'undefined') return '';
    try {
      const saved = (sessionStorage.getItem(ABOUT_SUBTAB_STORAGE_KEY) || '').trim();
      return validSubTabs.includes(saved) ? saved : '';
    } catch (_) {
      return '';
    }
  };
  let activeSubTab = validSubTabs.includes(routeParam)
    ? routeParam
    : (readStoredSubTab() || 'about');

  let loadedUpdatesConfig = normalizeUpdatesConfig(null);
  let updatesConfig = { ...loadedUpdatesConfig };
  let cleanSerialized = JSON.stringify(loadedUpdatesConfig);
  let isDirty = false;
  let saving = false;
  let settingsReady = false;

  let updatesSnapshot = null;
  let chromeChecking = false;
  let chromeStartingApply = false;
  let gwChecking = false;
  let upgradeCmdMode = 'manual';
  let updatesPollTimer = null;
  let wasChromeUpdating = false;

  const version = (typeof boot.version === 'string' && boot.version.trim())
    ? boot.version.trim()
    : '0.4.8';
  const brandName = (typeof boot.brandName === 'string' && boot.brandName.trim())
    ? boot.brandName.trim()
    : 'AnGe-Chrome';
  const logoSrc = (typeof boot.logoData === 'string' && boot.logoData.trim())
    ? boot.logoData.trim()
    : ((typeof boot.logoPath === 'string' && boot.logoPath.trim())
      ? boot.logoPath.trim()
      : '/brand/logo.svg');

  const buildTopGithubLink = () => {
    const a = document.createElement('a');
    a.className = 'btn';
    a.href = ANGE_CHROME_REPO_URL;
    a.target = '_blank';
    a.rel = 'noopener noreferrer';
    a.innerHTML = `<span>GitHub</span>${icons.arrowUpRight}`;
    return a;
  };

  let poolSub = t('about.poolSubDocker');
  let poolSubMono = false;
  if (boot.poolEnabled === false) {
    poolSub = t('about.poolSubSingle');
  } else if (boot.runtimeOS && boot.runtimeArch && boot.goVersion) {
    poolSub = `${boot.runtimeOS}/${boot.runtimeArch} · ${boot.goVersion}`;
    poolSubMono = true;
  } else if (boot.runtimeOS && boot.runtimeArch) {
    poolSub = `${boot.runtimeOS}/${boot.runtimeArch}`;
    poolSubMono = true;
  }

  const rawDriver = typeof boot.driver === 'string' ? boot.driver.trim().toLowerCase() : 'selkies';
  const streamSub = rawDriver === 'kasmvnc'
    ? t('about.streamKasm')
    : t('about.streamSelkies');

  const communityLinks = [
    { label: t('about.youtubeLabel'), href: 'https://www.youtube.com/@Ange-Digital-Life', icon: BRAND_YOUTUBE_COLOR_SVG },
    { label: t('about.tgLabel'), href: 'https://t.me/angeworld2024', icon: BRAND_TELEGRAM_COLOR_SVG },
    { label: t('about.marketLabel'), href: 'https://blog.angeworld.cc/market', iconKey: 'market', icon: BRAND_MARKET_FALLBACK_SVG },
  ];

  const ecosystemProducts = [
    {
      name: 'Open-Box',
      iconKey: 'openbox',
      desc: t('about.openboxDesc'),
      href: OPEN_BOX_REPO_URL,
      icon: icons.router,
    },
    {
      name: 'OPENDOOR',
      iconKey: 'opendoor',
      desc: t('about.opendoorDesc'),
      href: 'https://ai.opendoor.sbs',
      icon: icons.sparkles,
    },
    {
      name: 'DownMan',
      iconKey: 'downman',
      desc: t('about.downmanDesc'),
      href: 'https://downman.sbs',
      icon: icons.download,
    },
    {
      name: 'TOPIP',
      iconKey: 'topip',
      desc: t('about.topipDesc'),
      href: 'https://topip.sbs',
      icon: icons.globe,
    },
  ];

  container.innerHTML = `
    <div class="subtabs" role="tablist" id="about-subtabs" aria-label="${t('about.subtabsAria')}">
      <button type="button" class="subtab-btn is-active" data-atab="about" role="tab" aria-selected="true">${t('about.tabAbout')}</button>
      <button type="button" class="subtab-btn" data-atab="updates" role="tab" aria-selected="false">
        <span data-about-upd-tab-lbl>${t('about.tabUpdates')}</span>
        <span class="ver-update-dot" id="about-tab-upd-dot" hidden></span>
      </button>
    </div>

    <div class="about-stack" data-apanel="about">
      <section class="card about-hero-card">
        <div class="about-hero-top">
          <div class="about-hero-brand">
            <img class="about-brand-logo" data-about-logo alt="" width="44" height="44" />
            <div class="about-brand-copy">
              <div class="about-brand-title-row">
                <h2 class="about-brand-title" data-about-brand-name></h2>
                <span class="ver-pill mono" data-about-version></span>
              </div>
              <p class="about-brand-tagline">${t('about.tagline')}</p>
            </div>
          </div>
          <a class="btn about-release-btn" href="${ANGE_CHROME_REPO_URL}" target="_blank" rel="noopener noreferrer">
            ${BRAND_GITHUB_COLOR_SVG}
            <span>${t('about.githubRepoBtn')}</span>
          </a>
        </div>

        <div class="about-runtime-grid">
          <div class="about-runtime-item">
            <span class="about-runtime-ico">${RUNTIME_DOCKER_COLOR_SVG}</span>
            <div class="about-runtime-body">
              <div class="about-runtime-head">
                <span class="about-runtime-name">${t('about.runtimeDocker')}</span>
                <span class="badge accent about-local-pill">${t('about.localPill')}</span>
              </div>
              <p class="about-runtime-sub ${poolSubMono ? 'mono' : ''}" data-about-pool-sub></p>
            </div>
          </div>

          <div class="about-runtime-item">
            <span class="about-runtime-ico">${RUNTIME_STREAM_COLOR_SVG}</span>
            <div class="about-runtime-body">
              <div class="about-runtime-head">
                <span class="about-runtime-name">${t('about.runtimeStream')}</span>
              </div>
              <p class="about-runtime-sub" data-about-stream-sub></p>
            </div>
          </div>

          <div class="about-runtime-item">
            <span class="about-runtime-ico">${RUNTIME_GATEWAY_COLOR_SVG}</span>
            <div class="about-runtime-body">
              <div class="about-runtime-head">
                <span class="about-runtime-name">${t('about.runtimeGateway')}</span>
              </div>
              <p class="about-runtime-sub">${t('about.runtimeGatewaySub')}</p>
            </div>
          </div>
        </div>
      </section>

      <section class="card about-featured-card">
        <div class="about-featured-main">
          <div class="about-featured-logo" aria-hidden="true">
            ${ANGE_PANEL_LOGO_SVG}
          </div>
          <div class="about-featured-copy">
            <div class="about-featured-title-row">
              <h3 class="about-featured-title">AnGe-Panel</h3>
              <span class="badge accent">${t('about.officialIntegration')}</span>
            </div>
            <p class="about-featured-desc">${t('about.panelDesc')}</p>
          </div>
        </div>
        <div class="about-featured-actions">
          <a class="btn btn-primary" href="${ANGE_PANEL_SITE_URL}" target="_blank" rel="noopener noreferrer">
            <span>${t('about.visitSite')}</span>
            ${icons.arrowUpRight}
          </a>
          <a class="btn" href="${ANGE_PANEL_REPO_URL}" target="_blank" rel="noopener noreferrer">
            ${BRAND_GITHUB_COLOR_SVG}
            <span>GitHub</span>
          </a>
        </div>
      </section>

      <section class="about-community-sec">
        <div class="about-sec-head">
          <h2 class="about-sec-title">${t('about.communityTitle')}</h2>
          <span class="about-sec-sub">${t('about.communitySub')}</span>
        </div>

        <div class="about-community-chips" id="about-community-chips"></div>

        <div class="about-eco-grid" id="about-eco-grid"></div>
      </section>

      <footer class="about-footer">
        <div class="about-footer-left">
          <span class="about-footer-strong">${t('about.footerTitle')}</span>
          <span class="about-footer-sep" aria-hidden="true">·</span>
          <span>${t('about.footerStack')}</span>
          <span class="about-footer-sep" aria-hidden="true">·</span>
          <button type="button" class="about-license-btn" id="about-license-btn">${t('about.licenseBtn')}</button>
        </div>
        <a class="about-changelog-link" href="${ANGE_CHROME_RELEASES_URL}" target="_blank" rel="noopener noreferrer">
          <span>${t('about.changelogBtn')}</span>
          ${icons.arrowUpRight}
        </a>
      </footer>
    </div>

    <div class="settings-panel" data-apanel="updates" hidden>
      <section class="card" id="st-updates-chrome-card" style="overflow:hidden;">
        <div class="card-head">
          <div class="updates-head-left">
            <h2 class="card-title" data-i18n="st.updChromeCardTitle"></h2>
            <span class="badge" id="st-chrome-state-badge">
              <span class="dot" id="st-chrome-state-dot"></span>
              <span id="st-chrome-state-txt"></span>
            </span>
          </div>
          <div class="updates-head-actions">
            <button type="button" class="btn" id="st-chrome-check-btn">
              <span id="st-chrome-check-txt"></span>
            </button>
            <button type="button" class="btn btn-primary" id="st-chrome-apply-btn">
              <span id="st-chrome-apply-txt"></span>
            </button>
          </div>
        </div>
        <div class="updates-card-body">
          <div class="updates-progress-box" id="st-chrome-progress-box" hidden>
            <div class="updates-progress-head">
              <span class="updates-progress-stage" id="st-chrome-progress-stage"></span>
              <span class="updates-progress-pct mono tabular-nums" id="st-chrome-progress-pct">0%</span>
            </div>
            <div class="updates-progress-track">
              <div class="updates-progress-fill" id="st-chrome-progress-fill"></div>
            </div>
          </div>

          <div class="updates-meta-grid cols-3">
            <div class="updates-meta-cell">
              <div class="updates-meta-label" data-i18n="st.updCurImgLabel"></div>
              <div class="updates-meta-val mono tabular-nums" id="st-chrome-cur-ver">-</div>
              <div class="updates-meta-sub mono" id="st-chrome-img-ref">lscr.io/linuxserver/chrome:latest</div>
            </div>
            <div class="updates-meta-cell">
              <div class="updates-meta-label" data-i18n="st.updLatestImgLabel"></div>
              <div class="updates-meta-val mono tabular-nums" id="st-chrome-latest-ver">-</div>
              <div class="updates-meta-sub" id="st-chrome-checked-sub"></div>
            </div>
            <div class="updates-meta-cell">
              <div class="updates-meta-label" data-i18n="st.updWsSyncLabel"></div>
              <div class="updates-meta-val mono tabular-nums" id="st-chrome-ws-val">-</div>
              <div class="updates-meta-sub" id="st-chrome-ws-sub"></div>
            </div>
          </div>

          <div class="updates-rows">
            <div class="setting-row">
              <div class="setting-info">
                <div class="setting-name" data-i18n="st.updAutoName"></div>
                <div class="setting-desc" data-i18n="st.updAutoDesc"></div>
              </div>
              <div class="setting-ctrl">
                <button type="button" class="switch" id="st-upd-auto-switch" role="switch" aria-checked="true"></button>
              </div>
            </div>

            <div class="setting-row" id="st-upd-schedule-row">
              <div class="setting-info">
                <div class="setting-name" data-i18n="st.updScheduleName"></div>
                <div class="setting-desc" data-i18n="st.updScheduleDesc"></div>
              </div>
              <div class="setting-ctrl">
                <div class="updates-sched-ctrls">
                  <select class="select" id="st-upd-freq" data-i18n-aria="st.updFreqAria"></select>
                  <select class="select" id="st-upd-weekday" data-i18n-aria="st.updWeekdayAria"></select>
                  <select class="select mono tabular-nums" id="st-upd-hour" data-i18n-aria="st.updHourAria"></select>
                </div>
              </div>
            </div>

            <div class="setting-row">
              <div class="setting-info">
                <div class="setting-name" data-i18n="st.updPruneName"></div>
                <div class="setting-desc" data-i18n="st.updPruneDesc"></div>
              </div>
              <div class="setting-ctrl">
                <button type="button" class="switch" id="st-upd-prune-switch" role="switch" aria-checked="true"></button>
              </div>
            </div>
          </div>
        </div>
      </section>

      <section class="card" id="st-updates-gateway-card" style="overflow:hidden;">
        <div class="card-head">
          <div class="updates-head-left">
            <h2 class="card-title" data-i18n="st.updGwCardTitle"></h2>
            <span class="badge" id="st-gw-state-badge">
              <span class="dot" id="st-gw-state-dot"></span>
              <span id="st-gw-state-txt"></span>
            </span>
          </div>
          <div class="updates-head-actions">
            <button type="button" class="btn" id="st-gw-check-btn">
              <span id="st-gw-check-txt"></span>
            </button>
            <a class="updates-link-btn" id="st-gw-release-link" target="_blank" rel="noopener noreferrer">
              <span data-i18n="st.updReleaseNotesBtn"></span>
              ${icons.arrowUpRight}
            </a>
          </div>
        </div>
        <div class="updates-card-body">
          <div class="updates-meta-grid cols-2">
            <div class="updates-meta-cell">
              <div class="updates-meta-label" data-i18n="st.updGwCurVerLabel"></div>
              <div class="updates-meta-val mono tabular-nums" id="st-gw-cur-ver">-</div>
              <div class="updates-meta-sub" id="st-gw-init-sub"></div>
            </div>
            <div class="updates-meta-cell">
              <div class="updates-meta-label" data-i18n="st.updGwLatestLabel"></div>
              <div class="updates-meta-val mono tabular-nums" id="st-gw-latest-ver">-</div>
              <div class="updates-meta-sub mono" id="st-gw-repo-sub">github.com/liandu2024/AnGe-Chrome</div>
            </div>
          </div>

          <div class="updates-cmd-sec">
            <div>
              <div class="seg-group" id="st-gw-cmd-seg" role="tablist">
                <button type="button" class="seg-btn is-active" data-upgmode="manual" data-i18n="st.updSegManual"></button>
                <button type="button" class="seg-btn" data-upgmode="cron" data-i18n="st.updSegCron"></button>
              </div>
            </div>
            <div class="updates-cmd-well">
              <code class="updates-cmd-code mono" id="st-gw-cmd-code"></code>
              <button type="button" class="icon-btn" id="st-gw-cmd-copy">${icons.copy}</button>
            </div>
            <p class="updates-cmd-note" data-i18n="st.updGwNote"></p>
          </div>
        </div>
      </section>
    </div>
  `;

  const logoEl = container.querySelector('[data-about-logo]');
  logoEl.src = logoSrc;
  logoEl.alt = brandName;
  container.querySelector('[data-about-brand-name]').textContent = brandName;
  container.querySelector('[data-about-version]').textContent = `v${version}`;
  container.querySelector('[data-about-pool-sub]').textContent = poolSub;
  container.querySelector('[data-about-stream-sub]').textContent = streamSub;

  const chipsWrap = container.querySelector('#about-community-chips');
  communityLinks.forEach((item) => {
    const a = document.createElement('a');
    a.className = 'about-chip-link';
    a.href = item.href;
    a.target = '_blank';
    a.rel = 'noopener noreferrer';

    const icoSpan = document.createElement('span');
    icoSpan.className = 'about-chip-ico';
    if (item.iconKey) {
      const img = document.createElement('img');
      img.className = 'about-chip-favicon';
      img.src = `/admin/api/about/site-icon/${item.iconKey}`;
      img.alt = '';
      img.loading = 'lazy';
      img.onerror = () => {
        icoSpan.innerHTML = item.icon;
      };
      icoSpan.appendChild(img);
    } else {
      icoSpan.innerHTML = item.icon;
    }

    const lblSpan = document.createElement('span');
    lblSpan.textContent = item.label;
    a.append(icoSpan, lblSpan);
    chipsWrap.appendChild(a);
  });

  const ecoGrid = container.querySelector('#about-eco-grid');
  ecosystemProducts.forEach((prod) => {
    const card = document.createElement('a');
    card.className = 'about-eco-card';
    card.href = prod.href;
    card.target = '_blank';
    card.rel = 'noopener noreferrer';
    card.innerHTML = `
      <div class="about-eco-main">
        <span class="about-eco-ico has-favicon" data-eco-ico></span>
        <div class="about-eco-copy">
          <div class="about-eco-name" data-name></div>
          <p class="about-eco-desc" data-desc></p>
        </div>
      </div>
      <span class="about-eco-arrow">${icons.arrowUpRight}</span>
    `;
    const icoBox = card.querySelector('[data-eco-ico]');
    if (prod.iconKey) {
      const img = document.createElement('img');
      img.className = 'about-site-favicon';
      img.src = `/admin/api/about/site-icon/${prod.iconKey}`;
      img.alt = prod.name;
      img.loading = 'lazy';
      img.onerror = () => {
        icoBox.classList.remove('has-favicon');
        icoBox.innerHTML = prod.icon;
      };
      icoBox.appendChild(img);
    } else {
      icoBox.classList.remove('has-favicon');
      icoBox.innerHTML = prod.icon;
    }
    card.querySelector('[data-name]').textContent = prod.name;
    card.querySelector('[data-desc]').textContent = prod.desc;
    ecoGrid.appendChild(card);
  });

  container.querySelector('#about-license-btn').onclick = () => {
    openModal((dialog, close) => {
      dialog.innerHTML = `
        <div class="modal-head">
          <h3 class="modal-title">${t('about.licenseBtn')}</h3>
          <button type="button" class="icon-btn" data-close aria-label="${t('common.close')}">${icons.close}</button>
        </div>
        <div class="modal-body">
          <pre class="code-well mono" data-license-text style="margin:0;"></pre>
        </div>
        <div class="modal-foot">
          <button type="button" class="btn btn-primary" data-close>${t('common.close')}</button>
        </div>
      `;
      dialog.querySelector('[data-license-text]').textContent = buildOpenSourceLicensesText();
      dialog.querySelectorAll('[data-close]').forEach((btn) => {
        btn.onclick = () => close();
      });
    });
  };

  const aboutTabUpdDot = container.querySelector('#about-tab-upd-dot');
  const chromeStateBadge = container.querySelector('#st-chrome-state-badge');
  const chromeStateDot = container.querySelector('#st-chrome-state-dot');
  const chromeStateTxt = container.querySelector('#st-chrome-state-txt');
  const chromeCheckBtn = container.querySelector('#st-chrome-check-btn');
  const chromeCheckTxt = container.querySelector('#st-chrome-check-txt');
  const chromeApplyBtn = container.querySelector('#st-chrome-apply-btn');
  const chromeApplyTxt = container.querySelector('#st-chrome-apply-txt');
  const chromeProgressBox = container.querySelector('#st-chrome-progress-box');
  const chromeProgressStage = container.querySelector('#st-chrome-progress-stage');
  const chromeProgressPct = container.querySelector('#st-chrome-progress-pct');
  const chromeProgressFill = container.querySelector('#st-chrome-progress-fill');
  const chromeCurVerEl = container.querySelector('#st-chrome-cur-ver');
  const chromeImgRefEl = container.querySelector('#st-chrome-img-ref');
  const chromeLatestVerEl = container.querySelector('#st-chrome-latest-ver');
  const chromeCheckedSubEl = container.querySelector('#st-chrome-checked-sub');
  const chromeWsValEl = container.querySelector('#st-chrome-ws-val');
  const chromeWsSubEl = container.querySelector('#st-chrome-ws-sub');

  const updAutoSwitch = container.querySelector('#st-upd-auto-switch');
  const updScheduleRow = container.querySelector('#st-upd-schedule-row');
  const updFreqSelect = container.querySelector('#st-upd-freq');
  const updWeekdaySelect = container.querySelector('#st-upd-weekday');
  const updHourSelect = container.querySelector('#st-upd-hour');
  const updPruneSwitch = container.querySelector('#st-upd-prune-switch');

  const gwStateBadge = container.querySelector('#st-gw-state-badge');
  const gwStateDot = container.querySelector('#st-gw-state-dot');
  const gwStateTxt = container.querySelector('#st-gw-state-txt');
  const gwCheckBtn = container.querySelector('#st-gw-check-btn');
  const gwCheckTxt = container.querySelector('#st-gw-check-txt');
  const gwReleaseLink = container.querySelector('#st-gw-release-link');
  const gwCurVerEl = container.querySelector('#st-gw-cur-ver');
  const gwInitSubEl = container.querySelector('#st-gw-init-sub');
  const gwLatestVerEl = container.querySelector('#st-gw-latest-ver');
  const gwRepoSubEl = container.querySelector('#st-gw-repo-sub');
  const gwCmdSegBtns = Array.from(container.querySelectorAll('#st-gw-cmd-seg .seg-btn'));
  const gwCmdCodeEl = container.querySelector('#st-gw-cmd-code');
  const gwCmdCopyBtn = container.querySelector('#st-gw-cmd-copy');

  container.querySelectorAll('[data-i18n]').forEach((el) => {
    el.textContent = t(el.dataset.i18n);
  });
  container.querySelectorAll('[data-i18n-aria]').forEach((el) => {
    el.setAttribute('aria-label', t(el.dataset.i18nAria));
  });

  const paintAboutUpdateDot = () => {
    const hasAny = updatesSnapshot && typeof updatesSnapshot.hasUpdate === 'boolean'
      ? updatesSnapshot.hasUpdate
      : Boolean(boot && boot.hasUpdate);
    if (aboutTabUpdDot) {
      aboutTabUpdDot.hidden = !hasAny;
    }
  };

  const recomputeDirty = () => {
    const nextDirty = JSON.stringify(updatesConfig) !== cleanSerialized;
    if (nextDirty !== isDirty) {
      isDirty = nextDirty;
      syncTopbar();
    }
  };

  const handleSaveUpdateSettings = async () => {
    if (!settingsReady || saving || typeof api.saveUpdateSettings !== 'function') return;
    saving = true;
    paintUpdateSettingsControls();
    syncTopbar();
    try {
      const res = await api.saveUpdateSettings({
        configured: true,
        ...updatesConfig,
      });
      if (disposed) return;
      saving = false;
      if (!res?.settings) throw new Error(t('st.saveFail'));
      const saved = normalizeUpdatesConfig(res.settings);
      loadedUpdatesConfig = { ...saved };
      updatesConfig = { ...saved };
      cleanSerialized = JSON.stringify(loadedUpdatesConfig);
      isDirty = false;
      if (updatesSnapshot && typeof updatesSnapshot === 'object') {
        updatesSnapshot = { ...updatesSnapshot, settings: saved };
      }
      paintUpdateSettingsControls();
      syncTopbar();
      if (typeof showToast === 'function') {
        showToast(t('st.savedToast'), 'ok');
      }
    } catch (err) {
      saving = false;
      if (disposed) return;
      paintUpdateSettingsControls();
      syncTopbar();
      if (typeof showToast === 'function') {
        showToast((err && err.message) || t('st.saveFail'), 'err');
      }
    }
  };

  const syncTopbar = () => {
    if (activeSubTab === 'about' && !isDirty) {
      setTopbar({
        title: t('nav.about'),
        actions: [buildTopGithubLink()],
      });
      return;
    }
    setTopbar({
      title: t('nav.about'),
      meta: (slot) => {
        if (isDirty) {
          const dirtyPill = document.createElement('span');
          dirtyPill.className = 'badge warn';
          dirtyPill.id = 'about-upd-dirty-badge';
          const dot = document.createElement('span');
          dot.className = 'dot warn';
          const lbl = document.createElement('span');
          lbl.textContent = t('st.unsavedPill');
          dirtyPill.append(dot, lbl);
          slot.appendChild(dirtyPill);
        }
      },
      actions: [
        {
          id: 'about-upd-reset-btn',
          label: t('common.reset'),
          disabled: saving || !isDirty,
          onClick: () => {
            updatesConfig = { ...loadedUpdatesConfig };
            isDirty = false;
            paintUpdateSettingsControls();
            syncTopbar();
            if (typeof showToast === 'function') {
              showToast(t('st.resetOkToast'), 'ok');
            }
          },
        },
        {
          id: 'about-upd-save-btn',
          label: saving ? t('st.savingBtn') : t('st.saveBtn'),
          icon: icons.save,
          primary: true,
          disabled: saving || !settingsReady,
          onClick: () => handleSaveUpdateSettings(),
        },
      ],
    });
  };

  const applyActiveSubTab = (tab, { syncUrl = true } = {}) => {
    const nextTab = validSubTabs.includes(tab) ? tab : 'about';
    activeSubTab = nextTab;
    container.querySelectorAll('#about-subtabs .subtab-btn').forEach((btn) => {
      const active = btn.dataset.atab === activeSubTab;
      btn.classList.toggle('is-active', active);
      btn.setAttribute('aria-selected', String(active));
    });
    container.querySelectorAll('[data-apanel]').forEach((panel) => {
      panel.hidden = panel.dataset.apanel !== activeSubTab;
    });
    if (typeof sessionStorage !== 'undefined') {
      try {
        sessionStorage.setItem(ABOUT_SUBTAB_STORAGE_KEY, activeSubTab);
      } catch (_) {}
    }
    if (syncUrl) {
      if (typeof syncRouteParam === 'function') {
        syncRouteParam(activeSubTab);
      } else if (typeof history !== 'undefined' && typeof history.replaceState === 'function') {
        const nextHash = `#/about?${activeSubTab}`;
        if (typeof window === 'undefined' || !window.location || window.location.hash !== nextHash) {
          history.replaceState(null, '', nextHash);
        }
      }
    }
    syncTopbar();
  };

  container.querySelectorAll('#about-subtabs .subtab-btn').forEach((btn) => {
    btn.onclick = () => {
      applyActiveSubTab(btn.dataset.atab, { syncUrl: true });
    };
  });

  const populateUpdateScheduleOptions = () => {
    if (updFreqSelect) {
      updFreqSelect.innerHTML = '';
      [
        ['weekly', t('st.updFreqWeekly')],
        ['daily', t('st.updFreqDaily')],
      ].forEach(([val, lbl]) => {
        const opt = document.createElement('option');
        opt.value = val;
        opt.textContent = lbl;
        if (val === updatesConfig.chromeScheduleFreq) opt.selected = true;
        updFreqSelect.appendChild(opt);
      });
    }
    if (updWeekdaySelect) {
      updWeekdaySelect.innerHTML = '';
      for (let d = 0; d <= 6; d++) {
        const opt = document.createElement('option');
        opt.value = String(d);
        opt.textContent = t(`st.updDay${d}`);
        if (d === updatesConfig.chromeScheduleWeekday) opt.selected = true;
        updWeekdaySelect.appendChild(opt);
      }
    }
    if (updHourSelect) {
      updHourSelect.innerHTML = '';
      for (let h = 0; h <= 23; h++) {
        const opt = document.createElement('option');
        opt.value = String(h);
        opt.textContent = `${String(h).padStart(2, '0')}:00`;
        if (h === updatesConfig.chromeScheduleHour) opt.selected = true;
        updHourSelect.appendChild(opt);
      }
    }
  };

  const paintUpdateSettingsControls = () => {
    populateUpdateScheduleOptions();
    if (updAutoSwitch) {
      updAutoSwitch.setAttribute('aria-checked', String(Boolean(updatesConfig.chromeAutoUpdate)));
    }
    if (updPruneSwitch) {
      updPruneSwitch.setAttribute('aria-checked', String(Boolean(updatesConfig.chromePruneOldImages)));
    }
    const locked = !settingsReady || saving;
    if (updAutoSwitch) updAutoSwitch.disabled = locked;
    if (updPruneSwitch) updPruneSwitch.disabled = locked;
    const schedDisabled = locked || !updatesConfig.chromeAutoUpdate;
    if (updScheduleRow) updScheduleRow.classList.toggle('is-disabled', schedDisabled);
    if (updFreqSelect) updFreqSelect.disabled = schedDisabled;
    if (updWeekdaySelect) {
      updWeekdaySelect.hidden = updatesConfig.chromeScheduleFreq === 'daily';
      updWeekdaySelect.disabled = schedDisabled;
    }
    if (updHourSelect) updHourSelect.disabled = schedDisabled;
  };

  const resolveBadgeMeta = (st, isGateway = false) => {
    switch (st) {
      case 'up_to_date':
        return { badgeClass: 'badge ok', dotClass: 'dot ok', text: t('st.updStateUpToDate') };
      case 'update_available':
        return { badgeClass: 'badge warn', dotClass: 'dot warn', text: t('st.updStateAvailable') };
      case 'updating':
        return { badgeClass: 'badge accent', dotClass: 'dot ok', text: t('st.updStateUpdating') };
      case 'local_build':
        return { badgeClass: 'badge accent', dotClass: 'dot', text: t('st.updStateLocalBuild') };
      case 'error':
        return { badgeClass: 'badge err', dotClass: 'dot err', text: t('st.updStateError') };
      case 'pending':
      default:
        if (isGateway && boot && String(boot.gatewayImage || '').endsWith(':local')) {
          return { badgeClass: 'badge accent', dotClass: 'dot', text: t('st.updStateLocalBuild') };
        }
        return { badgeClass: 'badge', dotClass: 'dot', text: t('st.updStatePending') };
    }
  };

  const resolveProgressStageText = (chrome) => {
    if (!chrome) return t('st.updStagePulling');
    switch (chrome.progressStage) {
      case 'reconciling':
        return t('st.updStageReconciling');
      case 'pruning':
        return t('st.updStagePruning');
      case 'done':
        return t('st.updStageDone');
      case 'pulling':
      default:
        return chrome.progressDetail
          ? `${t('st.updStagePulling')} (${chrome.progressDetail})`
          : t('st.updStagePulling');
    }
  };

  const paintUpdatesStatus = () => {
    const snap = updatesSnapshot || {};
    const chrome = snap.chrome || {};
    const gw = snap.gateway || {};
    const imgCtlAvail = snap.imageControlAvailable !== false;
    const poolEnabled = snap.poolEnabled !== false;

    paintAboutUpdateDot();

    // Card 1: Cloud Chrome
    const cState = chrome.updating ? 'updating' : (chrome.state || 'pending');
    const cMeta = resolveBadgeMeta(cState, false);
    if (chromeStateBadge) chromeStateBadge.className = cMeta.badgeClass;
    if (chromeStateDot) chromeStateDot.className = cMeta.dotClass;
    if (chromeStateTxt) chromeStateTxt.textContent = cMeta.text;

    const isUpdating = Boolean(chrome.updating) || chromeStartingApply;
    if (chromeCheckBtn) chromeCheckBtn.disabled = chromeChecking || isUpdating;
    if (chromeCheckTxt) {
      chromeCheckTxt.textContent = chromeChecking ? t('st.updCheckingBtn') : t('st.updCheckBtn');
    }
    if (chromeApplyBtn) {
      chromeApplyBtn.disabled = isUpdating || chromeChecking || !imgCtlAvail || !Boolean(chrome.updateAvailable);
      if (!imgCtlAvail) {
        chromeApplyBtn.title = t('st.updSocketUnavailableSub');
      } else if (!chrome.updateAvailable && !isUpdating) {
        const hasChecked = chrome.state === 'up_to_date' || Boolean(chrome.lastCheckedAt);
        chromeApplyBtn.title = hasChecked
          ? t('st.updApplyAlreadyLatestHint')
          : t('st.updApplyCheckFirstHint');
      } else {
        chromeApplyBtn.removeAttribute('title');
      }
    }
    if (chromeApplyTxt) {
      chromeApplyTxt.textContent = isUpdating ? t('st.updApplyingBtn') : t('st.updApplyBtn');
    }

    if (chromeProgressBox) {
      chromeProgressBox.hidden = !chrome.updating;
      if (chrome.updating) {
        const pct = Math.max(0, Math.min(100, Number(chrome.progressPercent) || 0));
        if (chromeProgressStage) chromeProgressStage.textContent = resolveProgressStageText(chrome);
        if (chromeProgressPct) chromeProgressPct.textContent = `${pct}%`;
        if (chromeProgressFill) chromeProgressFill.style.width = `${pct}%`;
      }
    }

    const curVer = chrome.currentVersion
      || (chrome.currentImageId ? String(chrome.currentImageId).replace(/^sha256:/, '').slice(0, 12) : '')
      || t('st.updVerUnknown');
    if (chromeCurVerEl) chromeCurVerEl.textContent = curVer;
    const imgRef = chrome.imageRef || 'lscr.io/linuxserver/chrome:latest';
    if (chromeImgRefEl) {
      chromeImgRefEl.textContent = imgRef;
      chromeImgRefEl.title = imgRef;
    }

    const latestVer = chrome.latestVersion
      || (chrome.latestDigest ? String(chrome.latestDigest).replace(/^sha256:/, '').slice(0, 12) : '')
      || (chrome.lastCheckedAt ? curVer : t('st.updVerUnknown'));
    if (chromeLatestVerEl) {
      chromeLatestVerEl.textContent = latestVer;
      chromeLatestVerEl.classList.toggle('is-warn', Boolean(chrome.updateAvailable));
    }
    if (chromeCheckedSubEl) {
      chromeCheckedSubEl.title = chrome.lastError || '';
      chromeCheckedSubEl.textContent = chrome.lastCheckedAt && typeof formatRelativeTime === 'function'
        ? t('st.updLastChecked', { rel: formatRelativeTime(chrome.lastCheckedAt) })
        : t('st.updNeverChecked');
    }

    const ws = chrome.workspaces || {};
    const wsTotal = Number(ws.total) || 0;
    const wsSynced = Number(ws.upToDate) || 0;
    const wsActiveOld = Number(ws.activeUsingOld) || 0;
    if (chromeWsValEl) {
      if (imgCtlAvail && poolEnabled && wsTotal === 0) {
        chromeWsValEl.textContent = t('st.updWsNoneVal');
        chromeWsValEl.classList.remove('mono');
      } else {
        chromeWsValEl.textContent = t('st.updWsSyncedVal', { synced: wsSynced, total: wsTotal });
        chromeWsValEl.classList.add('mono');
      }
    }
    if (chromeWsSubEl) {
      if (!imgCtlAvail) {
        chromeWsSubEl.textContent = t('st.updSocketUnavailableSub');
      } else if (!poolEnabled) {
        chromeWsSubEl.textContent = t('st.updWsSingleModeSub');
      } else if (wsTotal === 0) {
        chromeWsSubEl.textContent = t('st.updWsNoneSub');
      } else if (wsActiveOld > 0) {
        chromeWsSubEl.textContent = t('st.updWsPendingActiveSub', { n: wsActiveOld });
      } else {
        chromeWsSubEl.textContent = t('st.updWsActiveSafeSub');
      }
    }

    // Card 2: Gateway
    const gMeta = resolveBadgeMeta(gw.state || 'pending', true);
    if (gwStateBadge) gwStateBadge.className = gMeta.badgeClass;
    if (gwStateDot) gwStateDot.className = gMeta.dotClass;
    if (gwStateTxt) gwStateTxt.textContent = gMeta.text;
    if (gwCheckBtn) gwCheckBtn.disabled = gwChecking;
    if (gwCheckTxt) {
      gwCheckTxt.textContent = gwChecking ? t('st.updCheckingBtn') : t('st.updCheckBtn');
    }
    if (gwReleaseLink) {
      gwReleaseLink.href = gw.releaseUrl || ANGE_CHROME_RELEASES_URL;
    }

    const bootVer = `v${String(version).replace(/^v/, '')}`;
    const gwCurVer = gw.currentVersion || bootVer;
    if (gwCurVerEl) gwCurVerEl.textContent = gwCurVer;
    if (gwInitSubEl) {
      gwInitSubEl.textContent = gw.initHash
        ? t('st.updGwInitSyncHashSub', { hash: gw.initHash })
        : t('st.updGwInitSyncSub');
    }

    let gwLatestText = gw.latestVersion || '';
    if (!gwLatestText) {
      if (gw.lastCheckedAt && gw.hasRelease === false) {
        gwLatestText = t('st.updGwNoReleaseVal');
      } else {
        gwLatestText = gwCurVer;
      }
    }
    if (gwLatestVerEl) {
      gwLatestVerEl.textContent = gwLatestText;
      gwLatestVerEl.classList.toggle('is-warn', Boolean(gw.updateAvailable));
    }
    if (gwRepoSubEl) {
      gwRepoSubEl.title = gw.lastError || '';
      const repoName = gw.repo || 'liandu2024/AnGe-Chrome';
      gwRepoSubEl.textContent = gw.localBuild
        ? t('st.updGwLocalSub')
        : `github.com/${repoName}`;
    }

    gwCmdSegBtns.forEach((btn) => {
      const active = btn.dataset.upgmode === upgradeCmdMode;
      btn.classList.toggle('is-active', active);
    });
    if (gwCmdCodeEl) {
      gwCmdCodeEl.textContent = upgradeCmdMode === 'cron' ? CRON_UPGRADE_CMD : MANUAL_UPGRADE_CMD;
    }
    if (gwCmdCopyBtn) {
      gwCmdCopyBtn.title = t('st.updCopyCmdTitle');
      gwCmdCopyBtn.setAttribute('aria-label', t('st.updCopyCmdTitle'));
    }
  };

  const stopUpdatesPolling = () => {
    if (updatesPollTimer) {
      clearInterval(updatesPollTimer);
      updatesPollTimer = null;
    }
  };

  const ensureUpdatesPolling = () => {
    if (updatesPollTimer || disposed) return;
    updatesPollTimer = setInterval(() => {
      loadUpdatesSnapshot({ fromPoll: true });
    }, 1200);
  };

  const applyIncomingUpdatesSettings = (rawSettings) => {
    // Both initial requests include settings. A delayed response must not undo a later save.
    if (settingsReady || !rawSettings || typeof rawSettings !== 'object' || Array.isArray(rawSettings)) return;
    settingsReady = true;
    loadedUpdatesConfig = normalizeUpdatesConfig(rawSettings);
    cleanSerialized = JSON.stringify(loadedUpdatesConfig);
    updatesConfig = { ...loadedUpdatesConfig };
    paintUpdateSettingsControls();
    syncTopbar();
  };

  const applyUpdatesSnapshotPayload = (snap, { fromPoll = false } = {}) => {
    if (!snap || typeof snap !== 'object') return;
    const prevUpdating = wasChromeUpdating;
    updatesSnapshot = snap;
    if (snap.settings && !fromPoll) {
      applyIncomingUpdatesSettings(snap.settings);
    }
    if (typeof setGlobalHasUpdate === 'function' && typeof snap.hasUpdate === 'boolean') {
      setGlobalHasUpdate(snap.hasUpdate);
    }
    const nowUpdating = Boolean(snap.chrome && snap.chrome.updating);
    wasChromeUpdating = nowUpdating;
    if (nowUpdating) {
      ensureUpdatesPolling();
    } else {
      stopUpdatesPolling();
      if (fromPoll && prevUpdating && snap.chrome && typeof showToast === 'function') {
        if (snap.chrome.lastError) {
          showToast(snap.chrome.lastError, 'err');
        } else {
          const activeOld = Number(snap.chrome.workspaces && snap.chrome.workspaces.activeUsingOld) || 0;
          if (activeOld > 0) {
            showToast(t('st.updDoneActiveToast', { n: activeOld }), 'ok');
          } else {
            showToast(t('st.updDoneToast'), 'ok');
          }
        }
      }
    }
    paintUpdatesStatus();
  };

  const loadUpdateSettings = async () => {
    if (!api || typeof api.getUpdateSettings !== 'function') return;
    try {
      const res = await api.getUpdateSettings();
      if (disposed) return;
      applyIncomingUpdatesSettings(res.settings);
    } catch (err) {
      if (!disposed && !settingsReady && activeSubTab === 'updates') {
        showToast(err.message || t('st.loadFail'), 'err');
      }
    }
  };

  const loadUpdatesSnapshot = async ({ fromPoll = false } = {}) => {
    if (!api || typeof api.getUpdates !== 'function') return;
    try {
      const snap = await api.getUpdates();
      if (disposed) return;
      applyUpdatesSnapshotPayload(snap, { fromPoll });
    } catch (err) {
      if (!fromPoll && !disposed) {
        if (activeSubTab === 'updates') showToast(err.message || t('st.loadFail'), 'err');
        paintUpdatesStatus();
      }
    }
  };

  if (updAutoSwitch) {
    updAutoSwitch.onclick = () => {
      updatesConfig = { ...updatesConfig, chromeAutoUpdate: !updatesConfig.chromeAutoUpdate };
      paintUpdateSettingsControls();
      recomputeDirty();
    };
  }
  if (updPruneSwitch) {
    updPruneSwitch.onclick = () => {
      updatesConfig = { ...updatesConfig, chromePruneOldImages: !updatesConfig.chromePruneOldImages };
      paintUpdateSettingsControls();
      recomputeDirty();
    };
  }
  if (updFreqSelect) {
    updFreqSelect.addEventListener('change', () => {
      updatesConfig = {
        ...updatesConfig,
        chromeScheduleFreq: updFreqSelect.value === 'daily' ? 'daily' : 'weekly',
      };
      paintUpdateSettingsControls();
      recomputeDirty();
    });
  }
  if (updWeekdaySelect) {
    updWeekdaySelect.addEventListener('change', () => {
      const parsed = parseInt(updWeekdaySelect.value, 10);
      updatesConfig = {
        ...updatesConfig,
        chromeScheduleWeekday: Number.isInteger(parsed) && parsed >= 0 && parsed <= 6 ? parsed : 0,
      };
      recomputeDirty();
    });
  }
  if (updHourSelect) {
    updHourSelect.addEventListener('change', () => {
      const parsed = parseInt(updHourSelect.value, 10);
      updatesConfig = {
        ...updatesConfig,
        chromeScheduleHour: Number.isInteger(parsed) && parsed >= 0 && parsed <= 23 ? parsed : 4,
      };
      recomputeDirty();
    });
  }

  if (chromeCheckBtn) {
    chromeCheckBtn.onclick = async () => {
      if (chromeChecking || (updatesSnapshot && updatesSnapshot.chrome && updatesSnapshot.chrome.updating)) return;
      chromeChecking = true;
      paintUpdatesStatus();
      if (typeof showToast === 'function') showToast(t('st.updCheckingChromeToast'), 'ok');
      try {
        const snap = await api.checkUpdates('chrome');
        if (disposed) return;
        chromeChecking = false;
        applyUpdatesSnapshotPayload(snap);
        if (typeof showToast === 'function') {
          if (snap && snap.chrome && snap.chrome.updateAvailable) {
            showToast(t('st.updChromeFoundToast', { ver: snap.chrome.latestVersion || '' }), 'ok');
          } else {
            showToast(t('st.updChromeLatestToast'), 'ok');
          }
        }
      } catch (err) {
        chromeChecking = false;
        if (disposed) return;
        if (err && err.payload && err.payload.snapshot) {
          applyUpdatesSnapshotPayload(err.payload.snapshot);
        } else {
          paintUpdatesStatus();
        }
        if (typeof showToast === 'function') {
          showToast((err && err.message) || t('st.updCheckFailToast'), 'err');
        }
      }
    };
  }

  if (chromeApplyBtn) {
    chromeApplyBtn.onclick = async () => {
      const canApply = Boolean(updatesSnapshot && updatesSnapshot.chrome && updatesSnapshot.chrome.updateAvailable);
      if (chromeStartingApply || chromeChecking || !canApply) return;
      chromeStartingApply = true;
      paintUpdatesStatus();
      try {
        const snap = await api.applyChromeUpdate();
        if (disposed) return;
        chromeStartingApply = false;
        applyUpdatesSnapshotPayload(snap);
        if (typeof showToast === 'function') showToast(t('st.updStartedToast'), 'ok');
      } catch (err) {
        chromeStartingApply = false;
        if (disposed) return;
        if (err && err.payload && err.payload.snapshot) {
          applyUpdatesSnapshotPayload(err.payload.snapshot);
        } else {
          paintUpdatesStatus();
        }
        if (typeof showToast === 'function') {
          showToast((err && err.message) || t('st.updApplyFailToast'), 'err');
        }
      }
    };
  }

  if (gwCheckBtn) {
    gwCheckBtn.onclick = async () => {
      if (gwChecking) return;
      gwChecking = true;
      paintUpdatesStatus();
      if (typeof showToast === 'function') showToast(t('st.updCheckingGwToast'), 'ok');
      try {
        const snap = await api.checkUpdates('gateway');
        if (disposed) return;
        gwChecking = false;
        applyUpdatesSnapshotPayload(snap);
        const gw = (snap && snap.gateway) || {};
        if (typeof showToast === 'function') {
          if (gw.updateAvailable) {
            showToast(t('st.updGwFoundToast', { ver: gw.latestVersion || '' }), 'ok');
          } else if (gw.hasRelease === false) {
            showToast(t('st.updGwNoReleaseToast'), 'ok');
          } else {
            showToast(t('st.updGwLatestToast', { ver: gw.currentVersion || '' }), 'ok');
          }
        }
      } catch (err) {
        gwChecking = false;
        if (disposed) return;
        if (err && err.payload && err.payload.snapshot) {
          applyUpdatesSnapshotPayload(err.payload.snapshot);
        } else {
          paintUpdatesStatus();
        }
        if (typeof showToast === 'function') {
          showToast((err && err.message) || t('st.updCheckFailToast'), 'err');
        }
      }
    };
  }

  gwCmdSegBtns.forEach((btn) => {
    btn.onclick = () => {
      upgradeCmdMode = btn.dataset.upgmode === 'cron' ? 'cron' : 'manual';
      paintUpdatesStatus();
    };
  });
  if (gwCmdCopyBtn) {
    gwCmdCopyBtn.onclick = () => {
      const cmd = upgradeCmdMode === 'cron' ? CRON_UPGRADE_CMD : MANUAL_UPGRADE_CMD;
      if (typeof copyToClipboard === 'function') {
        copyToClipboard(cmd, t('st.updCopiedCmdToast'));
      }
    };
  }

  paintUpdateSettingsControls();
  paintUpdatesStatus();
  applyActiveSubTab(activeSubTab, { syncUrl: true });
  loadUpdateSettings();
  loadUpdatesSnapshot();

  return () => {
    disposed = true;
    stopUpdatesPolling();
  };
}
