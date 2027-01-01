const $ = (selector) => document.querySelector(selector);
const click = (selector) => $(selector).click();
const tick = (ms = 20) => new Promise((resolve) => setTimeout(resolve, ms));
const assert = (condition, message) => {
  if (!condition) throw new Error(message);
};
const change = (selector, value) => {
  const el = $(selector);
  el.value = value;
  el.dispatchEvent(new Event(el.tagName === 'SELECT' ? 'change' : 'input'));
};
const response = (data, status = 200) => new Response(JSON.stringify(data), { status });
const failure = (message) => response({ message }, 503);
const calls = [];
const pending = {};
const errors = [];
window.addEventListener('error', (event) => errors.push(event.message));
window.addEventListener('unhandledrejection', (event) => errors.push(String(event.reason)));
const delay = (key) => new Promise((resolve) => { pending[key] = resolve; });
const latin = '#st-font-latin-fallback';
const cjk = '#st-font-fallback';
const defaults = { uiLang: 'en', fontFallback: 'HarmonyOS Sans SC', fontLatinFallback: '' };
const availableFallbacks = ['HarmonyOS Sans SC', 'MiSans'];
const availableLatinFallbacks = ['Inter', 'Inter Variable', 'Liberation Sans'];
const inventory = { availableFallbacks, availableLatinFallbacks, customFiles: [] };
const withFile = {
  availableFallbacks: [...availableFallbacks, 'Example CJK'],
  availableLatinFallbacks: [...availableLatinFallbacks, 'Example Latin'],
  customFiles: [{ filename: 'example.ttc', families: ['Example CJK', 'Example Latin'] }],
};
let saved;
let auditFail = true;
let initialized = true;
let loggedIn = true;
const fetchTemplate = window.fetch.bind(window);
let keyPending = false;
let lastUpdate = false;
let lastPolicy;
let lastCreatedKey;
window.fetch = async (url, { method, body, headers }) => {
  const path = url.split('?')[0].slice('/admin/api/'.length);
  calls.push(method + ' ' + path);
  assert(headers['X-AnGe-Admin'] === '1', 'missing admin header');
  switch (path) {
    case 'bootstrap': return response({ initialized, authenticated: loggedIn, uiLang: 'en', version: '<i>local</i>' });
    case 'overview': return response({ status: {}, workspaces: [{ workspaceKey: 'standalone/admin', lastError: 'ws failure', state: 'ERROR' }] });
    case 'settings':
      if (method === 'GET') return delay('settings');
      saved = JSON.parse(body);
      return response({ settings: saved });
    case 'settings/password': return response({ error: 'invalid_current_password' }, 401);
    case 'fonts': return response({ inventory: withFile });
    case 'fonts/upload': return delay('upload');
    case 'fonts/custom': return response({ settings: defaults, inventory, latinFallbackReset: true });
    case 'logout':
      if (loggedIn) return failure('logout failure');
      return response({ error: 'admin_session_required' }, 401);
    case 'setup': return failure('setup submitted');
    case 'audit': return auditFail ? failure('audit failure') : response({ items: [] });
    case 'updates/settings':
      if (method === 'GET') return delay('updateSettings');
      lastUpdate = JSON.parse(body);
      return response({ settings: lastUpdate });
    case 'updates': return delay('updates');
    case 'updates/check': return failure('update failure');
    case 'keys':
      if (method === 'POST') {
        lastCreatedKey = JSON.parse(body);
        return response({ item: { id: 'demo2', name: lastCreatedKey.name, enabled: true, scopes: lastCreatedKey.scopes, masked: 'b•••y' }, key: 'agc_created_test_key' });
      }
      return response({ keys: [{ id: 'demo', name: 'demo', enabled: true, scopes: ['browser:read', 'browser:probe'], masked: 'a•••z' }] });
    case 'keys/demo/policy':
      if (method === 'GET') return response({ override: { idleTimeoutMin: 15 }, effective: {}, globalDefault: {} });
      lastPolicy = JSON.parse(body);
      return delay('policy');
    case 'keys/demo/reveal': return keyPending ? delay('reveal') : response({ key: 'test-only-value', maskAfterSec: 2 });
    case 'probe': return response({ ok: true, launchPath: '/launch?ticket=once', consoleErrors: ['not recorded'] });
    case 'browser/launch': return response({ launchPath: '/launch?ticket=fresh' });
    default: throw new Error('Unexpected route ' + path);
  }
};

