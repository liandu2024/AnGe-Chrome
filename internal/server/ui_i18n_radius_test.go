package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/store"
	"ange-chrome/internal/testpipe"
)

func TestAdminBootstrapSettingsRoundTripAndTemplateUIAttrInjection(t *testing.T) {
	dataDir := t.TempDir()
	cfg := &config.Config{
		Listen:              ":0",
		DataDir:             dataDir,
		Driver:              config.DriverSelkies,
		DockerAddr:          "unix:///var/run/docker-proxy/docker.sock",
		DockerAPIVersion:    "v1.45",
		TargetContainer:     "ange-chrome-browser",
		UpstreamAddr:        "127.0.0.1:3000",
		CDPAddr:             "127.0.0.1:9222",
		IdleTimeout:         15 * time.Minute,
		DisconnectGrace:     60 * time.Second,
		StopTimeout:         10 * time.Second,
		WakingTimeout:       5 * time.Second,
		SessionTTL:          time.Hour,
		KeepAliveMaxMin:     180,
		AllowPrivateURLs:    true,
		ProbeMaxConcurrency: 2,
		TrustProxy:          true,
		InsecureCookie:      true,
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		t.Fatalf("store.NewFromConfig: %v", err)
	}
	defer st.Close()

	ctrl := &fakeTabController{
		tabs: []cdp.TabInfo{{ID: "blank_0", URL: "about:blank", Title: "about:blank"}},
	}
	drv := fakeShellDriver{}
	mgr := lifecycle.NewManager(&fakeShellDocker{running: true}, drv, ctrl, lifecycle.Options{
		TargetContainer: cfg.TargetContainer,
		IdleTimeout:     cfg.IdleTimeout,
		DisconnectGrace: cfg.DisconnectGrace,
		StopTimeout:     cfg.StopTimeout,
		WakingTimeout:   cfg.WakingTimeout,
		KeepAliveMaxMin: cfg.KeepAliveMaxMin,
		ProbeInterval:   5 * time.Millisecond,
		IdleCheckTick:   time.Hour,
	})
	defer mgr.Close()
	if err := mgr.EnsureAwake(context.Background(), "", ""); err != nil {
		t.Fatalf("EnsureAwake: %v", err)
	}

	px, err := proxy.New(drv, proxy.Hooks{})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv, err := New(Dependencies{
		Config:    cfg,
		Driver:    drv,
		Lifecycle: mgr,
		Proxy:     px,
		CDP:       ctrl,
		Store:     st,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	gw := testpipe.NewServer(srv)
	defer gw.Close()
	cli := gw.Client()

	doReq := func(method, path string, cookies []*http.Cookie, csrf bool, payload any) (*http.Response, []byte) {
		t.Helper()
		var bodyReader io.Reader
		if payload != nil {
			switch v := payload.(type) {
			case []byte:
				bodyReader = bytes.NewReader(v)
			case string:
				bodyReader = strings.NewReader(v)
			default:
				raw, mErr := json.Marshal(payload)
				if mErr != nil {
					t.Fatalf("Marshal payload: %v", mErr)
				}
				bodyReader = bytes.NewReader(raw)
			}
		}
		req, rErr := http.NewRequest(method, gw.BaseURL+path, bodyReader)
		if rErr != nil {
			t.Fatalf("NewRequest: %v", rErr)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if csrf {
			req.Header.Set(AdminCSRFHeader, "1")
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		resp, dErr := cli.Do(req)
		if dErr != nil {
			t.Fatalf("%s %s: %v", method, path, dErr)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, b
	}

	// 1. Pre-login / pre-setup GET /admin/api/bootstrap exposes default uiLang="auto" and uiRadius=16
	bootResp1, bootBytes1 := doReq(http.MethodGet, "/admin/api/bootstrap", nil, false, nil)
	if bootResp1.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap #1 status=%d body=%s", bootResp1.StatusCode, bootBytes1)
	}
	var boot1 struct {
		UILang   string `json:"uiLang"`
		UIRadius int    `json:"uiRadius"`
	}
	if err := json.Unmarshal(bootBytes1, &boot1); err != nil {
		t.Fatalf("decode bootstrap #1: %v", err)
	}
	if boot1.UILang != "auto" || boot1.UIRadius != 16 {
		t.Fatalf("initial bootstrap UI prefs = (%q, %d), want (\"auto\", 16)", boot1.UILang, boot1.UIRadius)
	}

	// Setup admin session
	setupResp, setupBytes := doReq(http.MethodPost, "/admin/api/setup", nil, true, map[string]string{
		"password": "UI-I18n-Radius-Admin-2026!",
	})
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("setup failed: %d %s", setupResp.StatusCode, setupBytes)
	}
	adminCookies := setupResp.Cookies()

	// Issue a desktop session cookie so we can inspect /waking, /error, and /@ HTML output
	recSess := httptest.NewRecorder()
	_, _ = srv.sess.IssueCookie(recSess, httptest.NewRequest(http.MethodGet, "/", nil), "u1")
	desktopCookies := recSess.Result().Cookies()
	var hasSessCookie bool
	for _, ck := range desktopCookies {
		if ck.Name == auth.CookieName {
			hasSessCookie = true
		}
	}
	if !hasSessCookie {
		t.Fatal("expected desktop session cookie")
	}

	// 2. PUT /admin/api/settings with explicit uiLang="zh-TW", uiRadius=0, standaloneLoginEnabled=true
	getSetResp, getSetBytes := doReq(http.MethodGet, "/admin/api/settings", adminCookies, false, nil)
	if getSetResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/api/settings status=%d body=%s", getSetResp.StatusCode, getSetBytes)
	}
	var getSetPayload struct {
		Settings store.RuntimeSettings `json:"settings"`
	}
	if err := json.Unmarshal(getSetBytes, &getSetPayload); err != nil {
		t.Fatalf("decode GET /admin/api/settings: %v", err)
	}
	if getSetPayload.Settings.UILang != "auto" || getSetPayload.Settings.UIRadius != 16 {
		t.Fatalf("initial GET /admin/api/settings = (%q, %d), want (\"auto\", 16)", getSetPayload.Settings.UILang, getSetPayload.Settings.UIRadius)
	}

	rawSettingsMap := make(map[string]any)
	curJSON, _ := json.Marshal(getSetPayload.Settings)
	_ = json.Unmarshal(curJSON, &rawSettingsMap)
	rawSettingsMap["standaloneLoginEnabled"] = true
	rawSettingsMap["uiLang"] = "zh-TW"
	rawSettingsMap["uiRadius"] = 0

	putZeroResp, putZeroBytes := doReq(http.MethodPut, "/admin/api/settings", adminCookies, true, rawSettingsMap)
	if putZeroResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings (zh-TW, 0px) status=%d body=%s", putZeroResp.StatusCode, putZeroBytes)
	}

	// Verify unauthenticated GET /admin/api/bootstrap immediately reflects ("zh-TW", 0)
	_, bootBytes2 := doReq(http.MethodGet, "/admin/api/bootstrap", nil, false, nil)
	var boot2 struct {
		UILang   string `json:"uiLang"`
		UIRadius int    `json:"uiRadius"`
	}
	_ = json.Unmarshal(bootBytes2, &boot2)
	if boot2.UILang != "zh-TW" || boot2.UIRadius != 0 {
		t.Fatalf("unauthenticated bootstrap after PUT (0px) = (%q, %d), want (\"zh-TW\", 0)", boot2.UILang, boot2.UIRadius)
	}

	// Verify GET /admin/api/settings round-trips uiLang="zh-TW" and uiRadius=0
	_, getZeroBytes := doReq(http.MethodGet, "/admin/api/settings", adminCookies, false, nil)
	var getZeroPayload struct {
		Settings store.RuntimeSettings `json:"settings"`
	}
	_ = json.Unmarshal(getZeroBytes, &getZeroPayload)
	if getZeroPayload.Settings.UILang != "zh-TW" || getZeroPayload.Settings.UIRadius != 0 {
		t.Fatalf("GET /admin/api/settings after 0px save = (%q, %d), want (\"zh-TW\", 0)", getZeroPayload.Settings.UILang, getZeroPayload.Settings.UIRadius)
	}

	// 3. Verify standalone HTML pages (/login, /waking, /error, /@) inject data-ui-lang="zh-TW", data-ui-radius="0", style="--ui-radius:0px"
	for _, page := range []struct {
		path       string
		cookies    []*http.Cookie
		wantStatus int
	}{
		{"/login", nil, http.StatusOK},
		{"/waking", desktopCookies, http.StatusOK},
		{"/error", desktopCookies, http.StatusOK},
		{"/@", desktopCookies, http.StatusOK},
	} {
		resp, body := doReq(http.MethodGet, page.path, page.cookies, false, nil)
		if resp.StatusCode != page.wantStatus {
			t.Fatalf("GET %s status=%d, want %d", page.path, resp.StatusCode, page.wantStatus)
		}
		html := string(body)
		for _, attr := range []string{
			`data-ui-lang="zh-TW"`,
			`data-ui-radius="0"`,
			`style="--ui-radius:0px"`,
			`lang="zh-TW"`,
		} {
			if !strings.Contains(html, attr) {
				t.Fatalf("GET %s missing injected UI attribute %s in <html>", page.path, attr)
			}
		}
	}

	// 4. Update to uiLang="en", uiRadius=24 and verify live update + validation rejection on invalid values
	rawSettingsMap["uiLang"] = "en"
	rawSettingsMap["uiRadius"] = 24
	put24Resp, put24Bytes := doReq(http.MethodPut, "/admin/api/settings", adminCookies, true, rawSettingsMap)
	if put24Resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /admin/api/settings (en, 24px) failed: %d %s", put24Resp.StatusCode, put24Bytes)
	}
	_, loginBytes24 := doReq(http.MethodGet, "/login", nil, false, nil)
	for _, attr := range []string{`data-ui-lang="en"`, `data-ui-radius="24"`, `style="--ui-radius:24px"`, `lang="en"`} {
		if !strings.Contains(string(loginBytes24), attr) {
			t.Fatalf("GET /login after (en, 24px) missing %s", attr)
		}
	}

	// Out-of-bounds uiRadius=30 & invalid uiLang="ja" must return 400 Bad Request
	rawSettingsMap["uiRadius"] = 30
	badRadResp, _ := doReq(http.MethodPut, "/admin/api/settings", adminCookies, true, rawSettingsMap)
	if badRadResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for uiRadius=30, got %d", badRadResp.StatusCode)
	}
	rawSettingsMap["uiRadius"] = 24
	rawSettingsMap["uiLang"] = "ja"
	badLangResp, _ := doReq(http.MethodPut, "/admin/api/settings", adminCookies, true, rawSettingsMap)
	if badLangResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for uiLang=ja, got %d", badLangResp.StatusCode)
	}
}

