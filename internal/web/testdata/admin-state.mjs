import assert from 'node:assert/strict';
import { api, onUnauthorized, ApiError, validNewPasswordLength } from '../admin/api.js';
import { reconcileFontDraft } from '../admin/views/settings.js';

const cjk = 'HarmonyOS Sans SC';
const inventory = {
  availableFallbacks: [cjk, 'MiSans'],
  availableLatinFallbacks: ['Inter'],
  availableMonoFallbacks: ['JetBrains Mono', 'Liberation Mono'],
};
const settings = (fontFallback, fontLatinFallback, fontMonoFallback = '') => ({
  fontFallback,
  fontLatinFallback,
  fontMonoFallback,
});
const saved = settings(cjk, '', '');
const previous = settings('Removed CJK', 'Removed Latin', 'Removed Mono');
const validDraft = settings('MiSans', 'Inter Variable', 'JetBrainsMono');
assert.deepEqual(reconcileFontDraft(previous, previous, saved, inventory), saved);
assert.deepEqual(reconcileFontDraft(validDraft, previous, saved, inventory), validDraft);
assert.deepEqual(reconcileFontDraft(previous, saved, saved, inventory), saved);
assert.deepEqual(reconcileFontDraft(settings('MiSans', 'Removed Latin', 'Removed Mono'), previous, saved, inventory), settings('MiSans', '', ''));
assert.deepEqual(reconcileFontDraft(settings(cjk, '', ''), previous, settings(cjk, 'Inter', 'JetBrains Mono'), inventory), saved);
assert.deepEqual(reconcileFontDraft(previous, previous, { fontFallback: cjk }, inventory), settings(cjk, 'Removed Latin', 'Removed Mono'));

for (const char of ['a', '字', String.fromCodePoint(0x1f512)]) {
  for (const count of [7, 8, 128, 129]) {
    assert.equal(validNewPasswordLength(char.repeat(count)), count >= 8 && count <= 128);
  }
}

let unauthorized = 0;
onUnauthorized(() => unauthorized++);
const reply = (status, text) => {
  globalThis.fetch = async () => ({ ok: status === 200, status, text: async () => text });
};
reply(401, '{"error":"invalid_current_password"}');
await assert.rejects(api.changePassword('old', 'new'), { code: 'invalid_current_password' });
assert.equal(unauthorized, 0);
reply(401, '{"error":"admin_session_required"}');
await assert.rejects(api.getSettings(), { code: 'admin_session_required' });
assert.equal(unauthorized, 1);
for (const invalid of ['<html>redirect</html>', 'null', '', '[]', 'true']) {
  reply(200, invalid);
  await assert.rejects(api.logout(), { code: 'invalid_response' });
}
globalThis.fetch = async () => ({ text: async () => { throw new Error('interrupted'); } });
await assert.rejects(api.logout(), (err) => err instanceof ApiError && err.code === 'network_error');