async function test() {
  const app = await import('/admin/app.js');
  await tick();
  assert($('#side-ver-pill').textContent.includes('<i>local</i>') && !$('#side-ver-pill i'), 'version must be text');
  assert($('#st-save-btn').disabled, 'cannot save placeholder settings');
  pending.settings(response({ settings: { ...defaults, fontFallback: 'Example CJK', fontLatinFallback: 'Example Latin' } }));
  await tick();
  assert($(latin).value === 'Example Latin' && $(cjk).value === 'Example CJK', 'initial fallback selection');
  assert([...$(latin).options].filter((o) => o.value.startsWith('Inter')).length === 1, 'Inter alias duplicated');
  change('#st-max-active', '4');
  change(cjk, 'MiSans');
  const transfer = new DataTransfer();
  transfer.items.add(new File(['font'], 'example.ttc'));
  const input = $('#st-font-file-input');
  input.files = transfer.files;
  input.dispatchEvent(new Event('change'));
  assert($('#st-save-btn').disabled && $('#st-font-check-btn').disabled, 'cannot race save or refresh with upload');
  pending.upload(response({ settings: defaults, inventory, file: { filename: 'example.ttc' } }));
  await tick();
  assert($(latin).value === '' && $(cjk).value === 'MiSans', 'preserve valid draft after replacing a font');
  assert($('#st-dirty-badge') && $('#st-max-active').value === '4', 'preserve unrelated edits');
  click('#st-reset-btn');
  assert($(latin).value === '' && $(cjk).value === defaults.fontFallback, 'reset uses new server defaults');
  click('#st-font-check-btn');
  await tick();
  change(latin, 'Example Latin');
  click('#st-font-custom-list button');
  click('#modal-root [data-ok]');
  await tick();
  assert($(latin).value === '' && !$('#st-dirty-badge'), 'deleting an unsaved draft family clears stale selection');
  change('#st-max-active', '2.8');
  click('#st-save-btn');
  assert(!saved && $('#floating-toast').dataset.kind === 'err', 'reject fractional setting');
  change('#st-max-active', '1e1');
  click('#st-save-btn');
  await tick();
  assert(saved.maxActiveBrowsers === 10 && saved.fontLatinFallback === '', 'exact numeric save and explicit fallback clear');
  assert(!$('#st-save-btn').disabled && !$('#st-dirty-badge'), 'save commits returned settings');
  change('#st-max-active', '8');
  click('[data-stab="security"]');
  change('#st-cur-pwd', 'test-old');
  for (const count of [7, 129]) {
    change('#st-new-pwd', String.fromCodePoint(0x1f512).repeat(count));
    $('#st-pwd-form').requestSubmit();
  }
  assert(!calls.includes('POST settings/password'), 'invalid password length should be blocked before request');
  change('#st-new-pwd', String.fromCodePoint(0x1f512).repeat(128));
  $('#st-pwd-form').requestSubmit();
  await tick();
  assert(calls.includes('POST settings/password') && $('#st-max-active').value === '8' && calls.filter((c) => c === 'GET bootstrap').length === 1, 'wrong password must keep draft');
  click('#side-logout-btn');
  await tick();
  assert($('#toast-text').textContent === 'logout failure' && $('#st-max-active').value === '8', 'logout failure must not claim success or clear draft');

  click('[data-route="audit"]');
  await tick();
  const toast = $('#floating-toast');
  const style = getComputedStyle(toast);
  assert($('#toast-text').textContent === 'audit failure' && !$('#audit-tbody').textContent.includes('audit failure'), 'audit error only in toast');
  assert(style.backgroundColor === 'rgb(185, 28, 28)' && style.position === 'fixed', 'red error toast');
  assert(Math.abs(toast.getBoundingClientRect().left + toast.offsetWidth / 2 - innerWidth / 2) < 1, 'centered toast');
  toast.click();
  assert(toast.classList.contains('is-closing'), 'click to dismiss');
  auditFail = false;
  click('#audit-tbody button');
  await tick(250);
  assert(!toast.hidden && style.backgroundColor === 'rgb(21, 128, 61)', 'successful retry must replace closing toast');
  await tick(2700);
  assert(!toast.classList.contains('is-closing'), 'toast disappeared before 3000ms');
  await tick(90);
  assert(toast.classList.contains('is-closing'), 'toast exit should begin after 3000ms');
  await tick(210);
  assert(toast.hidden, 'toast should hide after smooth exit');
  const dismissed = app.confirmModal();
  click('#modal-root');
  assert(await dismissed === false, 'backdrop must cancel confirmation');

  click('[data-route="keys"]');
  await tick();
  click('.policy-summary-btn');
  await tick();
  change('#kp-idle-min', '1e2');
  click('#kp-save-btn');
  assert(lastPolicy?.idleTimeoutMin === 100, 'per-key policy must preserve exponential input');
  click('#modal-root [data-close]');
  click('#keys-create-btn');
  pending.policy(response({ ok: true }));
  await tick();
  assert($('#create-key-form'), 'old save closed the next modal');
  const presetIds = [...document.querySelectorAll('#ck-presets [data-preset]')].map((b) => b.dataset.preset);
  assert(presetIds.join(',') === 'panel,openbox,custom', 'expected 3 presets including custom');
  assert($('#ck-presets [data-preset="panel"]').classList.contains('is-active'), 'panel preset active by default');
  assert(document.querySelectorAll('#ck-scopes input[type="checkbox"]:checked').length === 4, 'all 4 scopes checked for panel preset');
  click('#ck-presets [data-preset="openbox"]');
  assert($('#ck-presets [data-preset="openbox"]').classList.contains('is-active'), 'openbox preset should activate');
  assert(!$('#ck-scopes input[value="browser:control"]').checked, 'openbox preset should uncheck browser:control');
  assert(document.querySelectorAll('#ck-scopes input[type="checkbox"]:checked').length === 3, 'openbox preset should check 3 scopes');
  click('#ck-scopes input[value="browser:control"]');
  assert($('#ck-presets [data-preset="custom"]').classList.contains('is-active'), 'toggling any scope must switch preset to custom');
  click('#modal-root [data-close]');
  click('#keys-tbody .key-meta-row .text-act-btn:nth-of-type(2)');
  await tick();
  assert(document.querySelectorAll('#ek-scopes input[type="checkbox"]').length === 4, 'edit modal must render all 4 scope checkboxes');
  assert($('#ek-scopes input[value="browser:read"]').checked && $('#ek-scopes input[value="browser:probe"]').checked && !$('#ek-scopes input[value="browser:control"]').checked, 'edit modal must reflect key scopes');
  click('#modal-root [data-close]');
  Object.defineProperty(navigator, 'clipboard', { value: null });
  document.execCommand = () => { throw new Error('clipboard denied'); };
  click('[data-secret-id="demo"] button:last-of-type');
  await tick();
  assert(!document.querySelector('textarea') && getSelection().toString() === 'test-only-value', 'failed copy must scrub textarea and select visible key');
  await tick(3100);
  assert(!document.body.textContent.includes('test-only-value'), 'remask key');
  keyPending = true;
  click('[data-secret-id="demo"] button:first-of-type');
  click('[data-route="overview"]');
  pending.reveal(response({ key: 'stale' }));
  await tick();
  assert(!document.body.textContent.includes('stale') && !$('#ov-workspaces-tbody').textContent.includes('ws failure'), 'stale key reveal and inline workspace error');
  assert($('#toast-text').textContent.includes('ws failure'), 'workspace error feedback');

  click('[data-route="probe"]');
  window.open = () => null;
  click('#probe-console-cb');
  change('#probe-timeout', '2100');
  click('#probe-takeover-btn');
  assert(!calls.includes('POST probe'), 'invalid timeout rejected');
  change('#probe-timeout', '3500');
  click('#probe-takeover-btn');
  await tick();
  assert($('[data-open-link]').getAttribute('href') === '/launch?ticket=once', 'blocked popup recovery');
  click('#modal-root [data-close]');
  click('[data-dtab="json"]');
  assert(!$('#pr-tab-body').textContent.includes('ticket=') && !$('#pr-tab-body').textContent.includes('not recorded'), 'no ticket or excluded logs in JSON');
  click('#pr-enter-desktop-btn');
  await tick();
  assert($('[data-open-link]').getAttribute('href') === '/launch?ticket=fresh', 'second entry must request a fresh ticket');
  click('#modal-root [data-close]');

  click('[data-route="about"]');
  click('[data-atab="updates"]');
  assert($('#about-upd-save-btn').disabled, 'cannot save placeholder update policy');
  pending.updateSettings(response({ settings: { chromeAutoUpdate: false } }));
  await tick();
  click('#st-upd-auto-switch');
  click('#about-upd-save-btn');
  await tick();
  pending.updates(response({ settings: { chromeAutoUpdate: false }, chrome: { lastError: 'old failure' } }));
  await tick();
  assert(lastUpdate.chromeAutoUpdate && $('#st-upd-auto-switch').getAttribute('aria-checked') === 'true', 'stale snapshot overwrote saved update policy');
  assert(!$('#st-chrome-checked-sub').textContent.includes('old failure'), 'historical errors should not insert inline alerts');
  click('#st-gw-check-btn');
  await tick();
  assert($('#toast-text').textContent === 'update failure', 'update check error');
  loggedIn = false;
  initialized = false;
  click('#side-logout-btn');
  await tick();
  assert($('#setup-pwd') && !$('#view-container') && toast.dataset.kind === 'err', 'expired session should clear console with feedback');
  for (const count of [7, 129, 8]) {
    const password = String.fromCodePoint(0x1f512).repeat(count);
    change('#setup-pwd', password);
    change('#setup-pwd-confirm', password);
    $('#setup-form').requestSubmit();
    await tick();
    assert(calls.filter((c) => c === 'POST setup').length === Number(count === 8), 'setup code-point boundary');
  }

  const frame = document.createElement('iframe');
  document.body.appendChild(frame);
  const loadFrame = async (url, bootstrap = '') => {
    const html = await (await fetchTemplate(url)).text();
    const loaded = new Promise((resolve) => { frame.onload = resolve; });
    frame.srcdoc = html.replace('<head>', '<head><script>' + bootstrap + '</script>');
    await loaded;
    return frame.contentWindow;
  };
  const login = await loadFrame('/login');
  const find = (selector) => frame.contentDocument.querySelector(selector);
  assert(login.getComputedStyle(find('.input-tools')).display === 'none', 'no empty password actions');
  const password = find('#passwordInput');
  password.value = 'dummy';
  password.dispatchEvent(new Event('input'));
  find('#togglePwdBtn').click();
  assert(password.type === 'text', 'show password');
  for (const [status, code, message] of [[429, 'capacity_reached', 'pool full'], [502, 'wake_failed', 'wake failure']]) {
    login.fetch = async () => response({ error: code, message }, status);
    find('#loginForm').requestSubmit();
    await tick();
    assert(find('#toastText').textContent === message, 'credential error misreported for ' + code);
  }
  password.value = '';
  password.dispatchEvent(new Event('input'));
  assert(password.type === 'password', 'clearing password must restore masking');
  const waking = await loadFrame('/waking', `
    window.EventSource = class {
      static CLOSED = 2;
      constructor() { window.source = this; this.readyState = 2; }
      addEventListener() {}
      close() {}
    };
  `);
  waking.fetch = async () => response({ ok: true });
  waking.source.onerror({});
  await tick();
  assert(find('#retryBtn').classList.contains('show') && find('#toast').classList.contains('error'), 'closed wake stream should allow retry');
  waking.fetch = async () => { throw new Error('offline'); };
  find('#retryBtn').click();
  await tick();
  assert(find('#retryBtn').classList.contains('show') && find('#titleText').textContent.includes('未完成'), 'retry failure should end loading');
  const stoppedAt = find('#timer').textContent;
  await tick(250);
  assert(find('#timer').textContent === stoppedAt, 'failed wake clock still running');
  frame.remove();
  assert(errors.length === 0, errors.join(' / '));
}

test().then(() => {
  document.documentElement.dataset.webTest = 'passed';
}).catch((err) => {
  document.body.textContent = String(err.stack) + '\n' + errors.join('\n') + '\n' + calls.join(', ');
});
