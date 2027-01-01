// Unified Admin API client with mandatory X-AnGe-Admin: 1 CSRF header & same-origin cookie credentials.
import { t } from './i18n.js';

// New passwords use Unicode code points, matching the store. Existing passwords remain valid for login.
export function validNewPasswordLength(password) {
  const length = Array.from(password).length;
  return length >= 8 && length <= 128;
}

let unauthorizedHandler = null;

export function onUnauthorized(fn) {
  unauthorizedHandler = fn;
}

export class ApiError extends Error {
  constructor(status, code, message, payload = {}) {
    super(message || code || `HTTP ${status}`);
    this.status = status;
    this.code = code || 'request_failed';
    this.payload = payload;
  }
}

export async function apiFetch(path, options = {}) {
  const method = (options.method || 'GET').toUpperCase();
  const headers = {
    'X-AnGe-Admin': '1',
    Accept: 'application/json',
    ...(options.headers || {}),
  };

  const fetchOpts = {
    method,
    headers,
    credentials: 'same-origin',
    cache: 'no-store',
  };

  if (options.body !== undefined) {
    if (typeof FormData !== 'undefined' && options.body instanceof FormData) {
      fetchOpts.body = options.body;
    } else {
      headers['Content-Type'] = 'application/json';
      fetchOpts.body = typeof options.body === 'string' ? options.body : JSON.stringify(options.body);
    }
  }

  let resp;
  let text;
  try {
    resp = await fetch(path, fetchOpts);
    text = await resp.text();
  } catch (_) {
    throw new ApiError(0, 'network_error', t('api.networkError'));
  }

  let data;
  try {
    data = JSON.parse(text);
  } catch (_) {}
  if (!data || typeof data !== 'object' || Array.isArray(data)) {
    if (resp.ok) {
      throw new ApiError(resp.status, 'invalid_response', t('api.requestFailed', { status: resp.status }));
    }
    data = {};
  }

  if (!resp.ok) {
    const msg = data.message || data.error || t('api.requestFailed', { status: resp.status });
    // A password mismatch is a form validation error. The admin session remains valid.
    if (resp.status === 401 && data.error !== 'invalid_current_password' && !options.ignore401 && unauthorizedHandler) {
      unauthorizedHandler(msg);
    }
    throw new ApiError(resp.status, data.error || 'http_error', msg, data);
  }
  return data;
}

