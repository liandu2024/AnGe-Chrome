// Module 4: Single-Column Precision Runtime Settings (views/settings.js — #/settings)
import { validNewPasswordLength } from '../api.js';
import { t, getLangMode, getResolvedLang, setLangMode, normalizeLangMode } from '../i18n.js';

const STREAM_PRESETS = {
  low: {
    framerate: 24,
    videoCrf: 28,
    usePaintOver: false,
    paintOverCrf: 20,
    videoFullcolor: false,
    useCssScaling: true,
    videoBitrateMbps: 8,
    cpuEncodeThreading: true,
    audioBitrateKbps: 96,
  },
  medium: {
    framerate: 30,
    videoCrf: 22,
    usePaintOver: true,
    paintOverCrf: 14,
    videoFullcolor: false,
    useCssScaling: false,
    videoBitrateMbps: 15,
    cpuEncodeThreading: true,
    audioBitrateKbps: 128,
  },
  high: {
    framerate: 60,
    videoCrf: 14,
    usePaintOver: true,
    paintOverCrf: 8,
    videoFullcolor: true,
    useCssScaling: false,
    videoBitrateMbps: 25,
    cpuEncodeThreading: true,
    audioBitrateKbps: 192,
  },
};

const getStreamPresetLabel = (preset) => {
  switch (preset) {
    case 'low':
      return t('st.presetLow');
    case 'medium':
      return t('st.presetMedium');
    case 'high':
      return t('st.presetHigh');
    default:
      return t('st.presetCustom');
  }
};

const RADIUS_PRESETS = [0, 8, 12, 16, 20, 24];
const DEFAULT_UI_RADIUS = 16;
const MIN_UI_RADIUS = 0;
const MAX_UI_RADIUS = 28;

const ADGUARD_EXTENSION_ID = 'bgnkhhnnamicmpeenaelnjfhikgbkllg';
const IMMERSIVE_TRANSLATE_ID = 'bpoadfkcbjbfhfodiogcnhhhpibjhbnh';
const TAMPERMONKEY_ID = 'dhdgffkkebhmkfjojejmpbldmpobfkfo';
const BITWARDEN_ID = 'nngceckbapebfimnlniiiahkandclblb';
const DARK_READER_ID = 'eimadpbcbfnmbkopoojfekhnkhdbieeh';
const MAX_COMMON_EXTENSIONS = 32;

const getRecommendedExtensions = () => [
  {
    id: ADGUARD_EXTENSION_ID,
    name: t('st.extAdguardName'),
    defaultNames: ['AdGuard 广告拦截器', 'AdGuard 廣告封鎖器', 'AdGuard AdBlocker'],
    note: t('st.extAdguardNote'),
    defaultNotes: [
      '自动启用基础与中文广告过滤规则',
      '自動啟用基礎與中文廣告過濾規則',
      'Pre-configured base and CJK ad-filtering rules',
    ],
    builtin: true,
  },
  {
    id: IMMERSIVE_TRANSLATE_ID,
    name: t('st.extImmersiveName'),
    defaultNames: ['沉浸式翻译', '沉浸式翻譯', 'Immersive Translate'],
    note: t('st.extImmersiveNote'),
    defaultNotes: [
      '双语网页与视频字幕翻译',
      '雙語網頁與影片字幕翻譯',
      'Bilingual web page and video subtitle translation',
    ],
    builtin: false,
  },
  {
    id: TAMPERMONKEY_ID,
    name: 'Tampermonkey',
    defaultNames: ['Tampermonkey'],
    note: t('st.extTamperNote'),
    defaultNotes: ['用户脚本管理器', '使用者腳本管理器', 'Userscript manager'],
    builtin: false,
  },
  {
    id: BITWARDEN_ID,
    name: 'Bitwarden',
    defaultNames: ['Bitwarden'],
    note: t('st.extBitwardenNote'),
    defaultNotes: [
      '开源跨平台密码管理',
      '開源跨平台密碼管理',
      'Open-source cross-platform password manager',
    ],
    builtin: false,
  },
  {
    id: DARK_READER_ID,
    name: 'Dark Reader',
    defaultNames: ['Dark Reader'],
    note: t('st.extDarkReaderNote'),
    defaultNotes: ['网页全局深色模式', '網頁全域深色模式', 'Dark theme for every website'],
    builtin: false,
  },
];

const resolveExtensionDisplay = (item) => {
  const presets = getRecommendedExtensions();
  const matched = presets.find((p) => p.id === item.id);
  let displayName = item.name || '';
  let displayNote = item.note || '';
  if (matched) {
    if (!displayName || matched.defaultNames.includes(displayName)) {
      displayName = matched.name;
    }
    if (!displayNote || matched.defaultNotes.includes(displayNote)) {
      displayNote = matched.note;
    }
  }
  return {
    name: displayName || item.id,
    note: displayNote,
  };
};

const EXT_ID_RE = /^[a-p]{32}$/;

const humanizeSlug = (rawSlug) => {
  if (!rawSlug) return '';
  let text = rawSlug;
  try {
    text = decodeURIComponent(rawSlug);
  } catch (_) {}
  return text.replace(/[-_]+/g, ' ').replace(/\s+/g, ' ').trim().slice(0, 80);
};

const parseExtensionInput = (raw) => {
  const s = String(raw || '').trim();
  if (!s || /[;\s\r\n\t]/.test(s)) return null;
  const lower = s.toLowerCase();
  if (EXT_ID_RE.test(lower)) {
    return { id: lower, inferredName: '' };
  }
  let candidate = s;
  if (lower.startsWith('chromewebstore.google.com/') || lower.startsWith('chrome.google.com/')) {
    candidate = 'https://' + s;
  } else if (s.startsWith('/detail/') || s.startsWith('/webstore/detail/')) {
    candidate = 'https://chromewebstore.google.com/'.slice(0, -1) + s;
  }
  try {
    const u = new URL(candidate);
    if (u.protocol !== 'https:' && u.protocol !== 'http:') return null;
    const host = u.hostname.toLowerCase();
    if (host !== 'chromewebstore.google.com' && host !== 'chrome.google.com') return null;
    const parts = u.pathname.replace(/^\/+|\/+$/g, '').split('/').filter(Boolean);
    const detailIdx = parts.findIndex((p) => p.toLowerCase() === 'detail');
    if (detailIdx < 0 || detailIdx + 1 >= parts.length) return null;
    if (host === 'chrome.google.com' && (detailIdx === 0 || parts[detailIdx - 1].toLowerCase() !== 'webstore')) {
      return null;
    }
    const after = parts.slice(detailIdx + 1);
    const first = after[0].toLowerCase();
    if (EXT_ID_RE.test(first)) {
      return { id: first, inferredName: '' };
    }
    if (after.length >= 2) {
      const second = after[1].toLowerCase();
      if (EXT_ID_RE.test(second)) {
        return { id: second, inferredName: humanizeSlug(after[0]) };
      }
    }
  } catch (_) {}
  return null;
};

const defaultChromeExtensionsList = () => [
  {
    id: ADGUARD_EXTENSION_ID,
    name: 'AdGuard 广告拦截器',
    note: '自动启用基础与中文广告过滤规则',
    enabled: true,
    builtin: true,
  },
];

const normalizeImmersiveMethod = (v) =>
  v === 'fullscreen' ? 'fullscreen' : (v === 'kiosk' ? 'kiosk' : (v === 'crop' ? 'crop' : 'app'));

const normalizeNewTabMediaPolicy = (v) => (v === 'autoplay' ? 'autoplay' : 'pause');
const normalizeScrollbarStyle = (v) => (v === 'classic' ? 'classic' : 'overlay');

const DEFAULT_FONT_FALLBACK = 'HarmonyOS Sans SC';
const DEFAULT_FONT_LATIN_FALLBACK = '';
const DEFAULT_FONT_MONO_FALLBACK = '';
const BASELINE_FONT_FALLBACKS = ['HarmonyOS Sans SC', 'MiSans', 'Noto Sans CJK SC'];
const BASELINE_FONT_LATIN_FALLBACKS = ['Inter', 'Liberation Sans'];
const BASELINE_FONT_MONO_FALLBACKS = ['JetBrains Mono', 'Liberation Mono', 'Noto Sans Mono CJK SC'];
const MAX_FONT_FILE_BYTES = 128 * 1024 * 1024;
const ALLOWED_FONT_EXT_RE = /\.(ttf|otf|ttc|otc)$/i;

const normalizeFontFallback = (v) => {
  const s = String(v || '').trim();
  return s || DEFAULT_FONT_FALLBACK;
};

const normalizeFontLatinFallback = (v) => String(v || '').trim();
const normalizeFontMonoFallback = (v) => String(v || '').trim();

const fontFamilyKey = (value, kind) => {
  const key = String(value || '').trim().toLowerCase();
  if (kind === 'latin' && key === 'inter variable') return 'inter';
  if (kind === 'mono' && key === 'jetbrainsmono') return 'jetbrains mono';
  return key;
};

// Keep a local edit only while the selected family still exists after a file change.
export function reconcileFontDraft(current, previous, saved, inventory) {
  const next = { ...current };
  const specs = [
    { kind: 'cjk', key: 'fontFallback', invKey: 'availableFallbacks', normalize: normalizeFontFallback },
    { kind: 'latin', key: 'fontLatinFallback', invKey: 'availableLatinFallbacks', normalize: normalizeFontLatinFallback },
    { kind: 'mono', key: 'fontMonoFallback', invKey: 'availableMonoFallbacks', normalize: normalizeFontMonoFallback },
  ];
  for (const { kind, key, invKey, normalize } of specs) {
    if (!Object.prototype.hasOwnProperty.call(saved, key)) continue;
    const available = inventory?.[invKey];
    const family = fontFamilyKey(current[key], kind);
    const removed = family && Array.isArray(available) &&
      !available.some((item) => fontFamilyKey(item, kind) === family);
    if (current[key] === previous[key] || removed) {
      next[key] = normalize(saved[key]);
    }
  }
  return next;
}

const formatFontSizeMB = (bytes) => {
  const n = Number(bytes) || 0;
  const mb = n / (1024 * 1024);
  if (mb >= 0.1) return `${mb.toFixed(1)} MB`;
  return `${Math.max(1, Math.round(n / 1024))} KB`;
};

