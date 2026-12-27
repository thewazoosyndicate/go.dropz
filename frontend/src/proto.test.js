const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('fs');
const path = require('path');
const { BinaryReader, BinaryWriter } = require('google-protobuf');
const { GetVideoKeyframesResponse } = require('./proto/video_pb');

// A generator older than the library calls what the library dropped, which
// only shows when that one message arrives. "make proto" keeps them equal.
test('the protobuf library has every call the generated code makes', () => {
  const dir = path.join(__dirname, 'proto');
  const code = fs.readdirSync(dir).filter(f => f.endsWith('_pb.js'))
    .map(f => fs.readFileSync(path.join(dir, f), 'utf8')).join('\n');
  const missing = [];
  for (const [name, type] of [['reader', BinaryReader], ['writer', BinaryWriter]]) {
    const calls = new Set([...code.matchAll(new RegExp(`\\b${name}\\.(\\w+)\\(`, 'g'))].map(m => m[1]));
    assert.ok(calls.size > 0);
    for (const call of calls) if (typeof type.prototype[call] !== 'function') missing.push(`${name}.${call}`);
  }
  assert.deepEqual(missing, []);
});

test('keyframes survive the wire', () => {
  const sent = new GetVideoKeyframesResponse();
  sent.setKeyframeMsList([0, 500, 61000]);
  const got = GetVideoKeyframesResponse.deserializeBinary(sent.serializeBinary());
  assert.deepEqual(got.getKeyframeMsList(), [0, 500, 61000]);
});
