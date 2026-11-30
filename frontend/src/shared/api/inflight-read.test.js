import test from 'node:test';
import assert from 'node:assert/strict';
import { createInflightRead } from './inflight-read.js';

test('concurrent reads merge and later refresh rereads server', async () => {
  const read = createInflightRead();
  let calls = 0;
  const fetch = async () => ++calls;
  const [first, second] = await Promise.all([read('asset', fetch), read('asset', fetch)]);

  assert.equal(first, 1);
  assert.equal(second, 1);
  assert.equal(calls, 1);
  assert.equal(await read('asset', fetch), 2);

  await assert.rejects(read('failure', async () => { throw Error('failed'); }));
  assert.equal(await read('failure', async () => 3), 3);
});