const defaultFontInventory = () => ({
  builtinReadyCount: 1,
  builtinTotalCount: 6,
  customFileCount: 0,
  availableFallbacks: [...BASELINE_FONT_FALLBACKS],
  availableLatinFallbacks: [...BASELINE_FONT_LATIN_FALLBACKS],
  availableMonoFallbacks: [...BASELINE_FONT_MONO_FALLBACKS],
  customFiles: [],
  builtin: [
    { id: 'harmonyos-sans-sc', name: 'HarmonyOS Sans SC', glyph: '字', role: 'cjk_sans', license: 'free_commercial', defaultFallback: true, installed: false },
    { id: 'misans', name: 'MiSans', glyph: '米', role: 'cjk_sans', license: 'free_commercial', installed: false },
    { id: 'noto-serif-cjk-sc', name: 'Noto Serif CJK SC', glyph: '宋', role: 'cjk_serif', license: 'sil_ofl', installed: false },
    { id: 'inter', name: 'Inter', glyph: 'Aa', role: 'latin_sans', license: 'sil_ofl', installed: false },
    { id: 'jetbrains-mono', name: 'JetBrains Mono', glyph: '{}', role: 'latin_mono', license: 'sil_ofl', installed: false },
    { id: 'system-base', name: 'Noto Sans CJK SC / Liberation / Emoji', glyph: '基', role: 'image_base', license: 'preinstalled', alwaysInstalled: true, installed: true },
  ],
  proprietaryRefs: [
    {
      id: 'pingfang-sc',
      name: '苹果苹方 · PingFang SC',
      nameZhTw: '蘋果蘋方 · PingFang SC',
      nameEn: 'Apple PingFang · PingFang SC',
      suggestedFiles: 'PingFang.ttc / PingFangSC-*.otf',
      sourceHint: 'macOS 字体册 / 终端定位',
      sourceHintZhTw: 'macOS 字體簿 / 終端機定位',
      sourceHintEn: 'macOS Font Book / Terminal locate',
      sourceLinks: [
        {
          label: 'macOS 终端定位 PingFang.ttc',
          labelZhTw: 'macOS 終端機定位 PingFang.ttc',
          labelEn: 'macOS Terminal: reveal PingFang.ttc',
          kind: 'cmd',
          target: 'open -R "$(find /System/Library/AssetsV2 /System/Library/Fonts -name PingFang.ttc 2>/dev/null | head -n 1)"',
          os: 'macos',
        },
      ],
      uploaded: false,
    },
    {
      id: 'hiragino-sans-gb',
      name: '冬青黑体 · Hiragino Sans GB',
      nameZhTw: '冬青黑體 · Hiragino Sans GB',
      nameEn: 'Hiragino Sans GB',
      suggestedFiles: 'Hiragino Sans GB.ttc',
      sourceHint: 'macOS /System/Library/Fonts/',
      sourceHintZhTw: 'macOS /System/Library/Fonts/',
      sourceHintEn: 'macOS /System/Library/Fonts/',
      sourceLinks: [
        { label: 'macOS /System/Library/Fonts/', kind: 'path', target: '/System/Library/Fonts/', os: 'macos' },
      ],
      uploaded: false,
    },
    {
      id: 'sf-pro',
      name: '苹果西文 · SF Pro',
      nameZhTw: '蘋果西文 · SF Pro',
      nameEn: 'Apple Western · SF Pro',
      suggestedFiles: 'SF-Pro.ttf / SF-Pro-Text-*.otf',
      sourceHint: 'Apple Developer Fonts',
      sourceHintZhTw: 'Apple Developer Fonts',
      sourceHintEn: 'Apple Developer Fonts',
      sourceLinks: [
        { label: 'Apple Developer Fonts', kind: 'url', target: ['https:', '', 'developer.apple.com', 'fonts', ''].join('/') },
      ],
      uploaded: false,
    },
    {
      id: 'sf-mono',
      name: '苹果等宽 · SF Mono / Menlo',
      nameZhTw: '蘋果等寬 · SF Mono / Menlo',
      nameEn: 'Apple Monospace · SF Mono / Menlo',
      suggestedFiles: 'SF-Mono-*.otf / SFNSMono.ttf / Menlo.ttc',
      sourceHint: 'Apple Developer Fonts / macOS 系统字体',
      sourceHintZhTw: 'Apple Developer Fonts / macOS 系統字體',
      sourceHintEn: 'Apple Developer Fonts / macOS System Fonts',
      sourceLinks: [
        { label: 'Apple Developer Fonts', kind: 'url', target: ['https:', '', 'developer.apple.com', 'fonts', ''].join('/') },
        { label: 'macOS /System/Library/Fonts/', kind: 'path', target: '/System/Library/Fonts/', os: 'macos' },
      ],
      uploaded: false,
    },
    {
      id: 'microsoft-yahei',
      name: '微软雅黑 · Microsoft YaHei',
      nameZhTw: '微軟雅黑 · Microsoft YaHei',
      nameEn: 'Microsoft YaHei',
      suggestedFiles: 'msyh.ttc / msyhbd.ttc / msyhl.ttc',
      sourceHint: 'Windows C:\\Windows\\Fonts\\',
      sourceHintZhTw: 'Windows C:\\Windows\\Fonts\\',
      sourceHintEn: 'Windows C:\\Windows\\Fonts\\',
      sourceLinks: [
        { label: 'Windows C:\\Windows\\Fonts\\', kind: 'path', target: 'C:\\Windows\\Fonts\\', os: 'windows' },
      ],
      uploaded: false,
    },
    {
      id: 'simsun-simhei',
      name: '中易宋体 / 黑体 · SimSun / SimHei',
      nameZhTw: '中易宋體 / 黑體 · SimSun / SimHei',
      nameEn: 'SimSun / SimHei',
      suggestedFiles: 'simsun.ttc / simhei.ttf',
      sourceHint: 'Windows C:\\Windows\\Fonts\\',
      sourceHintZhTw: 'Windows C:\\Windows\\Fonts\\',
      sourceHintEn: 'Windows C:\\Windows\\Fonts\\',
      sourceLinks: [
        { label: 'Windows C:\\Windows\\Fonts\\', kind: 'path', target: 'C:\\Windows\\Fonts\\', os: 'windows' },
      ],
      uploaded: false,
    },
    {
      id: 'songti-kaiti',
      name: '华文宋体 / 楷体 · Songti SC / KaiTi',
      nameZhTw: '華文宋體 / 楷體 · Songti SC / KaiTi',
      nameEn: 'Songti SC / KaiTi',
      suggestedFiles: 'Songti.ttc / Kaiti.ttc / simkai.ttf',
      sourceHint: 'macOS / Windows 系统字体',
      sourceHintZhTw: 'macOS / Windows 系統字體',
      sourceHintEn: 'macOS / Windows System Fonts',
      sourceLinks: [
        { label: 'macOS /System/Library/Fonts/Supplemental/', kind: 'path', target: '/System/Library/Fonts/Supplemental/', os: 'macos' },
        {
          label: 'macOS 终端定位 Kaiti.ttc',
          labelZhTw: 'macOS 終端機定位 Kaiti.ttc',
          labelEn: 'macOS Terminal: reveal Kaiti.ttc',
          kind: 'cmd',
          target: 'open -R "$(find /System/Library/AssetsV2 /System/Library/Fonts -name Kaiti.ttc 2>/dev/null | head -n 1)"',
          os: 'macos',
        },
        { label: 'Windows C:\\Windows\\Fonts\\', kind: 'path', target: 'C:\\Windows\\Fonts\\', os: 'windows' },
      ],
      uploaded: false,
    },
    {
      id: 'segoe-arial',
      name: 'Windows 常用西文 · Segoe UI / Arial',
      nameZhTw: 'Windows 常用西文 · Segoe UI / Arial',
      nameEn: 'Windows Western · Segoe UI / Arial',
      suggestedFiles: 'segoeui.ttf / arial.ttf',
      sourceHint: 'Windows C:\\Windows\\Fonts\\',
      sourceHintZhTw: 'Windows C:\\Windows\\Fonts\\',
      sourceHintEn: 'Windows C:\\Windows\\Fonts\\',
      sourceLinks: [
        { label: 'Windows C:\\Windows\\Fonts\\', kind: 'path', target: 'C:\\Windows\\Fonts\\', os: 'windows' },
      ],
      uploaded: false,
    },
  ],
});

export const SETTINGS_SUBTAB_STORAGE_KEY = 'ange_chrome_admin_settings_subtab';

const clampUIRadius = (v) => {
  const n = Number(v);
  if (!Number.isFinite(n)) return DEFAULT_UI_RADIUS;
  return Math.max(MIN_UI_RADIUS, Math.min(MAX_UI_RADIUS, Math.round(n)));
};