func TestAdminI18nModuleResolutionDictionaryParityAndShellTrilingualInNode(t *testing.T) {
	nodeBin := findNodeBinaryForTest()
	if nodeBin == "" {
		t.Skip("node binary not found")
	}

	i18nAbs, err := filepath.Abs(filepath.Join("..", "web", "admin", "i18n.js"))
	if err != nil {
		t.Fatalf("filepath.Abs(i18n.js): %v", err)
	}
	shellRaw, err := os.ReadFile(filepath.Join("..", "web", "templates", "shell.html"))
	if err != nil {
		t.Fatalf("ReadFile(shell.html): %v", err)
	}
	shellStr := string(shellRaw)
	sStart := strings.Index(shellStr, "<script>")
	sEnd := strings.LastIndex(shellStr, "</script>")
	if sStart < 0 || sEnd <= sStart {
		t.Fatal("failed to extract inline <script> from shell.html")
	}
	shellJS := shellStr[sStart+len("<script>") : sEnd]
	shellJSJSON, _ := json.Marshal(shellJS)

	script := `
import assert from 'node:assert';
import vm from 'node:vm';
import { pathToFileURL } from 'node:url';

const i18n = await import(pathToFileURL(process.env.I18N_JS_PATH).href);

// 1. Exact resolveEffectiveLang matrix (auto -> zh-CN / zh-TW / en, fallback 'en')
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['zh-CN', 'en-US']), 'zh-CN');
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['zh-SG']), 'zh-CN');
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['zh-Hans-CN']), 'zh-CN');
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['zh']), 'zh-CN');
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['zh-TW', 'en-US']), 'zh-TW');
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['zh-HK']), 'zh-TW');
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['zh-MO']), 'zh-TW');
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['zh-Hant-HK']), 'zh-TW');
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['en-US', 'zh-CN']), 'en');
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['en-GB']), 'en');
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['ja-JP', 'zh-TW']), 'zh-TW', 'must pick first matching language in navigator.languages');
assert.strictEqual(i18n.resolveEffectiveLang('auto', ['ja-JP', 'fr-FR', 'de-DE']), 'en', 'unmatched languages must fall back to en');
assert.strictEqual(i18n.resolveEffectiveLang('auto', []), 'en', 'empty languages list must fall back to en');
assert.strictEqual(i18n.resolveEffectiveLang('', null), 'en', 'empty mode + null languages must fall back to en');

// Explicit language modes always override navigator.languages
assert.strictEqual(i18n.resolveEffectiveLang('zh-CN', ['en-US']), 'zh-CN');
assert.strictEqual(i18n.resolveEffectiveLang('zh-TW', ['en-US']), 'zh-TW');
assert.strictEqual(i18n.resolveEffectiveLang('en', ['zh-CN']), 'en');

// 2. Verify 100% key-set parity and non-empty values across zh-CN, zh-TW, and en
const zhCN = i18n.MESSAGES['zh-CN'];
const zhTW = i18n.MESSAGES['zh-TW'];
const en = i18n.MESSAGES.en;
const keysCN = Object.keys(zhCN).sort();
const keysTW = Object.keys(zhTW).sort();
const keysEN = Object.keys(en).sort();

assert.ok(keysCN.length >= 600, 'expected >= 600 dictionary keys, got ' + keysCN.length);
assert.deepStrictEqual(keysTW, keysCN, 'zh-TW keys must 100% match zh-CN keys');
assert.deepStrictEqual(keysEN, keysCN, 'en keys must 100% match zh-CN keys');

for (const k of keysCN) {
  assert.ok(typeof zhCN[k] === 'string' && zhCN[k].trim().length > 0, 'empty zh-CN value for ' + k);
  assert.ok(typeof zhTW[k] === 'string' && zhTW[k].trim().length > 0, 'empty zh-TW value for ' + k);
  assert.ok(typeof en[k] === 'string' && en[k].trim().length > 0, 'empty en value for ' + k);
  // Apart from the self-label buttons '简体中文' / '繁體中文' in st.langZhCN / st.langZhTW, English dictionary must contain zero CJK characters!
  if (k !== 'st.langZhCN' && k !== 'st.langZhTW') {
    assert.ok(!/[\u4e00-\u9fff]/.test(en[k]), 'English entry ' + k + ' contains CJK text: ' + en[k]);
  }
}

// 3. Verify live switching, placeholder interpolation, and policy badge translation
const events = [];
const unsub = i18n.onLangChange((info) => events.push(info));
i18n.setLangMode('en', false);
assert.strictEqual(i18n.getLangMode(), 'en');
assert.strictEqual(i18n.getResolvedLang(), 'en');
assert.strictEqual(i18n.t('st.appearanceCardTitle'), 'Appearance & Language');
assert.strictEqual(i18n.t('side.poolStatus', { active: 2, max: 6, conns: 3 }), 'Running 2/6 · 3 conn');
assert.strictEqual(i18n.translatePolicyBadge('隐栏:应用窗口'), 'Bar: App Window');
assert.strictEqual(i18n.translatePolicyBadge('插件:2项'), 'Extensions: 2');

assert.strictEqual(i18n.translatePolicyBadge('滚动条:悬浮'), 'Scrollbar: Overlay');
assert.strictEqual(i18n.translatePolicyBadge('滚动条:经典'), 'Scrollbar: Classic');

i18n.setLangMode('zh-TW', false);
assert.strictEqual(i18n.getResolvedLang(), 'zh-TW');
assert.strictEqual(i18n.t('st.appearanceCardTitle'), '介面與外觀');
assert.strictEqual(i18n.translatePolicyBadge('隐栏:应用窗口'), '隱欄:應用視窗');
assert.strictEqual(i18n.translatePolicyBadge('插件:已停用'), '套件:已停用');
assert.strictEqual(i18n.translatePolicyBadge('滚动条:悬浮'), '捲軸:懸浮');
assert.strictEqual(i18n.translatePolicyBadge('滚动条:经典'), '捲軸:經典');

i18n.setLangMode('en', false);
assert.ok(i18n.t('st.fontDropzoneText').includes('128 MB') && !i18n.t('st.fontDropzoneText').includes('64 MB'));
assert.ok(i18n.t('st.fontUploadSizeWarn', { name: 'Kaiti.ttc' }).includes('128 MB'));
assert.ok(i18n.t('st.fontSourceCopyCmdHint', { cmd: 'open -R PingFang.ttc' }).includes('open -R PingFang.ttc'));
assert.ok(i18n.t('st.fontSourceCopiedCmdToast').includes('Terminal'));

i18n.setLangMode('zh-TW', false);
assert.ok(i18n.t('st.fontDropzoneText').includes('128 MB'));
assert.ok(i18n.t('st.fontUploadSizeWarn', { name: 'Kaiti.ttc' }).includes('128 MB'));
assert.ok(i18n.t('st.fontSourceCopiedCmdToast').includes('Finder'));

i18n.setLangMode('zh-CN', false);
assert.strictEqual(i18n.getResolvedLang(), 'zh-CN');
assert.strictEqual(i18n.t('st.appearanceCardTitle'), '界面与外观');
assert.ok(i18n.t('st.fontDropzoneText').includes('128 MB') && !i18n.t('st.fontDropzoneText').includes('64 MB'));
assert.ok(i18n.t('st.fontUploadSizeWarn', { name: 'PingFang.ttc' }).includes('128 MB'));
assert.ok(i18n.t('st.fontSourceCopiedCmdToast').includes('已复制定位命令'));
assert.ok(events.length >= 2, 'expected onLangChange notifications on language mode switches');
unsub();

// 4. Verify shell.html trilingual runtime (zh-CN, zh-TW, en, and auto fallback en on ja-JP)
const shellInlineJS = ` + string(shellJSJSON) + `;
function bootShellLang(uiLangAttr, navLangs) {
  const els = {};
  const launcherChildren = {
    '.launcher-badge': { textContent: '' },
    '.launcher-submit': { textContent: '' },
    '.launcher-links > span': { textContent: '' },
    '[data-nav="chrome://extensions"]': { textContent: '' },
    '[data-nav="chrome://settings"]': { textContent: '' },
    'a[href="/admin"]': { textContent: '' },
  };
  const makeEl = (id) => ({
    id,
    value: '',
    placeholder: '',
    textContent: id === 'boot-label' ? '正在连接云浏览器' : '',
    src: id === 'stream-frame' ? 'about:blank' : '',
    style: { top: '', height: '' },
    classList: { _s: new Set(), add(c) { this._s.add(c); }, remove(c) { this._s.delete(c); }, toggle() {}, contains(c) { return this._s.has(c); } },
    getAttribute: (a) => (a === 'data-ui-lang' ? uiLangAttr : (a === 'href' ? '/brand/logo.svg' : '')),
    setAttribute: function(a, v) { if (a === 'placeholder') this.placeholder = v; },
    querySelector: (sel) => (id === 'launcher-overlay' ? (launcherChildren[sel] || null) : null),
    addEventListener: () => {},
    focus: () => {},
    contentWindow: { postMessage: () => {}, open: () => null },
    parentNode: { replaceChild: () => {} },
  });
  ['dynamic-favicon','stream-frame','boot-overlay','boot-label','launcher-overlay','launcher-form','launcher-input','toast-bar','toast-text'].forEach((id) => {
    els[id] = makeEl(id);
  });
  const htmlEl = makeEl('html');
  htmlEl.lang = 'zh-CN';
  const ctx = {
    console, setTimeout, clearTimeout, URL,
    Blob: class { constructor(p) { this.raw = p.join(''); } },
    EventSource: class { addEventListener() {} close() {} },
    sessionStorage: { getItem: () => null, setItem: () => {}, removeItem: () => {} },
    history: { state: null, replaceState() {}, pushState() {} },
    navigator: { userAgent: 'Mozilla/5.0', platform: 'MacIntel', maxTouchPoints: 0, languages: navLangs, language: navLangs[0] || '', sendBeacon: () => true },
    document: {
      title: 'AnGe-Chrome',
      visibilityState: 'visible',
      head: { appendChild: () => {} },
      documentElement: htmlEl,
      getElementById: (id) => els[id] || makeEl(id),
      createElement: (t) => makeEl(t),
      querySelectorAll: () => [],
      addEventListener: () => {},
    },
    fetch: () => new Promise(() => {}), // keep boot() suspended on connecting state so we inspect initial localized boot-label
  };
  ctx.window = {
    location: { origin: ['https:', '', 'host.local'].join('/'), pathname: '/@', search: '', hash: '' },
    innerHeight: 1080, devicePixelRatio: 2, open: () => null, close: () => {}, addEventListener: () => {},
  };
  vm.runInNewContext(shellInlineJS, ctx);
  return {
    bootText: els['boot-label'].textContent,
    badge: launcherChildren['.launcher-badge'].textContent,
    launcherBtn: launcherChildren['.launcher-submit'].textContent,
    lang: htmlEl.lang,
  };
}

const sCN = bootShellLang('zh-CN', ['en-US']);
assert.strictEqual(sCN.bootText, '正在连接云浏览器');
assert.strictEqual(sCN.badge, '纯净无栏模式');
assert.strictEqual(sCN.launcherBtn, '前往');

const sTW = bootShellLang('zh-TW', ['en-US']);
assert.strictEqual(sTW.bootText, '正在連線雲端瀏覽器');
assert.strictEqual(sTW.badge, '純淨無欄模式');
assert.strictEqual(sTW.launcherBtn, '前往');

const sEN = bootShellLang('en', ['zh-CN']);
assert.strictEqual(sEN.bootText, 'Connecting to cloud browser');
assert.strictEqual(sEN.badge, 'Chromeless Mode');
assert.strictEqual(sEN.launcherBtn, 'Go');

const sAutoFallback = bootShellLang('auto', ['ja-JP', 'fr-FR']);
assert.strictEqual(sAutoFallback.bootText, 'Connecting to cloud browser');
assert.strictEqual(sAutoFallback.badge, 'Chromeless Mode');
assert.strictEqual(sAutoFallback.lang, 'en');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	cmd.Env = append(os.Environ(), "I18N_JS_PATH="+i18nAbs)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("Node i18n & shell trilingual verification failed: %v\n%s", runErr, string(out))
	}
}

func TestAdminCSSAndViewsProportionalRadiusZeroHardcodedBorderRadius(t *testing.T) {
	adminDir := filepath.Join("..", "web", "admin")
	cssBytes, err := os.ReadFile(filepath.Join(adminDir, "admin.css"))
	if err != nil {
		t.Fatalf("ReadFile(admin.css): %v", err)
	}
	cssRaw := string(cssBytes)

	// 1. Verify :root defines --ui-radius: 16px and proportional tokens --r-xl/lg/md/sm/xs/pill
	for _, token := range []string{
		"--ui-radius: 16px;",
		"--r-xl: calc(var(--ui-radius) * 1.125);",
		"--r-lg: var(--ui-radius);",
		"--r-md: calc(var(--ui-radius) * 0.75);",
		"--r-sm: calc(var(--ui-radius) * 0.5625);",
		"--r-xs: calc(var(--ui-radius) * 0.375);",
		"--r-pill: calc(var(--ui-radius) * 2);",
	} {
		if !strings.Contains(cssRaw, token) {
			t.Fatalf("admin.css missing proportional radius token definition %q", token)
		}
	}

	// Strip /* ... */ comments before scanning all border-radius declarations
	commentRe := regexp.MustCompile(`/\*[\s\S]*?\*/`)
	cssClean := commentRe.ReplaceAllString(cssRaw, "")
	brRe := regexp.MustCompile(`border-radius\s*:\s*([^;\}]+)`)
	matches := brRe.FindAllStringSubmatch(cssClean, -1)
	if len(matches) < 45 {
		t.Fatalf("expected >= 45 border-radius rules in admin.css, found %d", len(matches))
	}
	for _, m := range matches {
		val := strings.TrimSpace(m[1])
		// Allowed values: var(--r-...) / calc(...var(--r-...)...), 50% (geometric dots/radios), or 0 / 0px
		if strings.Contains(val, "var(--r-") || strings.Contains(val, "var(--ui-radius") {
			continue
		}
		if val == "50%" || val == "0" || val == "0px" {
			continue
		}
		t.Fatalf("admin.css contains hardcoded non-token border-radius: %q (rule %q)", val, m[0])
	}

	// 2. Verify all admin JS files contain ZERO hardcoded pixel border-radius (e.g. border-radius: 7px / 8px / 999px)
	hardcodedJSRadiusRe := regexp.MustCompile(`border-radius\s*:\s*[1-9][0-9]*px`)
	jsFiles := []string{
		"app.js",
		"api.js",
		"i18n.js",
		"icons.js",
		filepath.Join("views", "overview.js"),
		filepath.Join("views", "keys.js"),
		filepath.Join("views", "probe.js"),
		filepath.Join("views", "settings.js"),
		filepath.Join("views", "audit.js"),
		filepath.Join("views", "about.js"),
	}
	for _, rel := range jsFiles {
		b, rErr := os.ReadFile(filepath.Join(adminDir, rel))
		if rErr != nil {
			t.Fatalf("ReadFile(%s): %v", rel, rErr)
		}
		if loc := hardcodedJSRadiusRe.FindString(string(b)); loc != "" {
			t.Fatalf("%s contains hardcoded pixel border-radius %q; must use var(--r-*)", rel, loc)
		}
	}

	// 3. Verify index.html first-paint synchronous radius & lang sync and settings.js Appearance & Language card
	idxBytes, err := os.ReadFile(filepath.Join(adminDir, "index.html"))
	if err != nil {
		t.Fatalf("ReadFile(index.html): %v", err)
	}
	idxSrc := string(idxBytes)
	for _, wantIdx := range []string{
		"ange_chrome_admin_radius",
		"--ui-radius",
		"ange_chrome_admin_lang",
	} {
		if !strings.Contains(idxSrc, wantIdx) {
			t.Fatalf("index.html missing zero-flash sync token %q", wantIdx)
		}
	}

	settingsBytes, err := os.ReadFile(filepath.Join(adminDir, "views", "settings.js"))
	if err != nil {
		t.Fatalf("ReadFile(settings.js): %v", err)
	}
	settingsSrc := string(settingsBytes)
	for _, wantSt := range []string{
		`id="st-appearance-card"`,
		`id="st-ui-lang-seg"`,
		`data-uilang="auto"`,
		`data-uilang="zh-CN"`,
		`data-uilang="zh-TW"`,
		`data-uilang="en"`,
		`id="st-ui-radius-slider"`,
		`min="0"`,
		`max="28"`,
		`step="2"`,
		`id="st-ui-radius-val"`,
		`id="st-ui-radius-presets"`,
		`RADIUS_PRESETS = [0, 8, 12, 16, 20, 24]`,
		`applyGlobalRadius(`,
		`commitGlobalUIPrefs(`,
		`restoreSavedGlobalUIPrefs(`,
	} {
		if !strings.Contains(settingsSrc, wantSt) {
			t.Fatalf("views/settings.js missing Appearance & Language card token %q", wantSt)
		}
	}
	// Verify #st-appearance-card is placed at the TOP of the general sub-tab (before pool/browser cards)
	appearPos := strings.Index(settingsSrc, `id="st-appearance-card"`)
	generalEndPos := strings.Index(settingsSrc, `id="st-max-active"`)
	if appearPos < 0 || generalEndPos <= appearPos {
		t.Fatalf("expected #st-appearance-card (%d) to appear at top of general sub-tab before #st-max-active (%d)", appearPos, generalEndPos)
	}

	// 4. Verify standalone HTML templates also define --ui-radius: 16px
	for _, tmpl := range []string{"login.html", "waking.html", "error.html", "shell.html"} {
		tb, tErr := os.ReadFile(filepath.Join("..", "web", "templates", tmpl))
		if tErr != nil {
			t.Fatalf("ReadFile(%s): %v", tmpl, tErr)
		}
		if !strings.Contains(string(tb), "--ui-radius") {
			t.Fatalf("templates/%s missing --ui-radius CSS variable support", tmpl)
		}
	}

	// 5. Verify Web Notifications switch in settings.js, per-key override block in keys.js, and i18n policy badge parity
	for _, wantNotifSt := range []string{
		`id="st-allow-notifications"`,
		`data-i18n="st.allowNotificationsName"`,
		`data-i18n="st.allowNotificationsDesc"`,
		`allowNotifications`,
	} {
		if !strings.Contains(settingsSrc, wantNotifSt) {
			t.Fatalf("views/settings.js missing web notifications token %q", wantNotifSt)
		}
	}
	keysBytes, err := os.ReadFile(filepath.Join(adminDir, "views", "keys.js"))
	if err != nil {
		t.Fatalf("ReadFile(keys.js): %v", err)
	}
	keysSrc := string(keysBytes)
	for _, wantNotifKey := range []string{
		`id="kp-block-notifications"`,
		`id="kp-allow-notifications"`,
		`data-mode-toggle="customNotifications"`,
		`payload.allowNotifications`,
	} {
		if !strings.Contains(keysSrc, wantNotifKey) {
			t.Fatalf("views/keys.js missing per-key web notifications token %q", wantNotifKey)
		}
	}
	i18nBytes, err := os.ReadFile(filepath.Join(adminDir, "i18n.js"))
	if err != nil {
		t.Fatalf("ReadFile(i18n.js): %v", err)
	}
	i18nSrc := string(i18nBytes)
	for _, wantI18n := range []string{
		"网站桌面通知",
		"網站桌面通知",
		"Web Notifications",
		"'通知:允许'",
		"'通知:禁用'",
		"Notifications: On",
		"Notifications: Off",
		"字体匹配与兜底",
		"字體比對與兜底",
		"Font Matching & Fallback",
		"'滚动条:悬浮'",
		"'滚动条:经典'",
		"Scrollbar: Overlay",
		"Scrollbar: Classic",
		"Win+R",
		"⌘+Shift+G",
	} {
		if !strings.Contains(i18nSrc, wantI18n) {
			t.Fatalf("i18n.js missing trilingual copy/badge %q", wantI18n)
		}
	}
}

func TestAdminRouteAndSettingsSubtabPersistenceAndFontSourceTrilingualESM(t *testing.T) {
	nodeBin := findNodeBinaryForTest()
	if nodeBin == "" {
		t.Skip("node binary not available")
	}
	adminDir := filepath.Join("..", "web", "admin")
	appAbs, err := filepath.Abs(filepath.Join(adminDir, "app.js"))
	if err != nil {
		t.Fatalf("filepath.Abs(app.js): %v", err)
	}
	settingsAbs, err := filepath.Abs(filepath.Join(adminDir, "views", "settings.js"))
	if err != nil {
		t.Fatalf("filepath.Abs(settings.js): %v", err)
	}
	aboutAbs, err := filepath.Abs(filepath.Join(adminDir, "views", "about.js"))
	if err != nil {
		t.Fatalf("filepath.Abs(about.js): %v", err)
	}
	i18nAbs, err := filepath.Abs(filepath.Join(adminDir, "i18n.js"))
	if err != nil {
		t.Fatalf("filepath.Abs(i18n.js): %v", err)
	}

	script := `
import assert from 'node:assert';
import { pathToFileURL } from 'node:url';

const i18n = await import(pathToFileURL(process.env.I18N_PATH).href);
const app = await import(pathToFileURL(process.env.APP_PATH).href);
const st = await import(pathToFileURL(process.env.SETTINGS_PATH).href);
const about = await import(pathToFileURL(process.env.ABOUT_PATH).href);

// 1. Trilingual dictionary parity across zh-CN, zh-TW, en
const keysCN = Object.keys(i18n.MESSAGES['zh-CN']).sort();
const keysTW = Object.keys(i18n.MESSAGES['zh-TW']).sort();
const keysEN = Object.keys(i18n.MESSAGES.en).sort();
assert.deepStrictEqual(keysCN, keysTW, 'zh-CN vs zh-TW key mismatch');
assert.deepStrictEqual(keysCN, keysEN, 'zh-CN vs en key mismatch');

// 2. Route parsing supports #/settings?fonts, #/about?updates, and redirects legacy #/settings?updates -> #/about?updates
assert.strictEqual(app.LAST_ROUTE_STORAGE_KEY, 'ange_chrome_admin_last_route');
assert.strictEqual(st.SETTINGS_SUBTAB_STORAGE_KEY, 'ange_chrome_admin_settings_subtab');
assert.strictEqual(about.ABOUT_SUBTAB_STORAGE_KEY, 'ange_chrome_admin_about_subtab');
assert.deepStrictEqual(app.parseHashRoute('#/settings?fonts'), { name: 'settings', param: 'fonts' });
assert.deepStrictEqual(app.parseHashRoute('#/settings/fonts'), { name: 'settings', param: 'fonts' });
assert.deepStrictEqual(app.parseHashRoute('#/settings?extensions'), { name: 'settings', param: 'extensions' });
assert.deepStrictEqual(app.parseHashRoute('#/settings?audit'), { name: 'audit', param: '' });
assert.deepStrictEqual(app.parseHashRoute('#/keys'), { name: 'keys', param: '' });
assert.strictEqual(app.formatRouteHash('settings', 'fonts'), '#/settings?fonts');
assert.strictEqual(app.formatRouteHash('keys', ''), '#/keys');

// 3. Verify Win+R and Cmd+Shift+G path copy toasts across locales
i18n.setLangMode('zh-CN');
assert.ok(i18n.t('st.fontSourceCopiedWinToast', { path: 'C:\\Windows\\Fonts\\' }).includes('Win+R'));
assert.ok(i18n.t('st.fontSourceCopiedMacToast', { path: '/System/Library/Fonts/' }).includes('⌘+Shift+G'));
i18n.setLangMode('zh-TW');
assert.ok(i18n.t('st.fontSourceCopiedWinToast', { path: 'C:\\Windows\\Fonts\\' }).includes('Win+R'));
assert.ok(i18n.t('st.fontSourceCopiedMacToast', { path: '/System/Library/Fonts/' }).includes('⌘+Shift+G'));
i18n.setLangMode('en');
assert.ok(i18n.t('st.fontSourceCopiedWinToast', { path: 'C:\\Windows\\Fonts\\' }).includes('Win+R'));
assert.ok(i18n.t('st.fontSourceCopiedMacToast', { path: '/System/Library/Fonts/' }).includes('⌘+Shift+G'));

// 4. Verify About dual sub-tab route (#/about?updates + redirect from #/settings?updates), apply button guard, and empty-container sync i18n copy across all 3 locales
assert.deepStrictEqual(app.parseHashRoute('#/about'), { name: 'about', param: '' });
assert.deepStrictEqual(app.parseHashRoute('#/about?about'), { name: 'about', param: 'about' });
assert.deepStrictEqual(app.parseHashRoute('#/about?updates'), { name: 'about', param: 'updates' });
assert.deepStrictEqual(app.parseHashRoute('#/about/updates'), { name: 'about', param: 'updates' });
assert.deepStrictEqual(app.parseHashRoute('#/settings?updates'), { name: 'about', param: 'updates' });
assert.deepStrictEqual(app.parseHashRoute('#/settings/updates'), { name: 'about', param: 'updates' });
assert.strictEqual(app.formatRouteHash('about', 'updates'), '#/about?updates');
assert.strictEqual(app.formatRouteHash('settings', 'updates'), '#/about?updates');

i18n.setLangMode('zh-CN');
assert.strictEqual(i18n.t('about.tabAbout'), '关于');
assert.strictEqual(i18n.t('about.tabUpdates'), '更新');
assert.strictEqual(i18n.t('side.openUpdatesHint'), '前往关于 · 更新查看版本与更新管理');
assert.strictEqual(i18n.t('st.updApplyAlreadyLatestHint'), '当前已是最新版本，无需更新');
assert.strictEqual(i18n.t('st.updApplyCheckFirstHint'), '请先点击「检查更新」确认是否有新版本');
assert.strictEqual(i18n.t('st.updWsNoneVal'), '暂无容器');
assert.strictEqual(i18n.t('st.updWsNoneSub'), '下次唤醒自动使用当前镜像');

i18n.setLangMode('zh-TW');
assert.strictEqual(i18n.t('about.tabAbout'), '關於');
assert.strictEqual(i18n.t('about.tabUpdates'), '更新');
assert.strictEqual(i18n.t('side.openUpdatesHint'), '前往關於 · 更新查看版本與更新管理');
assert.strictEqual(i18n.t('st.updApplyAlreadyLatestHint'), '目前為最新版本，無需更新');
assert.strictEqual(i18n.t('st.updApplyCheckFirstHint'), '請先點擊「檢查更新」確認是否有新版本');
assert.strictEqual(i18n.t('st.updWsNoneVal'), '暫無容器');
assert.strictEqual(i18n.t('st.updWsNoneSub'), '下次喚醒自動使用目前映像檔');

i18n.setLangMode('en');
assert.strictEqual(i18n.t('about.tabAbout'), 'About');
assert.strictEqual(i18n.t('about.tabUpdates'), 'Updates');
assert.strictEqual(i18n.t('side.openUpdatesHint'), 'Open About -> Updates for version and update management');
assert.strictEqual(i18n.t('st.updApplyAlreadyLatestHint'), 'Already on the latest version; no update needed');
assert.ok(i18n.t('st.updApplyCheckFirstHint').includes('Check for Updates'));
assert.strictEqual(i18n.t('st.updWsNoneVal'), 'No containers');
assert.ok(i18n.t('st.updWsNoneSub').includes('current image'));

const fs = await import('node:fs');
const aboutText = fs.readFileSync(process.env.ABOUT_PATH, 'utf8');
const settingsText = fs.readFileSync(process.env.SETTINGS_PATH, 'utf8');
const appText = fs.readFileSync(process.env.APP_PATH, 'utf8');

assert.ok(aboutText.includes('data-atab="about"'), 'about.js must include data-atab="about"');
assert.ok(aboutText.includes('data-atab="updates"'), 'about.js must include data-atab="updates"');
assert.ok(aboutText.includes('id="about-tab-upd-dot"'), 'about.js must include #about-tab-upd-dot');
assert.ok(aboutText.includes('api.getUpdateSettings('), 'about.js must read update policy via api.getUpdateSettings()');
assert.ok(aboutText.includes('api.saveUpdateSettings('), 'about.js must save update policy via api.saveUpdateSettings()');
assert.ok(aboutText.includes('!Boolean(chrome.updateAvailable)'), 'about.js must disable chromeApplyBtn when !chrome.updateAvailable');
assert.ok(aboutText.includes("t('st.updApplyAlreadyLatestHint')"), 'about.js must set already-latest title hint');
assert.ok(aboutText.includes("t('st.updApplyCheckFirstHint')"), 'about.js must set check-first title hint');
assert.ok(aboutText.includes("t('st.updWsNoneVal')"), 'about.js must render st.updWsNoneVal when wsTotal === 0');

assert.ok(settingsText.includes("['basic', 'extensions', 'fonts', 'stream', 'security']"), 'settings.js must keep exactly 5 sub-tabs');
assert.ok(!settingsText.includes('data-stab="updates"'), 'settings.js must not contain data-stab="updates"');
assert.ok(!settingsText.includes('data-spanel="updates"'), 'settings.js must not contain data-spanel="updates"');
assert.ok(!settingsText.includes('st-updates-chrome-card'), 'settings.js must not contain updates DOM');

assert.ok(appText.includes("navigateTo('about', 'updates')"), 'app.js side-ver-pill must navigate to about?updates');
assert.ok(!appText.includes("navigateTo('settings', 'updates')"), 'app.js must not navigate to settings?updates');

console.log('ADMIN_ROUTE_FONT_SOURCE_ESM_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	cmd.Env = append(os.Environ(), "I18N_PATH="+i18nAbs, "APP_PATH="+appAbs, "SETTINGS_PATH="+settingsAbs, "ABOUT_PATH="+aboutAbs)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil || !strings.Contains(string(out), "ADMIN_ROUTE_FONT_SOURCE_ESM_OK") {
		t.Fatalf("Node ESM route/subtab/font-source verification failed: %v\n%s", runErr, string(out))
	}
}

func TestAdminModalThreePartFlexClippingAndScrollableBodyLayout(t *testing.T) {
	adminDir := filepath.Join("..", "web", "admin")
	cssBytes, err := os.ReadFile(filepath.Join(adminDir, "admin.css"))
	if err != nil {
		t.Fatalf("ReadFile(admin.css): %v", err)
	}
	commentRe := regexp.MustCompile(`/\*[\s\S]*?\*/`)
	cssClean := commentRe.ReplaceAllString(string(cssBytes), "")

	extractRuleBlocks := func(selectorPattern string) []string {
		re := regexp.MustCompile(selectorPattern + `\s*\{([^}]*)\}`)
		matches := re.FindAllStringSubmatch(cssClean, -1)
		out := make([]string, 0, len(matches))
		for _, m := range matches {
			out = append(out, m[1])
		}
		return out
	}

	// 1. .modal-dialog must use three-part flex layout with overflow: hidden + border-radius: var(--r-xl), never overflow-y: auto
	dialogBlocks := extractRuleBlocks(`\.modal-dialog`)
	if len(dialogBlocks) == 0 {
		t.Fatal("admin.css missing .modal-dialog rule")
	}
	mainDialog := dialogBlocks[0]
	for _, wantProp := range []string{
		"overflow: hidden",
		"display: flex",
		"flex-direction: column",
		"border-radius: var(--r-xl)",
		"padding: 0",
	} {
		if !strings.Contains(mainDialog, wantProp) {
			t.Fatalf(".modal-dialog primary rule missing %q; got:\n%s", wantProp, mainDialog)
		}
	}
	for idx, blk := range dialogBlocks {
		if strings.Contains(blk, "overflow-y: auto") || strings.Contains(blk, "overflow: auto") {
			t.Fatalf(".modal-dialog block #%d must not set overflow-y: auto / overflow: auto; got:\n%s", idx, blk)
		}
	}

	// 2. .modal-head, .modal-form, .modal-body, .modal-foot must exist with required flex & scroll properties
	checkSelectorProps := func(name, selectorPattern string, props []string) {
		t.Helper()
		blocks := extractRuleBlocks(selectorPattern)
		if len(blocks) == 0 {
			t.Fatalf("admin.css missing %s rule", name)
		}
		joined := strings.Join(blocks, "\n")
		for _, p := range props {
			if !strings.Contains(joined, p) {
				t.Fatalf("admin.css %s missing %q; got:\n%s", name, p, joined)
			}
		}
	}
	checkSelectorProps(".modal-head", `\.modal-head`, []string{"flex-shrink: 0", "border-bottom: 1px solid var(--border)"})
	checkSelectorProps(".modal-form", `\.modal-form`, []string{"display: flex", "flex-direction: column", "min-height: 0", "overflow: hidden"})
	checkSelectorProps(".modal-body", `\.modal-body`, []string{"overflow-y: auto", "min-height: 0", "scrollbar-width: thin"})
	checkSelectorProps(".modal-body-stack", `\.modal-body-stack`, []string{"display: flex", "flex-direction: column"})
	checkSelectorProps(".modal-foot", `\.modal-foot`, []string{"flex-shrink: 0", "border-top: 1px solid var(--border)"})
	if !strings.Contains(cssClean, ".modal-body::-webkit-scrollbar") {
		t.Fatal("admin.css missing .modal-body::-webkit-scrollbar thin scrollbar rules")
	}

	// 3. Verify all 7 admin modals across views/keys.js, views/about.js, views/probe.js, and app.js use .modal-body & .modal-form
	readAdminJS := func(rel string) string {
		t.Helper()
		b, rErr := os.ReadFile(filepath.Join(adminDir, rel))
		if rErr != nil {
			t.Fatalf("ReadFile(%s): %v", rel, rErr)
		}
		return string(b)
	}

	keysSrc := readAdminJS(filepath.Join("views", "keys.js"))
	for _, wantKeys := range []string{
		`<form id="kp-form" class="modal-form">`,
		`<form id="edit-key-form" class="modal-form">`,
		`<form id="create-key-form" class="modal-form">`,
		`class="modal-body modal-body-stack"`,
	} {
		if !strings.Contains(keysSrc, wantKeys) {
			t.Fatalf("views/keys.js missing expected modal markup %q", wantKeys)
		}
	}
	if got := strings.Count(keysSrc, `<div class="modal-body`); got < 4 {
		t.Fatalf("views/keys.js expected >= 4 .modal-body containers (policy loading, policy loaded, edit key, create key), got %d", got)
	}
	if strings.Contains(keysSrc, `class="modal-foot" style="margin-top:6px;"`) {
		t.Fatal("views/keys.js still contains legacy inline margin-top on .modal-foot")
	}

	aboutSrc := readAdminJS(filepath.Join("views", "about.js"))
	if !strings.Contains(aboutSrc, `<div class="modal-body">`) || !strings.Contains(aboutSrc, `data-license-text`) {
		t.Fatal("views/about.js license modal must wrap license text inside .modal-body")
	}

	probeSrc := readAdminJS(filepath.Join("views", "probe.js"))
	if !strings.Contains(probeSrc, `<div class="modal-body">`) {
		t.Fatal("views/probe.js screenshot lightbox modal must use .modal-body")
	}
	if strings.Contains(probeSrc, "max-height:76dvh") {
		t.Fatal("views/probe.js screenshot lightbox must not keep nested overflow/max-height:76dvh")
	}

	appSrc := readAdminJS("app.js")
	if got := strings.Count(appSrc, `<div class="modal-body">`); got < 2 {
		t.Fatalf("app.js expected >= 2 .modal-body containers (confirmModal + popup-blocked modal), got %d", got)
	}
}

func TestSingleTabModeAdminUIReuseAndTrilingualBadges(t *testing.T) {
	adminDir := filepath.Join("..", "web", "admin")
	readAdminFile := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(adminDir, rel))
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", rel, err)
		}
		return string(b)
	}

	// 1. settings.js reuses standard .setting-row + button.switch (#st-single-tab-mode) without adding sub-tabs
	settingsSrc := readAdminFile(filepath.Join("views", "settings.js"))
	for _, needle := range []string{
		`id="st-single-tab-mode"`,
		`data-i18n="st.singleTabModeName"`,
		`data-i18n="st.singleTabModeDesc"`,
		`let singleTabMode = false;`,
		`singleTabMode = Boolean(s.singleTabMode);`,
		`singleTabSwitch.setAttribute('aria-checked', String(singleTabMode));`,
	} {
		if !strings.Contains(settingsSrc, needle) {
			t.Fatalf("views/settings.js missing single-tab mode wiring %q", needle)
		}
	}

	// 2. keys.js reuses standard .policy-block + button.switch (#kp-block-single-tab / #kp-single-tab-mode) inside .policy-blocks-stack
	keysSrc := readAdminFile(filepath.Join("views", "keys.js"))
	for _, needle := range []string{
		`id="kp-block-single-tab"`,
		`id="kp-single-tab-mode"`,
		`id="kp-inh-single-tab"`,
		`data-mode-toggle="customSingleTab"`,
		`['customSingleTab', '#kp-block-single-tab']`,
		`payload.singleTabMode = Boolean(state.singleTabMode);`,
		`res.singleTabModeChanged`,
	} {
		if !strings.Contains(keysSrc, needle) {
			t.Fatalf("views/keys.js missing single-tab policy block wiring %q", needle)
		}
	}

	// 3. i18n.js trilingual keys & POLICY_BADGE_EXACT ('单页签:开' / '单页签:关') verified via Node
	nodePath, lookErr := exec.LookPath("node")
	if lookErr != nil {
		t.Skip("node not found in PATH")
	}
	i18nAbs, err := filepath.Abs(filepath.Join(adminDir, "i18n.js"))
	if err != nil {
		t.Fatalf("Abs(i18n.js): %v", err)
	}
	script := `
import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';

globalThis.localStorage = { getItem: () => null, setItem: () => {} };
Object.defineProperty(globalThis, 'navigator', {
  value: { language: 'zh-CN', languages: ['zh-CN'] },
  configurable: true,
});
globalThis.document = {
  documentElement: { lang: 'zh-CN', setAttribute() {} },
  querySelectorAll: () => [],
};
globalThis.window = { dispatchEvent() {} };
globalThis.CustomEvent = class { constructor(t, i) { this.type = t; this.detail = i && i.detail; } };

const mod = await import(pathToFileURL(process.env.I18N_PATH).href);
for (const k of [
  'st.singleTabModeName',
  'st.singleTabModeDesc',
  'keys.blkSingleTabTitle',
  'keys.singleTabModeHint',
  'keys.globSingleTabOn',
  'keys.globSingleTabOff',
]) {
  for (const lang of ['zh-CN', 'zh-TW', 'en']) {
    assert.ok(mod.MESSAGES[lang][k] && mod.MESSAGES[lang][k].trim().length > 0, lang + ' missing ' + k);
  }
  assert.ok(!/[\u4e00-\u9fff]/.test(mod.MESSAGES.en[k]), 'EN contains CJK in ' + k + ': ' + mod.MESSAGES.en[k]);
}

mod.setLangMode('zh-CN', false);
assert.equal(mod.translatePolicyBadge('单页签:开'), '单页签:开');
assert.equal(mod.translatePolicyBadge('单页签:关'), '单页签:关');

mod.setLangMode('zh-TW', false);
assert.equal(mod.translatePolicyBadge('单页签:开'), '單頁籤:開');
assert.equal(mod.translatePolicyBadge('单页签:关'), '單頁籤:關');

mod.setLangMode('en', false);
assert.equal(mod.translatePolicyBadge('单页签:开'), 'Single-Tab: On');
assert.equal(mod.translatePolicyBadge('单页签:关'), 'Single-Tab: Off');
`

	cmd := exec.Command(nodePath, "--input-type=module", "-e", script)
	cmd.Env = append(os.Environ(), "I18N_PATH="+i18nAbs)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("node single-tab i18n/badge check failed: %v\n%s", runErr, string(out))
	}
}