export const api = {
  bootstrap: () => apiFetch('/admin/api/bootstrap', { ignore401: true }),
  setup: (password) => apiFetch('/admin/api/setup', { method: 'POST', body: { password }, ignore401: true }),
  login: (password) => apiFetch('/admin/api/login', { method: 'POST', body: { password }, ignore401: true }),
  logout: () => apiFetch('/admin/api/logout', { method: 'POST', body: {} }),

  overview: () => apiFetch('/admin/api/overview'),
  launchBrowser: (targetUrl = '', theme = '', workspaceKey = '', uiMode = '') => {
    const body = {};
    if (targetUrl) body.targetUrl = targetUrl;
    if (theme) body.theme = theme;
    if (workspaceKey) body.workspaceKey = workspaceKey;
    if (uiMode) body.uiMode = uiMode;
    return apiFetch('/admin/api/browser/launch', { method: 'POST', body });
  },
  wakeBrowser: () => apiFetch('/admin/api/browser/wake', { method: 'POST', body: {} }),
  sleepBrowser: () => apiFetch('/admin/api/browser/sleep', { method: 'POST', body: {} }),
  keepAlive: (minutes, workspaceKey = '') => {
    const body = { minutes };
    if (workspaceKey) body.workspaceKey = workspaceKey;
    return apiFetch('/admin/api/browser/keepalive', { method: 'POST', body });
  },
  openTab: (url, workspaceKey = '') => {
    const body = { url };
    if (workspaceKey) body.workspaceKey = workspaceKey;
    return apiFetch('/admin/api/browser/open', { method: 'POST', body });
  },

  wakeWorkspace: (slug, uiMode = '') => {
    const body = {};
    if (uiMode) body.uiMode = uiMode;
    return apiFetch(`/admin/api/workspaces/${encodeURIComponent(slug)}/wake`, { method: 'POST', body });
  },
  sleepWorkspace: (slug) =>
    apiFetch(`/admin/api/workspaces/${encodeURIComponent(slug)}/sleep`, { method: 'POST', body: {} }),
  revokeWorkspace: (slug) =>
    apiFetch(`/admin/api/workspaces/${encodeURIComponent(slug)}/revoke`, { method: 'POST', body: {} }),
  removeWorkspaceContainer: (slug) =>
    apiFetch(`/admin/api/workspaces/${encodeURIComponent(slug)}/container`, { method: 'DELETE', body: {} }),
  cleanupWorkspace: (slug) =>
    apiFetch(`/admin/api/workspaces/${encodeURIComponent(slug)}/container`, { method: 'DELETE', body: {} }),
  deleteWorkspace: (slug) =>
    apiFetch(`/admin/api/workspaces/${encodeURIComponent(slug)}/delete`, { method: 'DELETE', body: {} }),

  listKeys: () => apiFetch('/admin/api/keys'),
  createKey: (payload) => apiFetch('/admin/api/keys', { method: 'POST', body: payload }),
  revealKey: (id, mode = 'view') =>
    apiFetch(`/admin/api/keys/${encodeURIComponent(id)}/reveal`, { method: 'POST', body: { mode } }),
  updateKey: (id, payload) =>
    apiFetch(`/admin/api/keys/${encodeURIComponent(id)}`, { method: 'PATCH', body: payload }),
  deleteKey: (id) =>
    apiFetch(`/admin/api/keys/${encodeURIComponent(id)}`, { method: 'DELETE', body: {} }),
  getKeyPolicy: (id) =>
    apiFetch(`/admin/api/keys/${encodeURIComponent(id)}/policy`),
  updateKeyPolicy: (id, policy) =>
    apiFetch(`/admin/api/keys/${encodeURIComponent(id)}/policy`, { method: 'PUT', body: policy }),
  saveKeyPolicy: (id, policy) =>
    apiFetch(`/admin/api/keys/${encodeURIComponent(id)}/policy`, { method: 'PUT', body: policy }),
  setEnvPolicy: (ignoreEnvApiSecret) =>
    apiFetch('/admin/api/keys/env-policy', { method: 'PUT', body: { ignoreEnvApiSecret } }),

  runProbe: (payload) => apiFetch('/admin/api/probe', { method: 'POST', body: payload }),

  getSettings: () => apiFetch('/admin/api/settings'),
  saveSettings: (payload) => apiFetch('/admin/api/settings', { method: 'PUT', body: payload }),
  changePassword: (currentPassword, newPassword) =>
    apiFetch('/admin/api/settings/password', { method: 'POST', body: { currentPassword, newPassword } }),
  getFonts: () => apiFetch('/admin/api/fonts'),
  uploadFont: (file) => {
    const fd = new FormData();
    fd.append('file', file, file.name);
    return apiFetch('/admin/api/fonts/upload', { method: 'POST', body: fd });
  },
  deleteCustomFont: (name) =>
    apiFetch(`/admin/api/fonts/custom?name=${encodeURIComponent(name)}`, { method: 'DELETE' }),
  listAudit: (category = 'all', limit = 500) =>
    apiFetch(`/admin/api/audit?category=${encodeURIComponent(category)}&limit=${encodeURIComponent(limit)}`),
  getUpdates: () => apiFetch('/admin/api/updates'),
  getUpdateSettings: () => apiFetch('/admin/api/updates/settings'),
  saveUpdateSettings: (payload) => apiFetch('/admin/api/updates/settings', { method: 'PUT', body: payload }),
  checkUpdates: (target = 'all') =>
    apiFetch('/admin/api/updates/check', { method: 'POST', body: { target } }),
  applyChromeUpdate: () =>
    apiFetch('/admin/api/updates/chrome/apply', { method: 'POST', body: {} }),
};