export function renderSettingsView(container, ctx) {
  const {
    api,
    icons,
    showToast,
    copyToClipboard,
    confirmModal,
    createPasswordInput,
    launchCloudBrowser,
    navigateTo,
    syncRouteParam,
    setTopbar,
    applyGlobalRadius,
    commitGlobalUIPrefs,
    restoreSavedGlobalUIPrefs,
    setViewLangHandler,
    routeParam,
    bootstrap,
  } = ctx;

  let disposed = false;
  const validSubTabs = ['basic', 'extensions', 'fonts', 'stream', 'security'];
  const readStoredSubTab = () => {
    if (typeof sessionStorage === 'undefined') return '';
    try {
      const saved = (sessionStorage.getItem(SETTINGS_SUBTAB_STORAGE_KEY) || '').trim();
      return validSubTabs.includes(saved) ? saved : '';
    } catch (_) {
      return '';
    }
  };
  let activeSubTab = validSubTabs.includes(routeParam)
    ? routeParam
    : (readStoredSubTab() || 'basic');
  let loadedSnapshot = null;
  let saving = false;
  let isDirty = false;
  let lastStreamRevision = 0;

  let uiLang = normalizeLangMode((bootstrap && bootstrap.uiLang) || getLangMode());
  let uiRadius = bootstrap && bootstrap.uiRadius !== undefined && bootstrap.uiRadius !== null
    ? clampUIRadius(bootstrap.uiRadius)
    : DEFAULT_UI_RADIUS;

  let defaultUiMode = 'immersive';
  let immersiveMethod = 'app';
  let newTabMediaPolicy = 'pause';
  let scrollbarStyle = 'overlay';
  let fontFallback = DEFAULT_FONT_FALLBACK;
  let fontLatinFallback = DEFAULT_FONT_LATIN_FALLBACK;
  let fontMonoFallback = DEFAULT_FONT_MONO_FALLBACK;
  let fontInventory = defaultFontInventory();
  let fontUploading = false;
  let fontChecking = false;
  let fontDeleting = false;
  const fontMutationPending = () => fontDeleting || fontUploading;
  const fontActionsDisabled = () => !loadedSnapshot || saving || fontChecking || fontMutationPending();
  let allowPrivateUrls = true;
  let allowNotifications = false;
  let singleTabMode = false;
  let standaloneLoginEnabled = false;
  let showSelkiesSidebar = false;
  let mobileAutoAdapt = true;

  let streamUsePaintOver = true;
  let streamVideoFullcolor = false;
  let streamNativeHidpi = true;
  let streamCpuThreading = true;

  let chromeSync = {
    allowSignin: true,
    syncEnabled: true,
    syncExtensions: false,
    syncBookmarks: false,
    syncPasswords: true,
    syncHistory: false,
    syncTabs: false,
    syncAutofill: true,
    syncPreferences: false,
  };

  let chromeExtensions = defaultChromeExtensionsList();

  container.innerHTML = `
    <div class="subtabs" role="tablist" id="st-subtabs">
      <button type="button" class="subtab-btn is-active" data-stab="basic" role="tab" aria-selected="true"></button>
      <button type="button" class="subtab-btn" data-stab="extensions" role="tab" aria-selected="false"></button>
      <button type="button" class="subtab-btn" data-stab="fonts" role="tab" aria-selected="false"></button>
      <button type="button" class="subtab-btn" data-stab="stream" role="tab" aria-selected="false"></button>
      <button type="button" class="subtab-btn" data-stab="security" role="tab" aria-selected="false"></button>
    </div>

    <!-- Tab 1: General & Browser -->
    <div class="settings-panel" data-spanel="basic">
      <section class="card" id="st-appearance-card" style="overflow:hidden;">
        <div class="card-head">
          <h2 class="card-title" data-i18n="st.appearanceCardTitle"></h2>
        </div>
        <div class="setting-list">
          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.uiLangName"></div>
              <div class="setting-desc" data-i18n="st.uiLangDesc"></div>
            </div>
            <div class="setting-ctrl">
              <div class="seg-group" id="st-ui-lang-seg" role="radiogroup" data-i18n-aria="st.uiLangName">
                <button type="button" class="seg-btn" data-uilang="auto" data-i18n="st.langAuto"></button>
                <button type="button" class="seg-btn" data-uilang="zh-CN" data-i18n="st.langZhCN"></button>
                <button type="button" class="seg-btn" data-uilang="zh-TW" data-i18n="st.langZhTW"></button>
                <button type="button" class="seg-btn" data-uilang="en" data-i18n="st.langEn"></button>
              </div>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.uiRadiusName"></div>
              <div class="setting-desc" data-i18n="st.uiRadiusDesc"></div>
            </div>
            <div class="setting-ctrl">
              <div class="radius-ctrl-stack">
                <div class="radius-slider-row">
                  <input
                    type="range"
                    class="radius-slider"
                    id="st-ui-radius-slider"
                    min="0"
                    max="28"
                    step="2"
                    value="16"
                    data-i18n-aria="st.uiRadiusName"
                  />
                  <span class="radius-readout mono" id="st-ui-radius-val">16px</span>
                </div>
                <div class="radius-presets" id="st-ui-radius-presets">
                  ${RADIUS_PRESETS.map((r) => `<button type="button" class="radius-chip mono" data-radius="${r}">${r}px</button>`).join('')}
                </div>
              </div>
            </div>
          </div>
        </div>
      </section>

      <section class="card" style="overflow:hidden;">
        <div class="card-head">
          <h2 class="card-title" data-i18n="st.poolCardTitle"></h2>
        </div>
        <div class="setting-list">
          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.maxBrowsersName"></div>
              <div class="setting-desc" data-i18n="st.maxBrowsersDesc"></div>
            </div>
            <div class="setting-ctrl">
              <input type="number" class="input num-sm mono" id="st-max-active" min="1" max="16" value="2" />
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.idleSleepName"></div>
              <div class="setting-desc" data-i18n="st.idleSleepDesc"></div>
            </div>
            <div class="setting-ctrl">
              <input type="number" class="input num-sm mono" id="st-idle-min" min="0" max="1440" value="15" />
              <span style="font-size:12.5px;color:var(--ink-secondary);" data-i18n="st.unitMin"></span>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.keepMaxName"></div>
              <div class="setting-desc" data-i18n="st.keepMaxDesc"></div>
            </div>
            <div class="setting-ctrl">
              <input type="number" class="input num-sm mono" id="st-keep-max" min="1" max="1440" value="360" />
              <span style="font-size:12.5px;color:var(--ink-secondary);" data-i18n="st.unitMin"></span>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.graceName"></div>
              <div class="setting-desc" data-i18n="st.graceDesc"></div>
            </div>
            <div class="setting-ctrl">
              <input type="number" class="input num-sm mono" id="st-grace-sec" min="0" max="3600" value="120" />
              <span style="font-size:12.5px;color:var(--ink-secondary);" data-i18n="st.unitSec"></span>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.defaultUiName"></div>
              <div class="setting-desc" data-i18n="st.defaultUiDesc"></div>
            </div>
            <div class="setting-ctrl">
              <div class="seg-group" id="st-ui-mode-seg" role="radiogroup" data-i18n-aria="st.defaultUiName">
                <button type="button" class="seg-btn is-active" data-uimode="immersive" data-i18n="mode.immersiveSlash"></button>
                <button type="button" class="seg-btn" data-uimode="standard" data-i18n="mode.standard"></button>
              </div>
            </div>
          </div>
        </div>
      </section>

      <section class="card" id="st-immersive-card" style="overflow:hidden;">
        <div class="card-head">
          <h2 class="card-title" data-i18n="st.hidebarCardTitle"></h2>
        </div>
        <div class="card-pad" style="display:flex;flex-direction:column;gap:10px;">
          <div class="choice-grid-2" id="st-immersive-method-group" role="radiogroup" data-i18n-aria="st.hidebarCardTitle">
            <button type="button" class="choice-card is-active" data-method="app" role="radio" aria-checked="true">
              <div>
                <div class="choice-card-title" data-i18n="method.appTitle"></div>
                <div class="choice-card-desc" data-i18n="method.appDesc"></div>
              </div>
              <span class="choice-radio" aria-hidden="true"></span>
            </button>
            <button type="button" class="choice-card" data-method="crop" role="radio" aria-checked="false">
              <div>
                <div class="choice-card-title" data-i18n="method.cropTitle"></div>
                <div class="choice-card-desc" data-i18n="method.cropDesc"></div>
              </div>
              <span class="choice-radio" aria-hidden="true"></span>
            </button>
            <button type="button" class="choice-card" data-method="fullscreen" role="radio" aria-checked="false">
              <div>
                <div class="choice-card-title" data-i18n="method.fullscreenTitle"></div>
                <div class="choice-card-desc" data-i18n="method.fullscreenDesc"></div>
              </div>
              <span class="choice-radio" aria-hidden="true"></span>
            </button>
            <button type="button" class="choice-card" data-method="kiosk" role="radio" aria-checked="false">
              <div>
                <div class="choice-card-title" data-i18n="method.kioskTitle"></div>
                <div class="choice-card-desc" data-i18n="method.kioskDesc"></div>
              </div>
              <span class="choice-radio" aria-hidden="true"></span>
            </button>
          </div>
          <p class="field-hint" style="margin:0;" data-i18n="method.switchHint"></p>
        </div>
      </section>

      <section class="card" style="overflow:hidden;">
        <div class="card-head">
          <h2 class="card-title" data-i18n="media.cardTitle"></h2>
        </div>
        <div class="card-pad" style="border-bottom:1px solid var(--border);">
          <div class="choice-grid-2" id="st-new-tab-media-group" role="radiogroup" data-i18n-aria="media.cardTitle">
            <button type="button" class="choice-card is-active" data-media-policy="pause" role="radio" aria-checked="true">
              <div>
                <div class="choice-card-title" data-i18n="media.pauseTitle"></div>
                <div class="choice-card-desc" data-i18n="media.pauseDesc"></div>
              </div>
              <span class="choice-radio" aria-hidden="true"></span>
            </button>
            <button type="button" class="choice-card" data-media-policy="autoplay" role="radio" aria-checked="false">
              <div>
                <div class="choice-card-title" data-i18n="media.autoplayTitle"></div>
                <div class="choice-card-desc" data-i18n="media.autoplayDesc"></div>
              </div>
              <span class="choice-radio" aria-hidden="true"></span>
            </button>
          </div>
        </div>
        <div class="setting-list">
          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.showSidebarName"></div>
              <div class="setting-desc" data-i18n="st.showSidebarDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-show-sidebar" role="switch" aria-checked="false"></button>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.mobileAdaptName"></div>
              <div class="setting-desc" data-i18n="st.mobileAdaptDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-mobile-adapt" role="switch" aria-checked="true"></button>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.allowPrivateName"></div>
              <div class="setting-desc" data-i18n="st.allowPrivateDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-allow-private" role="switch" aria-checked="true"></button>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.allowNotificationsName"></div>
              <div class="setting-desc" data-i18n="st.allowNotificationsDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-allow-notifications" role="switch" aria-checked="false"></button>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.singleTabModeName"></div>
              <div class="setting-desc" data-i18n="st.singleTabModeDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-single-tab-mode" role="switch" aria-checked="false"></button>
            </div>
          </div>
        </div>
      </section>
    </div>

    <!-- Tab 2: Common Extensions -->
    <div class="settings-panel" data-spanel="extensions" hidden>
      <section class="card" style="overflow:hidden;">
        <div class="card-head">
          <h2 class="card-title" data-i18n="st.extAddCardTitle"></h2>
          <a class="btn btn-sm" href="https://chromewebstore.google.com/" target="_blank" rel="noopener noreferrer">
            <span data-i18n="st.chromeWebStore"></span>
            ${icons.external}
          </a>
        </div>
        <div class="ext-add-body">
          <div class="ext-add-row">
            <input
              type="text"
              class="input mono ext-add-id"
              id="st-ext-input"
              data-i18n-placeholder="st.extInputPlaceholder"
              autocomplete="off"
              spellcheck="false"
            />
            <input
              type="text"
              class="input ext-add-name"
              id="st-ext-name"
              maxlength="80"
              data-i18n-placeholder="st.extNotePlaceholder"
              autocomplete="off"
            />
            <button type="button" class="btn btn-primary" id="st-ext-add" data-i18n="st.extAddBtn"></button>
          </div>
          <p class="field-hint" style="margin:0;" data-i18n="st.extPasteHint"></p>
        </div>
        <div class="ext-preset-bar" id="st-ext-presets"></div>
      </section>

      <section class="card" style="overflow:hidden;">
        <div class="card-head">
          <div style="display:flex;align-items:center;gap:8px;">
            <h2 class="card-title" data-i18n="st.extInstalledTitle"></h2>
            <span class="badge" id="st-ext-count"></span>
          </div>
          <button type="button" class="btn btn-sm" id="st-open-chrome-extensions">
            <span class="mono">chrome://extensions</span>
            ${icons.external}
          </button>
        </div>
        <div class="ext-list" id="st-ext-list"></div>
        <div class="ext-foot-note" data-i18n="st.extFootNote"></div>
      </section>
    </div>

    <!-- Tab 2b: Fonts & Default Scrollbar -->
    <div class="settings-panel" data-spanel="fonts" hidden>
      <section class="card" id="st-font-match-card" style="overflow:hidden;">
        <div class="card-head">
          <h2 class="card-title" data-i18n="st.fontMatchCardTitle"></h2>
        </div>
        <div class="setting-list">
          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.fontFallbackName"></div>
              <div class="setting-desc" data-i18n="st.fontFallbackDesc"></div>
            </div>
            <div class="setting-ctrl">
              <div class="font-select-wrap">
                <select class="select" id="st-font-fallback" data-i18n-aria="st.fontFallbackName"></select>
              </div>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.fontLatinFallbackName"></div>
              <div class="setting-desc" data-i18n="st.fontLatinFallbackDesc"></div>
            </div>
            <div class="setting-ctrl">
              <div class="font-select-wrap">
                <select class="select" id="st-font-latin-fallback" data-i18n-aria="st.fontLatinFallbackName"></select>
              </div>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.fontMonoFallbackName"></div>
              <div class="setting-desc" data-i18n="st.fontMonoFallbackDesc"></div>
            </div>
            <div class="setting-ctrl">
              <div class="font-select-wrap">
                <select class="select" id="st-font-mono-fallback" data-i18n-aria="st.fontMonoFallbackName"></select>
              </div>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.scrollbarStyleName"></div>
              <div class="setting-desc" data-i18n="st.scrollbarStyleDesc"></div>
            </div>
            <div class="setting-ctrl">
              <div class="seg-group" id="st-scrollbar-style-seg" role="radiogroup" data-i18n-aria="st.scrollbarStyleName">
                <button type="button" class="seg-btn is-active" data-scrollbar="overlay" data-i18n="st.scrollbarOverlay"></button>
                <button type="button" class="seg-btn" data-scrollbar="classic" data-i18n="st.scrollbarClassic"></button>
              </div>
            </div>
          </div>
        </div>
      </section>

      <section class="card" id="st-font-builtin-card" style="overflow:hidden;">
        <div class="card-head">
          <div style="display:flex;align-items:center;gap:8px;">
            <h2 class="card-title" data-i18n="st.fontBuiltinCardTitle"></h2>
            <span class="badge ok tabular-nums" id="st-font-builtin-badge"></span>
          </div>
          <button type="button" class="btn btn-sm" id="st-font-check-btn">
            ${icons.refresh}
            <span data-i18n="st.fontBuiltinCheckBtn"></span>
          </button>
        </div>
        <div class="font-builtin-list" id="st-font-builtin-list"></div>
        <div class="ext-foot-note" data-i18n="st.fontBuiltinFootNote"></div>
      </section>

      <section class="card" id="st-font-custom-card" style="overflow:hidden;">
        <div class="card-head">
          <div style="display:flex;align-items:center;gap:8px;">
            <h2 class="card-title" data-i18n="st.fontCustomCardTitle"></h2>
            <span class="badge accent tabular-nums" id="st-font-custom-badge"></span>
          </div>
          <button type="button" class="btn btn-sm" id="st-font-upload-btn">
            ${icons.upload}
            <span id="st-font-upload-btn-txt" data-i18n="st.fontUploadBtn"></span>
          </button>
        </div>
        <input type="file" id="st-font-file-input" accept=".ttf,.otf,.ttc,.otc" multiple hidden />
        <div class="font-custom-body">
          <p class="font-custom-intro" data-i18n="st.fontCustomIntro"></p>
          <button type="button" class="font-dropzone" id="st-font-dropzone">
            ${icons.upload}
            <span id="st-font-dropzone-txt" data-i18n="st.fontDropzoneText"></span>
          </button>
          <div class="font-ref-wrap">
            <div class="table-wrap">
              <table class="font-ref-table">
                <thead>
                  <tr>
                    <th data-i18n="st.fontColName"></th>
                    <th data-i18n="st.fontColFiles"></th>
                    <th data-i18n="st.fontColSource"></th>
                    <th style="text-align:right;" data-i18n="st.fontColStatus"></th>
                  </tr>
                </thead>
                <tbody id="st-font-ref-tbody"></tbody>
              </table>
            </div>
          </div>
          <div class="font-custom-list" id="st-font-custom-list" hidden></div>
        </div>
      </section>
    </div>

    <!-- Tab 3: Quality & Stream -->
    <div class="settings-panel" data-spanel="stream" hidden>
      <section class="card" style="overflow:hidden;">
        <div class="card-head">
          <div style="display:flex;align-items:center;gap:8px;">
            <h2 class="card-title" data-i18n="st.streamCardTitle"></h2>
            <span class="badge accent" id="st-stream-preset-badge"></span>
          </div>
          <span style="font-size:12px;color:var(--ink-muted);" data-i18n="st.streamHotHint"></span>
        </div>

        <div class="card-pad" style="border-bottom:1px solid var(--border);">
          <div class="preset-grid" id="st-stream-presets" role="group" data-i18n-aria="st.presetAria">
            <button type="button" class="preset-btn" data-preset="low">
              <span class="preset-btn-title" data-i18n="st.presetLowTitle"></span>
              <span class="preset-btn-sub mono">24 FPS · CRF 28 · 8 Mbps</span>
            </button>
            <button type="button" class="preset-btn is-active" data-preset="medium">
              <span class="preset-btn-title" data-i18n="st.presetMedTitle"></span>
              <span class="preset-btn-sub mono">30 FPS · CRF 22 · 15 Mbps</span>
            </button>
            <button type="button" class="preset-btn" data-preset="high">
              <span class="preset-btn-title" data-i18n="st.presetHighTitle"></span>
              <span class="preset-btn-sub mono" data-i18n="st.presetHighSub"></span>
            </button>
          </div>
        </div>

        <div class="setting-list">
          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.fpsName"></div>
              <div class="setting-desc" data-i18n="st.fpsDesc"></div>
            </div>
            <div class="setting-ctrl">
              <input type="number" class="input num-sm mono" id="st-stream-fps" min="8" max="60" value="30" />
              <span class="mono" style="font-size:12px;color:var(--ink-secondary);">FPS</span>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.crfName"></div>
              <div class="setting-desc" data-i18n="st.crfDesc"></div>
            </div>
            <div class="setting-ctrl">
              <input type="number" class="input num-sm mono" id="st-stream-crf" min="5" max="50" value="22" />
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.maxBitrateName"></div>
              <div class="setting-desc" data-i18n="st.maxBitrateDesc"></div>
            </div>
            <div class="setting-ctrl">
              <input type="number" class="input num-sm mono" id="st-stream-bitrate" min="1" max="100" value="15" />
              <span class="mono" style="font-size:12px;color:var(--ink-secondary);">Mbps</span>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.audioBitrateName"></div>
              <div class="setting-desc" data-i18n="st.audioBitrateDesc"></div>
            </div>
            <div class="setting-ctrl">
              <input type="number" class="input num-sm mono" id="st-stream-audio" min="32" max="320" value="128" />
              <span class="mono" style="font-size:12px;color:var(--ink-secondary);">kbps</span>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.paintOverName"></div>
              <div class="setting-desc" data-i18n="st.paintOverDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-stream-paintover" role="switch" aria-checked="true"></button>
            </div>
          </div>

          <div class="setting-row" id="st-stream-pocrf-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.paintCrfName"></div>
              <div class="setting-desc" data-i18n="st.paintCrfDesc"></div>
            </div>
            <div class="setting-ctrl">
              <input type="number" class="input num-sm mono" id="st-stream-po-crf" min="5" max="50" value="14" />
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.fullColorName"></div>
              <div class="setting-desc" data-i18n="st.fullColorDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-stream-fullcolor" role="switch" aria-checked="false"></button>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.hidpiName"></div>
              <div class="setting-desc" data-i18n="st.hidpiDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-stream-hidpi" role="switch" aria-checked="true"></button>
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.cpuThreadsName"></div>
              <div class="setting-desc" data-i18n="st.cpuThreadsDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-stream-cpu-thread" role="switch" aria-checked="true"></button>
            </div>
          </div>
        </div>
      </section>
    </div>

    <!-- Tab 4: Proxy & Security -->
    <div class="settings-panel" data-spanel="security" hidden>
      <section class="card" style="overflow:hidden;">
        <div class="card-head">
          <h2 class="card-title" data-i18n="st.secCardTitle"></h2>
        </div>
        <div class="setting-list">
          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.probeMaxName"></div>
              <div class="setting-desc" data-i18n="st.probeMaxDesc"></div>
            </div>
            <div class="setting-ctrl">
              <input type="number" class="input num-sm mono" id="st-probe-conc" min="1" max="32" value="2" />
            </div>
          </div>

          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.standaloneLoginName"></div>
              <div class="setting-desc" data-i18n="st.standaloneLoginDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-standalone-login" role="switch" aria-checked="false"></button>
            </div>
          </div>
        </div>
      </section>

      <section class="card" style="overflow:hidden;">
        <div class="card-head">
          <h2 class="card-title" data-i18n="st.googleCardTitle"></h2>
          <div style="display:flex;flex-wrap:wrap;align-items:center;gap:6px;">
            <button type="button" class="btn btn-sm" id="st-open-google-login">
              <span data-i18n="st.googleSigninBtn"></span>
              ${icons.external}
            </button>
            <button type="button" class="btn btn-sm" id="st-open-chrome-sync">
              <span data-i18n="st.googleSyncSetupBtn"></span>
              ${icons.external}
            </button>
            <button type="button" class="btn btn-sm" id="st-open-chrome-policy">
              <span class="mono">chrome://policy</span>
              ${icons.external}
            </button>
          </div>
        </div>

        <div class="setting-list" style="border-bottom:1px solid var(--border);">
          <div class="setting-row">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.allowSigninName"></div>
              <div class="setting-desc" data-i18n="st.allowSigninDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-sync-allow-signin" role="switch" aria-checked="true"></button>
            </div>
          </div>

          <div class="setting-row" id="st-sync-enabled-box">
            <div class="setting-info">
              <div class="setting-name" data-i18n="st.syncEnabledName"></div>
              <div class="setting-desc" data-i18n="st.syncEnabledDesc"></div>
            </div>
            <div class="setting-ctrl">
              <button type="button" class="switch" id="st-sync-enabled" role="switch" aria-checked="true"></button>
            </div>
          </div>
        </div>

        <div class="card-pad">
          <div class="stream-switch-grid" id="st-sync-items-grid">
            <div class="stream-switch-item" data-sync-item>
              <span style="font-size:13px;font-weight:500;" data-i18n="keys.syncExtFull"></span>
              <button type="button" class="switch" id="st-sync-extensions" role="switch" aria-checked="false"></button>
            </div>
            <div class="stream-switch-item" data-sync-item>
              <span style="font-size:13px;font-weight:500;" data-i18n="st.syncBookmarksFull"></span>
              <button type="button" class="switch" id="st-sync-bookmarks" role="switch" aria-checked="false"></button>
            </div>
            <div class="stream-switch-item" data-sync-item>
              <span style="font-size:13px;font-weight:500;" data-i18n="st.syncPasswordsFull"></span>
              <button type="button" class="switch" id="st-sync-passwords" role="switch" aria-checked="true"></button>
            </div>
            <div class="stream-switch-item" data-sync-item>
              <span style="font-size:13px;font-weight:500;" data-i18n="keys.syncHistoryFull"></span>
              <button type="button" class="switch" id="st-sync-history" role="switch" aria-checked="false"></button>
            </div>
            <div class="stream-switch-item" data-sync-item>
              <span style="font-size:13px;font-weight:500;" data-i18n="st.syncTabsFull"></span>
              <button type="button" class="switch" id="st-sync-tabs" role="switch" aria-checked="false"></button>
            </div>
            <div class="stream-switch-item" data-sync-item>
              <span style="font-size:13px;font-weight:500;" data-i18n="keys.syncAutofillFull"></span>
              <button type="button" class="switch" id="st-sync-autofill" role="switch" aria-checked="true"></button>
            </div>
            <div class="stream-switch-item" data-sync-item>
              <span style="font-size:13px;font-weight:500;" data-i18n="keys.syncPrefsFull"></span>
              <button type="button" class="switch" id="st-sync-preferences" role="switch" aria-checked="false"></button>
            </div>
          </div>
        </div>
      </section>

      <section class="card" style="overflow:hidden;">
        <div class="card-head">
          <h2 class="card-title" data-i18n="st.pwdCardTitle"></h2>
          <span style="font-size:12px;color:var(--ink-muted);" data-i18n="st.pwdRevokeHint"></span>
        </div>
        <form id="st-pwd-form" class="card-pad" style="display:flex;flex-direction:column;gap:12px;">
          <div class="split-grid-2">
            <div class="field" id="st-cur-pwd-slot">
              <label class="field-label" for="st-cur-pwd" data-i18n="st.curPwdLabel"></label>
            </div>
            <div class="field" id="st-new-pwd-slot">
              <label class="field-label" for="st-new-pwd" data-i18n="st.newPwdLabel"></label>
            </div>
          </div>
          <div style="display:flex;justify-content:flex-end;">
            <button type="submit" class="btn" data-i18n="st.changePwdBtn"></button>
          </div>
        </form>
      </section>

      <div class="mono" style="font-size:11.5px;color:var(--ink-muted);padding:2px 4px;" id="st-readonly-env"></div>
    </div>
  `;

  const curPwd = createPasswordInput({
    id: 'st-cur-pwd',
    placeholder: t('st.curPwdPlaceholder'),
    autocomplete: 'current-password',
  });
  const newPwd = createPasswordInput({
    id: 'st-new-pwd',
    placeholder: t('st.newPwdPlaceholder'),
    autocomplete: 'new-password',
  });
  container.querySelector('#st-cur-pwd-slot').appendChild(curPwd.wrap);
  container.querySelector('#st-new-pwd-slot').appendChild(newPwd.wrap);

  const uiLangBtns = Array.from(container.querySelectorAll('#st-ui-lang-seg .seg-btn'));
  const radiusSlider = container.querySelector('#st-ui-radius-slider');
  const radiusValEl = container.querySelector('#st-ui-radius-val');
  const radiusChipBtns = Array.from(container.querySelectorAll('#st-ui-radius-presets .radius-chip'));

  const maxActiveInput = container.querySelector('#st-max-active');
  const idleMinInput = container.querySelector('#st-idle-min');
  const keepMaxInput = container.querySelector('#st-keep-max');
  const graceSecInput = container.querySelector('#st-grace-sec');
  const probeConcInput = container.querySelector('#st-probe-conc');

  const uiModeBtns = Array.from(container.querySelectorAll('#st-ui-mode-seg .seg-btn'));
  const immersiveCard = container.querySelector('#st-immersive-card');
  const immersiveMethodBtns = Array.from(container.querySelectorAll('#st-immersive-method-group .choice-card'));
  const newTabMediaBtns = Array.from(container.querySelectorAll('#st-new-tab-media-group .choice-card'));

  const allowPrivSwitch = container.querySelector('#st-allow-private');
  const allowNotifSwitch = container.querySelector('#st-allow-notifications');
  const singleTabSwitch = container.querySelector('#st-single-tab-mode');
  const standaloneSwitch = container.querySelector('#st-standalone-login');
  const showSidebarSwitch = container.querySelector('#st-show-sidebar');
  const mobileAdaptSwitch = container.querySelector('#st-mobile-adapt');

  const extInput = container.querySelector('#st-ext-input');
  const extNameInput = container.querySelector('#st-ext-name');
  const extAddBtn = container.querySelector('#st-ext-add');
  const extPresetsBox = container.querySelector('#st-ext-presets');
  const extListBox = container.querySelector('#st-ext-list');
  const extCountBadge = container.querySelector('#st-ext-count');

  const streamFpsInput = container.querySelector('#st-stream-fps');
  const streamCrfInput = container.querySelector('#st-stream-crf');
  const streamBitrateInput = container.querySelector('#st-stream-bitrate');
  const streamAudioInput = container.querySelector('#st-stream-audio');
  const streamPoCrfInput = container.querySelector('#st-stream-po-crf');
  const streamPoCrfRow = container.querySelector('#st-stream-pocrf-row');
  const streamPaintOverSwitch = container.querySelector('#st-stream-paintover');
  const streamFullcolorSwitch = container.querySelector('#st-stream-fullcolor');
  const streamHidpiSwitch = container.querySelector('#st-stream-hidpi');
  const streamCpuThreadSwitch = container.querySelector('#st-stream-cpu-thread');
  const streamPresetBadge = container.querySelector('#st-stream-preset-badge');

  const syncAllowSigninSwitch = container.querySelector('#st-sync-allow-signin');
  const syncEnabledSwitch = container.querySelector('#st-sync-enabled');
  const syncEnabledBox = container.querySelector('#st-sync-enabled-box');
  const syncItemKeys = [
    ['syncExtensions', '#st-sync-extensions'],
    ['syncBookmarks', '#st-sync-bookmarks'],
    ['syncPasswords', '#st-sync-passwords'],
    ['syncHistory', '#st-sync-history'],
    ['syncTabs', '#st-sync-tabs'],
    ['syncAutofill', '#st-sync-autofill'],
    ['syncPreferences', '#st-sync-preferences'],
  ];

  const fontFallbackSelect = container.querySelector('#st-font-fallback');
  const fontLatinFallbackSelect = container.querySelector('#st-font-latin-fallback');
  const fontMonoFallbackSelect = container.querySelector('#st-font-mono-fallback');
  const scrollbarBtns = Array.from(container.querySelectorAll('#st-scrollbar-style-seg .seg-btn'));
  const fontBuiltinBadge = container.querySelector('#st-font-builtin-badge');
  const fontCheckBtn = container.querySelector('#st-font-check-btn');
  const fontBuiltinList = container.querySelector('#st-font-builtin-list');
  const fontCustomBadge = container.querySelector('#st-font-custom-badge');
  const fontUploadBtn = container.querySelector('#st-font-upload-btn');
  const fontUploadBtnTxt = container.querySelector('#st-font-upload-btn-txt');
  const fontFileInput = container.querySelector('#st-font-file-input');
  const fontDropzone = container.querySelector('#st-font-dropzone');
  const fontDropzoneTxt = container.querySelector('#st-font-dropzone-txt');
  const fontRefTbody = container.querySelector('#st-font-ref-tbody');
  const fontCustomList = container.querySelector('#st-font-custom-list');

  const readStreamForm = () => ({
    framerate: streamFpsInput.valueAsNumber,
    videoCrf: streamCrfInput.valueAsNumber,
    usePaintOver: streamUsePaintOver,
    paintOverCrf: streamPoCrfInput.valueAsNumber,
    videoFullcolor: streamVideoFullcolor,
    useCssScaling: !streamNativeHidpi,
    videoBitrateMbps: streamBitrateInput.valueAsNumber,
    cpuEncodeThreading: streamCpuThreading,
    audioBitrateKbps: streamAudioInput.valueAsNumber,
  });

  const detectStreamPreset = (cfg) => {
    for (const key of ['low', 'medium', 'high']) {
      const p = STREAM_PRESETS[key];
      if (
        cfg.framerate === p.framerate &&
        cfg.videoCrf === p.videoCrf &&
        cfg.usePaintOver === p.usePaintOver &&
        cfg.paintOverCrf === p.paintOverCrf &&
        cfg.videoFullcolor === p.videoFullcolor &&
        cfg.useCssScaling === p.useCssScaling &&
        cfg.videoBitrateMbps === p.videoBitrateMbps &&
        cfg.cpuEncodeThreading === p.cpuEncodeThreading &&
        cfg.audioBitrateKbps === p.audioBitrateKbps
      ) {
        return key;
      }
    }
    return 'custom';
  };

  const serializeCurrentDraft = () => JSON.stringify({
    uiLang,
    uiRadius,
    maxActiveBrowsers: maxActiveInput.value.trim(),
    idleTimeoutMin: idleMinInput.value.trim(),
    keepAliveMaxMin: keepMaxInput.value.trim(),
    disconnectGraceSec: graceSecInput.value.trim(),
    probeMaxConcurrency: probeConcInput.value.trim(),
    defaultUiMode,
    immersiveMethod,
    newTabMediaPolicy,
    scrollbarStyle,
    fontFallback,
    fontLatinFallback,
    fontMonoFallback,
    allowPrivateUrls,
    allowNotifications,
    singleTabMode,
    standaloneLoginEnabled,
    showSelkiesSidebar,
    mobileAutoAdapt,
    stream: readStreamForm(),
    chromeSync,
    chromeExtensions,
    pendingExtInput: extInput.value.trim(),
    pendingExtName: extNameInput.value.trim(),
  });

  let cleanSerialized = '';

  const recomputeDirty = () => {
    const nextDirty = Boolean(cleanSerialized && serializeCurrentDraft() !== cleanSerialized);
    if (nextDirty !== isDirty) {
      isDirty = nextDirty;
      syncTopbar();
    }
  };

  const paintAppearanceControls = () => {
    uiLangBtns.forEach((btn) => {
      const active = btn.dataset.uilang === uiLang;
      btn.classList.toggle('is-active', active);
      btn.setAttribute('aria-checked', String(active));
    });
    radiusSlider.value = String(uiRadius);
    radiusValEl.textContent = `${uiRadius}px`;
    radiusChipBtns.forEach((chip) => {
      const r = parseInt(chip.dataset.radius, 10);
      chip.classList.toggle('is-active', r === uiRadius);
    });
  };

  const paintReadonlyEnv = () => {
    const env = (loadedSnapshot && loadedSnapshot.readonlyEnv) || {};
    const el = container.querySelector('#st-readonly-env');
    if (!el || !loadedSnapshot) return;
    const policyTag = env.chromePolicyActive ? 'POLICY=active' : 'POLICY=unmounted';
    const poolTag = env.poolEnabled ? `POOL=${env.poolNetwork || 'ange-chrome-net'}` : `CONTAINER=${env.targetContainer || '-'}`;
    const publicUrlVal = typeof env.publicUrl === 'string' ? env.publicUrl.trim() : '';
    const publicUrlSuffix = publicUrlVal ? ` · PUBLIC_URL=${publicUrlVal}` : '';
    el.textContent =
      `${t('st.readonlyEnvPrefix')} · LISTEN=${env.listen || ':8080'} · DRIVER=${env.driver || 'selkies'} · ${poolTag} · DATA=${env.stateless ? 'stateless' : (env.dataDir || '/data')} · ${policyTag}${publicUrlSuffix}`;
  };

  const syncTopbar = () => {
    container.querySelectorAll('[data-spanel]').forEach((panel) => {
      panel.inert = !loadedSnapshot || saving;
    });
    setTopbar({
      title: t('nav.settings'),
      meta: (slot) => {
        const overrideBtn = document.createElement('button');
        overrideBtn.type = 'button';
        overrideBtn.className = 'topbar-link';
        overrideBtn.textContent = t('st.perAppOverrideBtn');
        overrideBtn.onclick = () => navigateTo('keys');
        slot.appendChild(overrideBtn);

        if (isDirty) {
          const dirtyPill = document.createElement('span');
          dirtyPill.className = 'badge warn';
          dirtyPill.id = 'st-dirty-badge';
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
          id: 'st-reset-btn',
          label: t('common.reset'),
          disabled: saving || fontMutationPending() || !isDirty,
          onClick: () => {
            if (!loadedSnapshot) return;
            extInput.value = '';
            extNameInput.value = '';
            applySettingsSnapshot(loadedSnapshot, { restorePreview: true });
            showToast(t('st.resetOkToast'), 'ok');
          },
        },
        {
          id: 'st-save-btn',
          label: saving ? t('st.savingBtn') : t('st.saveBtn'),
          icon: icons.save,
          primary: true,
          disabled: !loadedSnapshot || saving || fontMutationPending(),
          onClick: () => handleSaveSettings(),
        },
      ],
    });
  };

  // Sub-tab switching (zero state loss + URL hash & sessionStorage persistence)
  const applyActiveSubTab = (tab, { syncUrl = true } = {}) => {
    const nextTab = validSubTabs.includes(tab) ? tab : 'basic';
    activeSubTab = nextTab;
    container.querySelectorAll('.subtab-btn').forEach((b) => {
      const active = b.dataset.stab === activeSubTab;
      b.classList.toggle('is-active', active);
      b.setAttribute('aria-selected', String(active));
    });
    container.querySelectorAll('[data-spanel]').forEach((panel) => {
      panel.hidden = panel.dataset.spanel !== activeSubTab;
    });
    if (typeof sessionStorage !== 'undefined') {
      try {
        sessionStorage.setItem(SETTINGS_SUBTAB_STORAGE_KEY, activeSubTab);
      } catch (_) {}
    }
    if (syncUrl) {
      if (typeof syncRouteParam === 'function') {
        syncRouteParam(activeSubTab);
      } else if (typeof history !== 'undefined' && typeof history.replaceState === 'function') {
        const nextHash = `#/settings?${activeSubTab}`;
        if (typeof window === 'undefined' || !window.location || window.location.hash !== nextHash) {
          history.replaceState(null, '', nextHash);
        }
      }
    }
  };

  container.querySelectorAll('.subtab-btn').forEach((btn) => {
    btn.onclick = () => {
      applyActiveSubTab(btn.dataset.stab, { syncUrl: true });
    };
  });

  const paintUiModeAndMethod = () => {
    uiModeBtns.forEach((btn) => {
      const active = btn.dataset.uimode === defaultUiMode;
      btn.classList.toggle('is-active', active);
    });
    const editable = defaultUiMode === 'immersive';
    immersiveCard.style.opacity = editable ? '1' : '0.55';
    immersiveMethodBtns.forEach((btn) => {
      const active = btn.dataset.method === immersiveMethod;
      btn.classList.toggle('is-active', active);
      btn.setAttribute('aria-checked', String(active));
      btn.disabled = !editable;
    });
  };

  const paintNewTabMediaPolicy = () => {
    newTabMediaBtns.forEach((btn) => {
      const active = btn.dataset.mediaPolicy === newTabMediaPolicy;
      btn.classList.toggle('is-active', active);
      btn.setAttribute('aria-checked', String(active));
    });
  };

  const paintBasicSwitches = () => {
    allowPrivSwitch.setAttribute('aria-checked', String(allowPrivateUrls));
    allowNotifSwitch.setAttribute('aria-checked', String(allowNotifications));
    singleTabSwitch.setAttribute('aria-checked', String(singleTabMode));
    standaloneSwitch.setAttribute('aria-checked', String(standaloneLoginEnabled));
    showSidebarSwitch.setAttribute('aria-checked', String(showSelkiesSidebar));
    mobileAdaptSwitch.setAttribute('aria-checked', String(mobileAutoAdapt));
  };

  const paintChromeExtensions = () => {
    const enabledCount = chromeExtensions.filter((item) => item.enabled).length;
    extCountBadge.textContent = t('st.extEnabledBadge', {
      enabled: enabledCount,
      total: chromeExtensions.length,
    });

    // Render preset pills
    extPresetsBox.innerHTML = '';
    const presetLabel = document.createElement('span');
    presetLabel.className = 'ext-preset-label';
    presetLabel.textContent = t('st.extPresetLabel');
    extPresetsBox.appendChild(presetLabel);

    const existingIds = new Set(chromeExtensions.map((item) => item.id));
    getRecommendedExtensions().forEach((preset) => {
      const added = existingIds.has(preset.id);
      const pill = document.createElement('button');
      pill.type = 'button';
      pill.className = added ? 'ext-preset-pill is-added' : 'ext-preset-pill';
      pill.disabled = added;
      pill.textContent = added
        ? t('st.extPresetAdded', { name: preset.name })
        : `+ ${preset.name}`;
      if (!added) {
        pill.onclick = () => {
          if (chromeExtensions.length >= MAX_COMMON_EXTENSIONS) {
            showToast(t('st.extMaxWarn', { max: MAX_COMMON_EXTENSIONS }), 'warn');
            return;
          }
          chromeExtensions.push({
            id: preset.id,
            name: preset.name,
            note: preset.note,
            enabled: true,
            builtin: Boolean(preset.builtin),
          });
          paintChromeExtensions();
          recomputeDirty();
        };
      }
      extPresetsBox.appendChild(pill);
    });

    // Render installed extensions list
    extListBox.innerHTML = '';
    if (chromeExtensions.length === 0) {
      const empty = document.createElement('div');
      empty.className = 'ext-empty';
      empty.textContent = t('st.extEmpty');
      extListBox.appendChild(empty);
      return;
    }

    const savedCe = loadedSnapshot && loadedSnapshot.settings && loadedSnapshot.settings.chromeExtensions;
    const savedList = savedCe && (savedCe.configured || Array.isArray(savedCe.items))
      ? (Array.isArray(savedCe.items) ? savedCe.items : [])
      : defaultChromeExtensionsList();
    const savedEnabledIds = new Set();
    savedList.forEach((it) => {
      if (it && it.enabled && it.id) {
        savedEnabledIds.add(String(it.id).toLowerCase());
      }
    });

    chromeExtensions.forEach((item, idx) => {
      const isAdGuard = item.id === ADGUARD_EXTENSION_ID;
      const disp = resolveExtensionDisplay(item);
      const row = document.createElement('div');
      row.className = item.enabled ? 'ext-row' : 'ext-row is-off';

      const main = document.createElement('div');
      main.className = 'ext-row-main';

      const iconWell = document.createElement('span');
      iconWell.className = 'ext-icon-well';
      const fallbackIcon = document.createElement('span');
      fallbackIcon.className = 'ext-icon-fallback';
      fallbackIcon.innerHTML = isAdGuard ? icons.shield : (icons.puzzle || icons.box);
      const logoImg = document.createElement('img');
      logoImg.className = 'ext-logo-img';
      logoImg.src = `/admin/api/extensions/${item.id}/icon`;
      logoImg.alt = '';
      logoImg.loading = 'lazy';
      logoImg.decoding = 'async';
      logoImg.onload = () => {
        iconWell.classList.add('has-real-logo');
      };
      logoImg.onerror = () => {
        iconWell.classList.remove('has-real-logo');
        logoImg.remove();
      };
      iconWell.append(fallbackIcon, logoImg);

      const meta = document.createElement('div');
      meta.className = 'ext-meta';

      const titleLine = document.createElement('div');
      titleLine.className = 'ext-title-line';
      const titleEl = document.createElement('span');
      titleEl.className = 'ext-title';
      titleEl.textContent = disp.name;
      titleLine.appendChild(titleEl);

      if (isAdGuard || item.builtin) {
        const tagBuiltin = document.createElement('span');
        tagBuiltin.className = 'ext-tag';
        tagBuiltin.textContent = t('st.extTagBuiltin');
        titleLine.appendChild(tagBuiltin);
      }
      if (isAdGuard) {
        const tagAd = document.createElement('span');
        tagAd.className = 'ext-tag';
        tagAd.textContent = t('st.extTagAdblock');
        titleLine.appendChild(tagAd);
      }

      const subLine = document.createElement('div');
      subLine.className = 'ext-sub-line';
      const idLink = document.createElement('a');
      idLink.className = 'ext-id-link mono';
      idLink.href = `https://chromewebstore.google.com/detail/${item.id}`;
      idLink.target = '_blank';
      idLink.rel = 'noopener noreferrer';
      idLink.textContent = item.id;
      subLine.appendChild(idLink);

      if (disp.note) {
        const noteSpan = document.createElement('span');
        noteSpan.textContent = ` · ${disp.note}`;
        subLine.appendChild(noteSpan);
      }

      meta.append(titleLine, subLine);
      main.append(iconWell, meta);

      const actions = document.createElement('div');
      actions.className = 'ext-row-actions';

      const sw = document.createElement('button');
      sw.type = 'button';
      sw.className = 'switch';
      sw.setAttribute('role', 'switch');
      sw.setAttribute('aria-label', t('st.extEnableAria', { name: disp.name }));
      sw.setAttribute('aria-checked', String(Boolean(item.enabled)));
      sw.onclick = () => {
        chromeExtensions[idx] = { ...chromeExtensions[idx], enabled: !chromeExtensions[idx].enabled };
        paintChromeExtensions();
        recomputeDirty();
      };

      const canOpenSettings = Boolean(item.enabled) && savedEnabledIds.has(item.id);
      const cfgBtn = document.createElement('button');
      cfgBtn.type = 'button';
      cfgBtn.className = canOpenSettings ? 'icon-btn ext-settings-btn' : 'icon-btn ext-settings-btn is-disabled';
      cfgBtn.innerHTML = icons.settings;
      if (canOpenSettings) {
        cfgBtn.title = t('st.extGearTitle');
        cfgBtn.setAttribute('aria-label', t('st.extGearAria', { name: disp.name }));
        cfgBtn.onclick = () => {
          launchCloudBrowser('chrome://extensions/?options=' + item.id, 'standalone/admin');
        };
      } else {
        cfgBtn.title = t('st.extGearDisabledHint');
        cfgBtn.setAttribute('aria-label', t('st.extGearDisabledHint'));
        cfgBtn.setAttribute('aria-disabled', 'true');
        cfgBtn.onclick = () => {
          showToast(t('st.extGearDisabledHint'), 'warn');
        };
      }

      const delBtn = document.createElement('button');
      delBtn.type = 'button';
      delBtn.className = 'icon-btn';
      delBtn.title = t('st.extRemoveTitle');
      delBtn.setAttribute('aria-label', t('st.extRemoveAria', { name: disp.name }));
      delBtn.innerHTML = icons.trash;
      delBtn.onclick = () => {
        chromeExtensions.splice(idx, 1);
        paintChromeExtensions();
        recomputeDirty();
      };

      actions.append(sw, cfgBtn, delBtn);
      row.append(main, actions);
      extListBox.appendChild(row);
    });
  };

  const commitExtensionInput = (silentWhenEmpty = false) => {
    const raw = extInput.value.trim();
    if (!raw) {
      if (!silentWhenEmpty) {
        showToast(t('st.extInputEmptyWarn'), 'warn');
        extInput.focus();
      }
      return true;
    }
    const parsed = parseExtensionInput(raw);
    if (!parsed) {
      showToast(t('st.extInputInvalidWarn'), 'warn');
      extInput.focus();
      return false;
    }
    if (chromeExtensions.some((item) => item.id === parsed.id)) {
      showToast(t('st.extDuplicateWarn'), 'warn');
      extInput.focus();
      return false;
    }
    if (chromeExtensions.length >= MAX_COMMON_EXTENSIONS) {
      showToast(t('st.extMaxWarn', { max: MAX_COMMON_EXTENSIONS }), 'warn');
      return false;
    }
    const matchedPreset = getRecommendedExtensions().find((p) => p.id === parsed.id);
    const manualName = extNameInput.value.trim().slice(0, 80);
    const finalName = manualName || (matchedPreset ? matchedPreset.name : parsed.inferredName) || '';
    const finalNote = matchedPreset ? matchedPreset.note : '';

    chromeExtensions.push({
      id: parsed.id,
      name: finalName,
      note: finalNote,
      enabled: true,
      builtin: Boolean(matchedPreset && matchedPreset.builtin),
    });
    extInput.value = '';
    extNameInput.value = '';
    paintChromeExtensions();
    recomputeDirty();
    return true;
  };

  const paintStreamControls = () => {
    streamPaintOverSwitch.setAttribute('aria-checked', String(streamUsePaintOver));
    streamPoCrfInput.disabled = !streamUsePaintOver;
    streamPoCrfRow.classList.toggle('is-disabled', !streamUsePaintOver);
    streamFullcolorSwitch.setAttribute('aria-checked', String(streamVideoFullcolor));
    streamHidpiSwitch.setAttribute('aria-checked', String(streamNativeHidpi));
    streamCpuThreadSwitch.setAttribute('aria-checked', String(streamCpuThreading));

    const preset = detectStreamPreset(readStreamForm());
    streamPresetBadge.textContent = getStreamPresetLabel(preset);
    streamPresetBadge.className = preset === 'custom' ? 'badge warn' : 'badge accent';
    container.querySelectorAll('#st-stream-presets .preset-btn').forEach((btn) => {
      btn.classList.toggle('is-active', btn.dataset.preset === preset);
    });
  };

  const applyStreamValues = (cfg) => {
    const src = cfg || STREAM_PRESETS.medium;
    streamFpsInput.value = String(src.framerate ?? 30);
    streamCrfInput.value = String(src.videoCrf ?? 22);
    streamBitrateInput.value = String(src.videoBitrateMbps ?? 15);
    streamAudioInput.value = String(src.audioBitrateKbps ?? 128);
    streamPoCrfInput.value = String(src.paintOverCrf ?? 14);
    streamUsePaintOver = Boolean(src.usePaintOver);
    streamVideoFullcolor = Boolean(src.videoFullcolor);
    streamNativeHidpi = !Boolean(src.useCssScaling ?? false);
    streamCpuThreading = Boolean(src.cpuEncodeThreading);
    paintStreamControls();
  };

  const paintChromeSyncControls = () => {
    syncAllowSigninSwitch.setAttribute('aria-checked', String(chromeSync.allowSignin));
    syncEnabledSwitch.setAttribute('aria-checked', String(chromeSync.syncEnabled));
    syncEnabledSwitch.disabled = !chromeSync.allowSignin;
    syncEnabledBox.classList.toggle('is-disabled', !chromeSync.allowSignin);

    const itemsDisabled = !chromeSync.allowSignin || !chromeSync.syncEnabled;
    syncItemKeys.forEach(([key, sel]) => {
      const sw = container.querySelector(sel);
      if (!sw) return;
      sw.setAttribute('aria-checked', String(Boolean(chromeSync[key])));
      sw.disabled = itemsDisabled;
      const itemBox = sw.closest('.stream-switch-item');
      if (itemBox) itemBox.classList.toggle('is-disabled', itemsDisabled);
    });
  };

  const getBuiltinRoleAndLicenseSubtitle = (item) => {
    if (!item || item.role === 'image_base') return t('st.fontRoleImageBase');
    const roleKeyMap = {
      cjk_sans: 'st.fontRoleCjkSans',
      cjk_serif: 'st.fontRoleCjkSerif',
      latin_sans: 'st.fontRoleLatinSans',
      latin_mono: 'st.fontRoleLatinMono',
    };
    const licKeyMap = {
      free_commercial: 'st.fontLicFreeCommercial',
      sil_ofl: 'st.fontLicSilOfl',
    };
    const roleTxt = roleKeyMap[item.role] ? t(roleKeyMap[item.role]) : item.role;
    const licTxt = licKeyMap[item.license] ? t(licKeyMap[item.license]) : item.license;
    return licTxt ? `${roleTxt} · ${licTxt}` : roleTxt;
  };

  const paintScrollbarControls = () => {
    scrollbarBtns.forEach((btn) => {
      const active = btn.dataset.scrollbar === scrollbarStyle;
      btn.classList.toggle('is-active', active);
      btn.setAttribute('aria-checked', String(active));
    });
  };

  const paintFontFallbackOptions = () => {
    const customFamilySet = new Set();
    (Array.isArray(fontInventory.customFiles) ? fontInventory.customFiles : []).forEach((f) => {
      (Array.isArray(f.families) ? f.families : []).forEach((fam) => {
        const trimmed = String(fam || '').trim();
        if (trimmed && !trimmed.startsWith('.')) {
          customFamilySet.add(trimmed.toLowerCase());
        }
      });
    });

    const paintOptions = (select, current, kind) => {
      if (!select) return;
      const baseline = kind === 'mono'
        ? BASELINE_FONT_MONO_FALLBACKS
        : (kind === 'latin' ? BASELINE_FONT_LATIN_FALLBACKS : BASELINE_FONT_FALLBACKS);
      const available = kind === 'mono'
        ? (Array.isArray(fontInventory.availableMonoFallbacks) ? fontInventory.availableMonoFallbacks : [])
        : (kind === 'latin'
          ? (Array.isArray(fontInventory.availableLatinFallbacks) ? fontInventory.availableLatinFallbacks : [])
          : (Array.isArray(fontInventory.availableFallbacks) ? fontInventory.availableFallbacks : []));
      const selected = fontFamilyKey(current, kind);
      const seen = new Set();
      select.innerHTML = '';
      if (kind === 'latin') {
        select.appendChild(new Option(t('st.fontLatinOptFollowCjk'), '', false, !selected));
      } else if (kind === 'mono') {
        select.appendChild(new Option(t('st.fontMonoOptAuto'), '', false, !selected));
      }
      for (const value of [...baseline, ...available, current]) {
        const family = String(value || '').trim();
        const key = fontFamilyKey(family, kind);
        if (!family || family.startsWith('.') || seen.has(key)) continue;
        seen.add(key);
        let suffix = '';
        if (kind === 'cjk' && key === DEFAULT_FONT_FALLBACK.toLowerCase()) {
          suffix = t('st.fontOptDefaultSuffix');
        } else if ((kind === 'latin' && key === 'inter') || (kind === 'mono' && key === 'jetbrains mono')) {
          suffix = t('st.fontOptBuiltinSuffix');
        } else if (!baseline.includes(family) && customFamilySet.has(key)) {
          suffix = t('st.fontOptUploadedSuffix');
        }
        const display = key === selected ? current : family;
        select.appendChild(new Option(display + suffix, display, false, key === selected));
      }
    };
    paintOptions(fontFallbackSelect, fontFallback, 'cjk');
    paintOptions(fontLatinFallbackSelect, fontLatinFallback, 'latin');
    paintOptions(fontMonoFallbackSelect, fontMonoFallback, 'mono');
  };

  const paintFontBuiltinList = () => {
    if (!fontBuiltinList || !fontBuiltinBadge) return;
    const list = Array.isArray(fontInventory.builtin) && fontInventory.builtin.length > 0
      ? fontInventory.builtin
      : defaultFontInventory().builtin;
    const readyCount = typeof fontInventory.builtinReadyCount === 'number'
      ? fontInventory.builtinReadyCount
      : list.filter((x) => x.installed).length;
    fontBuiltinBadge.textContent = t('st.fontBuiltinReadyBadge', { ready: readyCount });
    fontBuiltinBadge.className = readyCount === list.length ? 'badge ok tabular-nums' : 'badge accent tabular-nums';
    if (fontCheckBtn) fontCheckBtn.disabled = fontChecking || fontMutationPending();

    fontBuiltinList.innerHTML = '';
    list.forEach((item) => {
      const row = document.createElement('div');
      row.className = 'font-builtin-row';

      const main = document.createElement('div');
      main.className = 'font-builtin-main';

      const glyphBox = document.createElement('span');
      glyphBox.className = 'font-glyph-box';
      glyphBox.textContent = item.glyph || 'Aa';

      const meta = document.createElement('div');
      meta.className = 'font-builtin-meta';

      const titleLine = document.createElement('div');
      titleLine.className = 'font-builtin-title-line';
      const nameEl = document.createElement('span');
      nameEl.className = 'font-builtin-name';
      nameEl.textContent = item.name;
      titleLine.appendChild(nameEl);
      if (item.defaultFallback) {
        const defTag = document.createElement('span');
        defTag.className = 'ext-tag';
        defTag.textContent = t('st.fontBuiltinDefaultTag');
        titleLine.appendChild(defTag);
      }

      const subEl = document.createElement('div');
      subEl.className = 'font-builtin-sub';
      subEl.textContent = getBuiltinRoleAndLicenseSubtitle(item);

      meta.append(titleLine, subEl);
      main.append(glyphBox, meta);

      const statusPill = document.createElement('span');
      statusPill.className = item.installed ? 'badge ok' : 'badge';
      statusPill.textContent = item.installed ? t('st.fontBuiltinStatusOk') : t('st.fontBuiltinStatusMissing');

      row.append(main, statusPill);
      fontBuiltinList.appendChild(row);
    });
  };

  const paintFontCustomCard = () => {
    if (!fontRefTbody || !fontCustomBadge || !fontCustomList) return;
    const customFiles = Array.isArray(fontInventory.customFiles) ? fontInventory.customFiles : [];
    const propRefs = Array.isArray(fontInventory.proprietaryRefs) && fontInventory.proprietaryRefs.length > 0
      ? fontInventory.proprietaryRefs
      : defaultFontInventory().proprietaryRefs;
    const resolvedLang = getResolvedLang();

    fontCustomBadge.textContent = t('st.fontCustomCountBadge', { n: customFiles.length });
    fontCustomBadge.className = customFiles.length > 0 ? 'badge accent tabular-nums' : 'badge tabular-nums';

    if (fontUploadBtn) fontUploadBtn.disabled = fontActionsDisabled();
    if (fontUploadBtnTxt) {
      fontUploadBtnTxt.textContent = fontUploading ? t('st.fontUploadingBtn') : t('st.fontUploadBtn');
    }
    if (fontDropzone) {
      fontDropzone.disabled = fontActionsDisabled();
      fontDropzone.classList.toggle('is-uploading', fontUploading);
    }
    if (fontDropzoneTxt && !fontUploading) {
      fontDropzoneTxt.textContent = t('st.fontDropzoneText');
    }

    fontRefTbody.innerHTML = '';
    propRefs.forEach((ref) => {
      const tr = document.createElement('tr');
      const tdName = document.createElement('td');
      tdName.className = 'font-ref-name';
      tdName.textContent = resolvedLang === 'zh-TW'
        ? (ref.nameZhTw || ref.name)
        : (resolvedLang === 'en' ? (ref.nameEn || ref.name) : ref.name);

      const tdFiles = document.createElement('td');
      tdFiles.className = 'font-ref-files mono';
      tdFiles.textContent = ref.suggestedFiles || '-';

      const tdSource = document.createElement('td');
      const srcLinks = Array.isArray(ref.sourceLinks) && ref.sourceLinks.length > 0 ? ref.sourceLinks : null;
      if (srcLinks) {
        const listEl = document.createElement('div');
        listEl.className = 'font-source-list';
        srcLinks.forEach((lnk) => {
          if (!lnk || !lnk.target) return;
          const linkLabel = resolvedLang === 'zh-TW'
            ? (lnk.labelZhTw || lnk.label || lnk.target)
            : (resolvedLang === 'en' ? (lnk.labelEn || lnk.label || lnk.target) : (lnk.label || lnk.target));
          if (lnk.kind === 'url' && /^https?:\/\//i.test(lnk.target)) {
            const a = document.createElement('a');
            a.className = 'font-source-link is-external';
            a.href = lnk.target;
            a.target = '_blank';
            a.rel = 'noopener noreferrer';
            a.title = t('st.fontSourceOpenUrlHint', { url: lnk.target });
            const lbl = document.createElement('span');
            lbl.textContent = linkLabel;
            const ico = document.createElement('span');
            ico.innerHTML = icons.external;
            a.append(lbl, ico);
            listEl.appendChild(a);
          } else if (lnk.kind === 'path') {
            const btn = document.createElement('button');
            btn.type = 'button';
            btn.className = 'font-source-link is-path mono';
            btn.dataset.copyPath = lnk.target;
            if (lnk.os) btn.dataset.pathOs = lnk.os;
            const hintKey = lnk.os === 'windows'
              ? 'st.fontSourceCopyWinHint'
              : (lnk.os === 'macos' ? 'st.fontSourceCopyMacHint' : 'st.fontSourceCopyGenericHint');
            const toastKey = lnk.os === 'windows'
              ? 'st.fontSourceCopiedWinToast'
              : (lnk.os === 'macos' ? 'st.fontSourceCopiedMacToast' : 'st.fontSourceCopiedGenericToast');
            btn.title = t(hintKey, { path: lnk.target });
            const leadIco = document.createElement('span');
            leadIco.innerHTML = icons.folder || icons.copy;
            const lbl = document.createElement('span');
            lbl.textContent = linkLabel;
            const copyIco = document.createElement('span');
            copyIco.innerHTML = icons.copy;
            btn.append(leadIco, lbl, copyIco);
            btn.onclick = () => {
              if (typeof copyToClipboard === 'function') {
                copyToClipboard(lnk.target, t(toastKey, { path: lnk.target }));
              }
            };
            listEl.appendChild(btn);
          } else if (lnk.kind === 'cmd') {
            const btn = document.createElement('button');
            btn.type = 'button';
            btn.className = 'font-source-link is-cmd';
            btn.dataset.copyCmd = lnk.target;
            if (lnk.os) btn.dataset.pathOs = lnk.os;
            btn.title = t('st.fontSourceCopyCmdHint', { cmd: lnk.target });
            const leadIco = document.createElement('span');
            leadIco.innerHTML = icons.terminal || icons.code || icons.copy;
            const lbl = document.createElement('span');
            lbl.textContent = linkLabel;
            const copyIco = document.createElement('span');
            copyIco.innerHTML = icons.copy;
            btn.append(leadIco, lbl, copyIco);
            btn.onclick = () => {
              if (typeof copyToClipboard === 'function') {
                copyToClipboard(lnk.target, t('st.fontSourceCopiedCmdToast'));
              }
            };
            listEl.appendChild(btn);
          }
        });
        if (listEl.childNodes.length > 0) {
          tdSource.appendChild(listEl);
        } else {
          tdSource.textContent = resolvedLang === 'zh-TW'
            ? (ref.sourceHintZhTw || ref.sourceHint)
            : (resolvedLang === 'en' ? (ref.sourceHintEn || ref.sourceHint) : ref.sourceHint);
        }
      } else {
        tdSource.textContent = resolvedLang === 'zh-TW'
          ? (ref.sourceHintZhTw || ref.sourceHint)
          : (resolvedLang === 'en' ? (ref.sourceHintEn || ref.sourceHint) : ref.sourceHint);
      }

      const tdStatus = document.createElement('td');
      tdStatus.style.textAlign = 'right';
      const badge = document.createElement('span');
      badge.className = ref.uploaded ? 'badge ok' : 'badge';
      badge.textContent = ref.uploaded ? t('st.fontStatusUploaded') : t('st.fontStatusNotUploaded');
      if (Array.isArray(ref.matchedFiles) && ref.matchedFiles.length > 0) {
        badge.title = ref.matchedFiles.join(', ');
      }
      tdStatus.appendChild(badge);

      tr.append(tdName, tdFiles, tdSource, tdStatus);
      fontRefTbody.appendChild(tr);
    });

    fontCustomList.innerHTML = '';
    fontCustomList.hidden = customFiles.length === 0;
    customFiles.forEach((fileItem) => {
      const row = document.createElement('div');
      row.className = 'font-custom-row';

      const main = document.createElement('div');
      main.className = 'font-custom-row-main';

      const icoSpan = document.createElement('span');
      icoSpan.className = 'font-custom-ico';
      icoSpan.innerHTML = icons.font || icons.box;

      const nameSpan = document.createElement('span');
      nameSpan.className = 'font-custom-filename';
      nameSpan.textContent = fileItem.filename;

      const sepSpan = document.createElement('span');
      sepSpan.style.color = 'var(--ink-muted)';
      sepSpan.textContent = '·';

      const metaSpan = document.createElement('span');
      metaSpan.className = 'font-custom-meta mono tabular-nums';
      const famLabel = Array.isArray(fileItem.families) && fileItem.families.length > 0
        ? fileItem.families.join(', ')
        : '-';
      metaSpan.textContent = `${formatFontSizeMB(fileItem.sizeBytes)} · ${famLabel}`;

      main.append(icoSpan, nameSpan, sepSpan, metaSpan);

      const delBtn = document.createElement('button');
      delBtn.type = 'button';
      delBtn.className = 'icon-btn danger';
      delBtn.disabled = fontActionsDisabled();
      const delAria = t('st.fontDeleteAria', { name: fileItem.filename });
      delBtn.title = delAria;
      delBtn.setAttribute('aria-label', delAria);
      delBtn.innerHTML = icons.trash;
      delBtn.onclick = () => handleDeleteCustomFont(fileItem);

      row.append(main, delBtn);
      fontCustomList.appendChild(row);
    });
  };

  const paintFontsPanel = () => {
    paintScrollbarControls();
    paintFontFallbackOptions();
    paintFontBuiltinList();
    paintFontCustomCard();
  };

  const applyFontInventoryPayload = (inv) => {
    if (!inv || typeof inv !== 'object') return;
    fontInventory = {
      ...defaultFontInventory(),
      ...inv,
      builtin: Array.isArray(inv.builtin) ? inv.builtin : defaultFontInventory().builtin,
      proprietaryRefs: Array.isArray(inv.proprietaryRefs) ? inv.proprietaryRefs : defaultFontInventory().proprietaryRefs,
      customFiles: Array.isArray(inv.customFiles) ? inv.customFiles : [],
      availableFallbacks: Array.isArray(inv.availableFallbacks) && inv.availableFallbacks.length > 0
        ? inv.availableFallbacks
        : [...BASELINE_FONT_FALLBACKS],
      availableLatinFallbacks: Array.isArray(inv.availableLatinFallbacks) && inv.availableLatinFallbacks.length > 0
        ? inv.availableLatinFallbacks
        : [...BASELINE_FONT_LATIN_FALLBACKS],
      availableMonoFallbacks: Array.isArray(inv.availableMonoFallbacks) && inv.availableMonoFallbacks.length > 0
        ? inv.availableMonoFallbacks
        : [...BASELINE_FONT_MONO_FALLBACKS],
    };
    paintFontsPanel();
  };

  const loadFontsInventory = async ({ toastOnSuccess = false } = {}) => {
    if (fontChecking || fontMutationPending()) return;
    fontChecking = true;
    if (fontCheckBtn) fontCheckBtn.disabled = true;
    paintFontCustomCard();
    try {
      const res = await api.getFonts();
      if (disposed) return;
      fontChecking = false;
      applyFontInventoryPayload(res.inventory || res);
      if (toastOnSuccess) {
        showToast(
          t('st.fontBuiltinCheckedToast', {
            ready: fontInventory.builtinReadyCount ?? 1,
            total: fontInventory.builtinTotalCount ?? 6,
          }),
          'ok',
        );
      }
    } catch (err) {
      fontChecking = false;
      if (disposed) return;
      if (fontCheckBtn) fontCheckBtn.disabled = false;
      paintFontCustomCard();
      if (toastOnSuccess || activeSubTab === 'fonts') {
        showToast(err.message || t('st.fontLoadFail'), 'err');
      }
    }
  };

  const applyFontMutation = (res) => {
    if (res.settings) {
      const clean = JSON.parse(cleanSerialized);
      ({ fontFallback, fontLatinFallback, fontMonoFallback } = reconcileFontDraft(
        { fontFallback, fontLatinFallback, fontMonoFallback }, clean, res.settings, res.inventory,
      ));
      for (const key of ['fontFallback', 'fontLatinFallback', 'fontMonoFallback']) {
        if (Object.prototype.hasOwnProperty.call(res.settings, key)) {
          loadedSnapshot.settings[key] = clean[key] = res.settings[key];
        }
      }
      cleanSerialized = JSON.stringify(clean);
      recomputeDirty();
    }
    if (res.inventory) applyFontInventoryPayload(res.inventory);
  };

  const handleUploadFontFiles = async (rawFiles) => {
    if (fontActionsDisabled()) return;
    const files = Array.from(rawFiles || []).filter(Boolean);
    if (files.length === 0) return;

    for (const f of files) {
      if (!ALLOWED_FONT_EXT_RE.test(f.name || '')) {
        showToast(t('st.fontUploadExtWarn'), 'warn');
        return;
      }
      if (typeof f.size === 'number' && f.size > MAX_FONT_FILE_BYTES) {
        showToast(t('st.fontUploadSizeWarn', { name: f.name }), 'warn');
        return;
      }
    }

    fontUploading = true;
    syncTopbar();
    paintFontsPanel();

    let uploadedCount = 0;
    let lastUploadedFile = null;
    let maxActiveAffected = 0;
    try {
      for (let i = 0; i < files.length; i++) {
        if (fontDropzoneTxt) {
          fontDropzoneTxt.textContent = t('st.fontDropzoneUploading', { done: i + 1, total: files.length });
        }
        const res = await api.uploadFont(files[i]);
        if (disposed) return;
        uploadedCount++;
        if (res && res.file) lastUploadedFile = res.file;
        if (res && typeof res.activeAffectedCount === 'number') {
          maxActiveAffected = Math.max(maxActiveAffected, res.activeAffectedCount);
        }
        applyFontMutation(res);
      }
      if (maxActiveAffected > 0) {
        showToast(t('st.fontUploadActiveToast', { n: maxActiveAffected }), 'ok');
      } else if (uploadedCount === 1 && lastUploadedFile) {
        showToast(
          t('st.fontUploadOkToast', {
            name: lastUploadedFile.filename,
            families: (lastUploadedFile.families || []).join(', ') || lastUploadedFile.filename,
          }),
          'ok',
        );
      } else if (uploadedCount > 1) {
        showToast(t('st.fontUploadMultiOkToast', { n: uploadedCount }), 'ok');
      }
    } catch (err) {
      if (!disposed) showToast(err.message || t('st.fontUploadFail'), 'err');
    } finally {
      fontUploading = false;
      if (!disposed) {
        syncTopbar();
        paintFontsPanel();
      }
    }
  };

  const handleDeleteCustomFont = async (fileItem) => {
    if (!fileItem || !fileItem.filename || fontActionsDisabled()) return;
    const famLabel = Array.isArray(fileItem.families) && fileItem.families.length > 0
      ? fileItem.families.join(', ')
      : fileItem.filename;
    if (typeof confirmModal === 'function') {
      const confirmed = await confirmModal({
        title: t('st.fontConfirmDeleteTitle'),
        message: t('st.fontConfirmDeleteMsg', { name: fileItem.filename, families: famLabel }),
        confirmText: t('st.fontConfirmDeleteBtn'),
        danger: true,
      });
      if (!confirmed || disposed || fontActionsDisabled()) return;
    }
    fontDeleting = true;
    syncTopbar();
    paintFontsPanel();
    try {
      const res = await api.deleteCustomFont(fileItem.filename);
      if (disposed) return;
      applyFontMutation(res);
      const deleteToastKey = res && res.fallbackReset
        ? 'st.fontDeleteResetToast'
        : (res && res.latinFallbackReset
          ? 'st.fontDeleteResetLatinToast'
          : (res && res.monoFallbackReset ? 'st.fontDeleteResetMonoToast' : 'st.fontDeleteOkToast'));
      showToast(
        t(deleteToastKey, {
          name: fileItem.filename,
        }),
        'ok',
      );
    } catch (err) {
      if (!disposed) showToast(err.message || t('st.fontDeleteFail'), 'err');
    } finally {
      fontDeleting = false;
      if (!disposed) {
        syncTopbar();
        paintFontsPanel();
      }
    }
  };

  // Refresh all static + dynamic localized text in-place (preserves draft inputs, scroll, and sub-tab)
  const refreshLocalizedDOM = () => {
    const subtabsEl = container.querySelector('#st-subtabs');
    if (subtabsEl) subtabsEl.setAttribute('aria-label', t('st.subtabsAria'));
    const tabMap = {
      basic: 'st.tabBasic',
      extensions: 'st.tabExtensions',
      fonts: 'st.tabFonts',
      stream: 'st.tabStream',
      security: 'st.tabSecurity',
    };
    container.querySelectorAll('.subtab-btn').forEach((btn) => {
      const k = tabMap[btn.dataset.stab];
      if (k) btn.textContent = t(k);
    });

    container.querySelectorAll('[data-i18n]').forEach((el) => {
      el.textContent = t(el.dataset.i18n);
    });
    container.querySelectorAll('[data-i18n-placeholder]').forEach((el) => {
      el.placeholder = t(el.dataset.i18nPlaceholder);
    });
    container.querySelectorAll('[data-i18n-aria]').forEach((el) => {
      el.setAttribute('aria-label', t(el.dataset.i18nAria));
    });

    curPwd.input.placeholder = t('st.curPwdPlaceholder');
    newPwd.input.placeholder = t('st.newPwdPlaceholder');
    if (typeof curPwd.syncLabels === 'function') curPwd.syncLabels();
    if (typeof newPwd.syncLabels === 'function') newPwd.syncLabels();

    paintAppearanceControls();
    paintChromeExtensions();
    paintFontsPanel();
    paintStreamControls();
    paintReadonlyEnv();
    syncTopbar();
  };

  if (typeof setViewLangHandler === 'function') {
    setViewLangHandler(refreshLocalizedDOM);
  }

  // Wire Appearance & Language controls (live preview on click / drag)
  uiLangBtns.forEach((btn) => {
    btn.onclick = () => {
      const nextLang = normalizeLangMode(btn.dataset.uilang);
      if (nextLang === uiLang && getLangMode() === nextLang) return;
      uiLang = nextLang;
      paintAppearanceControls();
      setLangMode(uiLang, false);
      refreshLocalizedDOM();
      recomputeDirty();
    };
  });

  const handleLiveRadiusInput = (rawVal) => {
    uiRadius = clampUIRadius(rawVal);
    paintAppearanceControls();
    if (typeof applyGlobalRadius === 'function') {
      applyGlobalRadius(uiRadius, false);
    }
    recomputeDirty();
  };

  radiusSlider.addEventListener('input', () => {
    handleLiveRadiusInput(radiusSlider.value);
  });
  radiusChipBtns.forEach((chip) => {
    chip.onclick = () => {
      handleLiveRadiusInput(parseInt(chip.dataset.radius, 10));
    };
  });

  // Wire runtime controls
  uiModeBtns.forEach((btn) => {
    btn.onclick = () => {
      defaultUiMode = btn.dataset.uimode === 'immersive' ? 'immersive' : 'standard';
      paintUiModeAndMethod();
      recomputeDirty();
    };
  });

  immersiveMethodBtns.forEach((btn) => {
    btn.onclick = () => {
      if (defaultUiMode !== 'immersive') return;
      immersiveMethod = normalizeImmersiveMethod(btn.dataset.method);
      paintUiModeAndMethod();
      recomputeDirty();
    };
  });

  newTabMediaBtns.forEach((btn) => {
    btn.onclick = () => {
      newTabMediaPolicy = normalizeNewTabMediaPolicy(btn.dataset.mediaPolicy);
      paintNewTabMediaPolicy();
      recomputeDirty();
    };
  });

  if (fontFallbackSelect) {
    fontFallbackSelect.addEventListener('change', () => {
      fontFallback = normalizeFontFallback(fontFallbackSelect.value);
      recomputeDirty();
    });
  }

  if (fontLatinFallbackSelect) {
    fontLatinFallbackSelect.addEventListener('change', () => {
      fontLatinFallback = normalizeFontLatinFallback(fontLatinFallbackSelect.value);
      recomputeDirty();
    });
  }

  if (fontMonoFallbackSelect) {
    fontMonoFallbackSelect.addEventListener('change', () => {
      fontMonoFallback = normalizeFontMonoFallback(fontMonoFallbackSelect.value);
      recomputeDirty();
    });
  }

  scrollbarBtns.forEach((btn) => {
    btn.onclick = () => {
      scrollbarStyle = normalizeScrollbarStyle(btn.dataset.scrollbar);
      paintScrollbarControls();
      recomputeDirty();
    };
  });

  if (fontCheckBtn) {
    fontCheckBtn.onclick = () => {
      loadFontsInventory({ toastOnSuccess: true });
    };
  }

  const triggerFontFilePicker = () => {
    if (fontActionsDisabled() || !fontFileInput) return;
    fontFileInput.value = '';
    fontFileInput.click();
  };
  if (fontUploadBtn) fontUploadBtn.onclick = triggerFontFilePicker;
  if (fontDropzone) {
    fontDropzone.onclick = triggerFontFilePicker;
    ['dragenter', 'dragover'].forEach((evName) => {
      fontDropzone.addEventListener(evName, (e) => {
        e.preventDefault();
        e.stopPropagation();
        if (!fontActionsDisabled()) fontDropzone.classList.add('is-dragover');
      });
    });
    ['dragleave', 'dragend'].forEach((evName) => {
      fontDropzone.addEventListener(evName, (e) => {
        e.preventDefault();
        e.stopPropagation();
        fontDropzone.classList.remove('is-dragover');
      });
    });
    fontDropzone.addEventListener('drop', (e) => {
      e.preventDefault();
      e.stopPropagation();
      fontDropzone.classList.remove('is-dragover');
      if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files.length > 0) {
        handleUploadFontFiles(e.dataTransfer.files);
      }
    });
  }
  if (fontFileInput) {
    fontFileInput.addEventListener('change', () => {
      if (fontFileInput.files && fontFileInput.files.length > 0) {
        handleUploadFontFiles(fontFileInput.files);
      }
      fontFileInput.value = '';
    });
  }

  allowPrivSwitch.onclick = () => {
    allowPrivateUrls = !allowPrivateUrls;
    paintBasicSwitches();
    recomputeDirty();
  };
  allowNotifSwitch.onclick = () => {
    allowNotifications = !allowNotifications;
    paintBasicSwitches();
    recomputeDirty();
  };
  singleTabSwitch.onclick = () => {
    singleTabMode = !singleTabMode;
    paintBasicSwitches();
    recomputeDirty();
  };
  standaloneSwitch.onclick = () => {
    standaloneLoginEnabled = !standaloneLoginEnabled;
    paintBasicSwitches();
    recomputeDirty();
  };
  showSidebarSwitch.onclick = () => {
    showSelkiesSidebar = !showSelkiesSidebar;
    paintBasicSwitches();
    recomputeDirty();
  };
  mobileAdaptSwitch.onclick = () => {
    mobileAutoAdapt = !mobileAutoAdapt;
    paintBasicSwitches();
    recomputeDirty();
  };

  extAddBtn.onclick = () => {
    commitExtensionInput(false);
  };
  [extInput, extNameInput].forEach((el) => {
    el.addEventListener('input', recomputeDirty);
    el.addEventListener('keydown', (e) => {
      if (e.key === 'Enter') {
        e.preventDefault();
        commitExtensionInput(false);
      }
    });
  });
  extInput.addEventListener('paste', () => {
    setTimeout(() => {
      const parsed = parseExtensionInput(extInput.value);
      if (parsed && extInput.value.trim().toLowerCase() !== parsed.id) {
        extInput.value = parsed.id;
        if (!extNameInput.value.trim()) {
          const preset = getRecommendedExtensions().find((p) => p.id === parsed.id);
          const suggested = (preset && preset.name) || parsed.inferredName;
          if (suggested) extNameInput.value = suggested;
        }
        recomputeDirty();
      }
    }, 0);
  });
  container.querySelector('#st-open-chrome-extensions').onclick = () => {
    launchCloudBrowser('chrome://extensions', 'standalone/admin');
  };

  container.querySelectorAll('#st-stream-presets .preset-btn').forEach((btn) => {
    btn.onclick = () => {
      const p = STREAM_PRESETS[btn.dataset.preset];
      if (p) {
        applyStreamValues(p);
        recomputeDirty();
      }
    };
  });

  [maxActiveInput, idleMinInput, keepMaxInput, graceSecInput, probeConcInput].forEach((el) => {
    el.addEventListener('input', recomputeDirty);
  });

  [streamFpsInput, streamCrfInput, streamBitrateInput, streamAudioInput, streamPoCrfInput].forEach((el) => {
    el.addEventListener('input', () => {
      paintStreamControls();
      recomputeDirty();
    });
  });

  streamPaintOverSwitch.onclick = () => {
    streamUsePaintOver = !streamUsePaintOver;
    paintStreamControls();
    recomputeDirty();
  };
  streamFullcolorSwitch.onclick = () => {
    streamVideoFullcolor = !streamVideoFullcolor;
    paintStreamControls();
    recomputeDirty();
  };
  streamHidpiSwitch.onclick = () => {
    streamNativeHidpi = !streamNativeHidpi;
    paintStreamControls();
    recomputeDirty();
  };
  streamCpuThreadSwitch.onclick = () => {
    streamCpuThreading = !streamCpuThreading;
    paintStreamControls();
    recomputeDirty();
  };

  syncAllowSigninSwitch.onclick = () => {
    chromeSync.allowSignin = !chromeSync.allowSignin;
    paintChromeSyncControls();
    recomputeDirty();
  };
  syncEnabledSwitch.onclick = () => {
    if (!chromeSync.allowSignin) return;
    chromeSync.syncEnabled = !chromeSync.syncEnabled;
    paintChromeSyncControls();
    recomputeDirty();
  };
  syncItemKeys.forEach(([key, sel]) => {
    const sw = container.querySelector(sel);
    if (!sw) return;
    sw.onclick = () => {
      if (!chromeSync.allowSignin || !chromeSync.syncEnabled) return;
      chromeSync[key] = !chromeSync[key];
      paintChromeSyncControls();
      recomputeDirty();
    };
  });

  container.querySelector('#st-open-google-login').onclick = () => {
    launchCloudBrowser('https://accounts.google.com/', 'standalone/admin');
  };
  container.querySelector('#st-open-chrome-sync').onclick = () => {
    launchCloudBrowser('chrome://settings/syncSetup', 'standalone/admin');
  };
  container.querySelector('#st-open-chrome-policy').onclick = () => {
    launchCloudBrowser('chrome://policy', 'standalone/admin');
  };

  const applySettingsSnapshot = (data, { persistGlobal = false, restorePreview = false } = {}) => {
    const s = (data && data.settings) || {};
    uiLang = normalizeLangMode(s.uiLang || 'auto');
    uiRadius = s.uiRadius !== undefined && s.uiRadius !== null
      ? clampUIRadius(s.uiRadius)
      : DEFAULT_UI_RADIUS;

    if (persistGlobal && typeof commitGlobalUIPrefs === 'function') {
      commitGlobalUIPrefs({ uiLang, uiRadius });
    } else if (restorePreview) {
      if (typeof applyGlobalRadius === 'function') {
        applyGlobalRadius(uiRadius, false);
      }
      setLangMode(uiLang, false);
    }

    maxActiveInput.value = String(s.maxActiveBrowsers ?? 2);
    defaultUiMode = (s.defaultUiMode ?? 'immersive') === 'immersive' && !s.immersiveShellDisabled ? 'immersive' : 'standard';
    immersiveMethod = normalizeImmersiveMethod(s.immersiveMethod);
    newTabMediaPolicy = normalizeNewTabMediaPolicy(s.newTabMediaPolicy);
    scrollbarStyle = normalizeScrollbarStyle(s.scrollbarStyle);
    fontFallback = normalizeFontFallback(s.fontFallback);
    fontLatinFallback = normalizeFontLatinFallback(s.fontLatinFallback);
    fontMonoFallback = normalizeFontMonoFallback(s.fontMonoFallback);

    const rawIdle = typeof s.idleTimeoutMin === 'number' ? s.idleTimeoutMin : 15;
    const effectiveIdle = s.autoSleepDisabled ? 0 : rawIdle;
    idleMinInput.value = String(effectiveIdle);
    graceSecInput.value = String(s.disconnectGraceSec ?? 120);
    keepMaxInput.value = String(s.keepAliveMaxMin ?? 360);
    probeConcInput.value = String(s.probeMaxConcurrency ?? 2);

    allowPrivateUrls = Boolean(s.allowPrivateUrls);
    allowNotifications = Boolean(s.allowNotifications);
    singleTabMode = Boolean(s.singleTabMode);
    standaloneLoginEnabled = Boolean(s.standaloneLoginEnabled);
    showSelkiesSidebar = !(s.hideSelkiesSidebar ?? true);
    mobileAutoAdapt = s.mobileAutoAdapt !== false;

    paintAppearanceControls();
    paintUiModeAndMethod();
    paintNewTabMediaPolicy();
    paintFontsPanel();
    paintBasicSwitches();

    const st = s.stream || STREAM_PRESETS.medium;
    lastStreamRevision = typeof st.revision === 'number' ? st.revision : 0;
    applyStreamValues(st);

    const cs = s.chromeSync || {};
    chromeSync = {
      allowSignin: cs.allowSignin ?? true,
      syncEnabled: cs.syncEnabled ?? true,
      syncExtensions: cs.syncExtensions ?? false,
      syncBookmarks: cs.syncBookmarks ?? false,
      syncPasswords: cs.syncPasswords ?? true,
      syncHistory: cs.syncHistory ?? false,
      syncTabs: cs.syncTabs ?? false,
      syncAutofill: cs.syncAutofill ?? true,
      syncPreferences: cs.syncPreferences ?? false,
    };
    paintChromeSyncControls();

    const ce = s.chromeExtensions;
    if (ce && (ce.configured || Array.isArray(ce.items))) {
      chromeExtensions = (Array.isArray(ce.items) ? ce.items : []).map((it) => ({
        id: String(it.id || '').toLowerCase(),
        name: String(it.name || ''),
        note: String(it.note || ''),
        enabled: Boolean(it.enabled),
        builtin: Boolean(it.builtin || it.id === ADGUARD_EXTENSION_ID),
        ...(it.updateUrl ? { updateUrl: String(it.updateUrl) } : {}),
      }));
    } else {
      chromeExtensions = defaultChromeExtensionsList();
    }
    extInput.value = '';
    extNameInput.value = '';
    paintChromeExtensions();
    paintReadonlyEnv();

    cleanSerialized = serializeCurrentDraft();
    isDirty = false;
    syncTopbar();
  };

  const loadSettings = async () => {
    try {
      const data = await api.getSettings();
      if (disposed) return;
      if (!data?.settings || typeof data.settings !== 'object' || Array.isArray(data.settings)) {
        throw new Error(t('st.loadFail'));
      }
      loadedSnapshot = JSON.parse(JSON.stringify(data));
      applySettingsSnapshot(data, { persistGlobal: true });
    } catch (err) {
      if (!disposed) showToast(err.message || t('st.loadFail'), 'err');
    }
  };

  const switchToSubTab = (tabName) => {
    applyActiveSubTab(tabName, { syncUrl: true });
  };

  const handleSaveSettings = async () => {
    if (!loadedSnapshot || saving || fontMutationPending()) return;
    if (extInput.value.trim()) {
      if (!commitExtensionInput(true)) {
        switchToSubTab('extensions');
        return;
      }
    }

    if (!Number.isInteger(uiRadius) || uiRadius < MIN_UI_RADIUS || uiRadius > MAX_UI_RADIUS) {
      switchToSubTab('basic');
      showToast(t('st.errRadius'), 'warn');
      radiusSlider.focus();
      return;
    }

    const parsedMaxActive = maxActiveInput.valueAsNumber;
    if (!Number.isInteger(parsedMaxActive) || parsedMaxActive < 1 || parsedMaxActive > 16) {
      switchToSubTab('basic');
      showToast(t('st.errMaxBrowsers'), 'warn');
      maxActiveInput.focus();
      return;
    }

    const idleTimeoutMin = idleMinInput.valueAsNumber;
    if (!Number.isInteger(idleTimeoutMin) || idleTimeoutMin < 0 || idleTimeoutMin > 1440) {
      switchToSubTab('basic');
      showToast(t('st.errIdleSleep'), 'warn');
      idleMinInput.focus();
      return;
    }

    const parsedKeepMax = keepMaxInput.valueAsNumber;
    if (!Number.isInteger(parsedKeepMax) || parsedKeepMax < 1 || parsedKeepMax > 1440) {
      switchToSubTab('basic');
      showToast(t('st.errKeepMax'), 'warn');
      keepMaxInput.focus();
      return;
    }

    const parsedGrace = graceSecInput.valueAsNumber;
    if (!Number.isInteger(parsedGrace) || parsedGrace < 0 || parsedGrace > 3600) {
      switchToSubTab('basic');
      showToast(t('st.errGrace'), 'warn');
      graceSecInput.focus();
      return;
    }

    const streamForm = readStreamForm();
    if (!Number.isInteger(streamForm.framerate) || streamForm.framerate < 8 || streamForm.framerate > 60) {
      switchToSubTab('stream');
      showToast(t('st.errFps'), 'warn');
      streamFpsInput.focus();
      return;
    }
    if (!Number.isInteger(streamForm.videoCrf) || streamForm.videoCrf < 5 || streamForm.videoCrf > 50) {
      switchToSubTab('stream');
      showToast(t('st.errCrf'), 'warn');
      streamCrfInput.focus();
      return;
    }
    if (!Number.isInteger(streamForm.paintOverCrf) || streamForm.paintOverCrf < 5 || streamForm.paintOverCrf > 50) {
      switchToSubTab('stream');
      showToast(t('st.errPaintCrf'), 'warn');
      streamPoCrfInput.focus();
      return;
    }
    if (!Number.isInteger(streamForm.videoBitrateMbps) || streamForm.videoBitrateMbps < 1 || streamForm.videoBitrateMbps > 100) {
      switchToSubTab('stream');
      showToast(t('st.errMaxBitrate'), 'warn');
      streamBitrateInput.focus();
      return;
    }
    if (!Number.isInteger(streamForm.audioBitrateKbps) || streamForm.audioBitrateKbps < 32 || streamForm.audioBitrateKbps > 320) {
      switchToSubTab('stream');
      showToast(t('st.errAudioBitrate'), 'warn');
      streamAudioInput.focus();
      return;
    }

    const parsedConc = probeConcInput.valueAsNumber;
    if (!Number.isInteger(parsedConc) || parsedConc < 1 || parsedConc > 32) {
      switchToSubTab('security');
      showToast(t('st.errProbeMax'), 'warn');
      probeConcInput.focus();
      return;
    }

    const payload = {
      uiLang,
      uiRadius,
      maxActiveBrowsers: parsedMaxActive,
      defaultUiMode,
      immersiveMethod: normalizeImmersiveMethod(immersiveMethod),
      newTabMediaPolicy: normalizeNewTabMediaPolicy(newTabMediaPolicy),
      scrollbarStyle: normalizeScrollbarStyle(scrollbarStyle),
      fontFallback: normalizeFontFallback(fontFallback),
      fontLatinFallback: normalizeFontLatinFallback(fontLatinFallback),
      fontMonoFallback: normalizeFontMonoFallback(fontMonoFallback),
      idleTimeoutMin,
      autoSleepDisabled: idleTimeoutMin === 0,
      disconnectGraceSec: parsedGrace,
      keepAliveMaxMin: parsedKeepMax,
      allowPrivateUrls,
      allowNotifications,
      singleTabMode,
      standaloneLoginEnabled,
      immersiveShellDisabled: defaultUiMode !== 'immersive',
      hideSelkiesSidebar: !showSelkiesSidebar,
      mobileAutoAdapt,
      probeMaxConcurrency: parsedConc,
      stream: {
        preset: detectStreamPreset(streamForm),
        ...streamForm,
      },
      chromeSync: {
        configured: true,
        ...chromeSync,
      },
      chromeExtensions: {
        configured: true,
        items: chromeExtensions.map((it) => ({
          id: it.id,
          name: it.name || '',
          note: it.note || '',
          enabled: Boolean(it.enabled),
          builtin: Boolean(it.builtin || it.id === ADGUARD_EXTENSION_ID),
          ...(it.updateUrl ? { updateUrl: it.updateUrl } : {}),
        })),
      },
    };

    saving = true;
    syncTopbar();
    try {
      const res = await api.saveSettings(payload);
      if (!res?.settings || typeof res.settings !== 'object' || Array.isArray(res.settings)) {
        throw new Error(t('st.saveFail'));
      }
      const savedStream = res.settings.stream;
      if (savedStream && typeof savedStream.revision === 'number' && savedStream.revision !== lastStreamRevision) {
        lastStreamRevision = savedStream.revision;
        try {
          localStorage.setItem('ange_chrome_stream_updated', String(savedStream.revision));
        } catch (_) {}
      }
      if (disposed) return;
      saving = false;
      loadedSnapshot.settings = res.settings;
      applySettingsSnapshot(loadedSnapshot, { persistGlobal: true });
      if (res && Number(res.activeAffectedCount) > 0 && (res.scrollbarStyleChanged || res.fontFallbackChanged)) {
        showToast(t('st.savedActiveNoticeToast', { n: res.activeAffectedCount }), 'ok');
      } else {
        showToast(t('st.savedToast'), 'ok');
      }
    } catch (err) {
      if (disposed) return;
      saving = false;
      syncTopbar();
      paintFontCustomCard();
      showToast(err.message || t('st.saveFail'), 'err');
    }
  };

  container.querySelector('#st-pwd-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const cur = curPwd.input.value;
    const next = newPwd.input.value;
    if (!cur) {
      showToast(t('st.enterCurPwdWarn'), 'warn');
      curPwd.input.focus();
      return;
    }
    if (!validNewPasswordLength(next)) {
      showToast(t('st.newPwdMinWarn'), 'warn');
      newPwd.input.focus();
      return;
    }
    try {
      await api.changePassword(cur, next);
      curPwd.reset();
      newPwd.reset();
      showToast(t('st.pwdUpdatedToast'), 'ok');
    } catch (err) {
      showToast(err.message || t('st.pwdUpdateFail'), 'err');
    }
  });

  applyActiveSubTab(activeSubTab, { syncUrl: true });
  refreshLocalizedDOM();
  loadSettings();
  loadFontsInventory();

  return () => {
    disposed = true;
    if (typeof restoreSavedGlobalUIPrefs === 'function') {
      restoreSavedGlobalUIPrefs({ silentLang: true });
    }
  };
}
