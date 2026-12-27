import test from 'node:test';
import assert from 'node:assert/strict';
import { isNewer } from './version.js';

test('versions compare by number, not by text', () => {
  assert.ok(isNewer('v0.10.0', '0.9.0'));
  assert.ok(isNewer('v1.0.0', '0.12.3'));
  assert.ok(!isNewer('v0.9.0', '0.9.0'));
  assert.ok(!isNewer('v0.9.9', '0.10.0'));
});

test('anything unreadable is not an update', () => {
  for (const tag of ['', undefined, 'latest', 'v1.0', 'v1.0.0-rc1']) assert.ok(!isNewer(tag, '0.9.0'));
});
