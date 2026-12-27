import test from 'node:test';
import assert from 'node:assert/strict';
import { groupItems, numberJumps, sortItems } from './media.js';

const at = (day, h, m) => new Date(2026, 2, day, h, m);
const clip = (key, cameraName, createdAt) => ({ key, cameraName, createdAt, name: key, sizeBytes: 1e6 });

const day = [
  clip('b-exit', 'Ben', at(1, 10, 9)),
  clip('a-plane', 'Ana', at(1, 10, 0)),
  clip('a-exit', 'Ana', at(1, 10, 10)),
  clip('a2', 'Ana', at(1, 12, 19)),
  clip('b2', 'Ben', at(1, 12, 20)),
  clip('next-day', 'Ana', at(2, 9, 0)),
];

const jumps = (items, all, asc = false) => groupItems(sortItems(items, 'jump', asc), 'jump', numberJumps(all));

test('clips of all cameras fall into the same jump, numbered per day', () => {
  const groups = jumps(day, day);
  assert.deepEqual(groups.map(g => g.items.map(i => i.key)),
    [['next-day'], ['a2', 'b2'], ['a-plane', 'a-exit', 'b-exit']]);
  assert.match(groups[0].label, /Jump 1 /);
  assert.match(groups[1].label, /Jump 2 /);
  assert.match(groups[2].label, /Jump 1 /);
  assert.match(groups[2].meta, /2 cameras/);
});

test('a filter does not renumber the jumps', () => {
  const [group] = jumps(day.filter(i => i.key === 'b2'), day);
  assert.match(group.label, /Jump 2 /);
});

test('clips a few minutes apart stay in one jump across the whole flight', () => {
  const long = [0, 15, 30, 45].map(m => clip(`c${m}`, 'Ana', at(1, 10, m)));
  assert.equal(jumps(long, long).length, 1);
});

test('a file without a time is still shown', () => {
  const items = [...day, clip('undated', 'Ana', null)];
  assert.equal(jumps(items, items).flatMap(g => g.items).length, items.length);
});
