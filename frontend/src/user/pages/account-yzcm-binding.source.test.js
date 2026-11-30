import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';

const rolePage = fs.readFileSync(new URL('./AccountRolePage.jsx', import.meta.url), 'utf8');
const energy = fs.readFileSync(new URL('./accountCenterEnergyShared.jsx', import.meta.url), 'utf8');

test('manager creation defaults YZCM account creation on', () => {
  assert.match(rolePage, /name="createYZCMAccount"/);
  assert.match(rolePage, /initialValue=\{true\}/);
  assert.match(rolePage, /同时创建 YZCM API 账号/);
});

test('energy balance distinguishes binding states', () => {
  assert.match(energy, /wallet_pending: '等待管理者登录开通 YZCM'/);
  assert.match(energy, /wallet_binding_failed/);
  assert.match(energy, /wallet_stale/);
});
