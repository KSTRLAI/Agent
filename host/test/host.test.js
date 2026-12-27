import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { mkdtempSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import tls from 'node:tls';
import { loadConfig } from '../src/config.js';
import { IDENTITY, TLS, listen, newKey } from '../src/link.js';
import { complete } from '../src/model.js';
import { Session, trim } from '../src/session.js';

const config = { model: 'm', url: 'http://x', coords: 'normalized', maxSteps: 10 };
const hello = { t: 'hello', name: 'pc', platform: 'linux', shell: 'sh', workspace: '/w' };

function harness(turns, over = {}, answer = () => ({ text: 'ok' })) {
  const sent = [];
  const seen = [];
  const session = new Session({
    config: { ...config, ...over },
    model: async ({ messages, onText, signal }) => {
      seen.push(messages);
      const turn = turns.shift();
      if (turn.hang) await new Promise((_, no) => signal.addEventListener('abort', () => no(new Error('aborted'))));
      if (turn.content) onText(turn.content);
      return { content: turn.content ?? '', calls: (turn.calls ?? []).map(([name, args], i) => ({ id: `c${i}`, name, args: typeof args === 'string' ? args : JSON.stringify(args) })) };
    },
    send: (msg) => {
      sent.push(msg);
      if (msg.t !== 'call') return;
      const reply = answer(msg);
      if (reply) queueMicrotask(() => session.receive({ t: 'result', id: msg.id, ...reply }));
    },
  });
  session.receive(hello);
  return { session, sent, seen };
}

test('runs tools, then reports the answer', async () => {
  const { session, sent, seen } = harness([{ calls: [['list_folder', { path: '.' }]] }, { content: 'Two files.' }], {}, () => ({ text: 'a\nb' }));
  await session.receive({ t: 'task', id: 1, text: 'what is here' });
  assert.deepEqual(sent.map((m) => m.t), ['welcome', 'call', 'say', 'done']);
  assert.equal(seen[1].at(-1).content, 'a\nb');
  assert.equal(sent.at(-1).error, undefined);
});

test('bad arguments go back to the model instead of the client', async () => {
  const { session, sent, seen } = harness([{ calls: [['click', '{oops']] }, { content: 'done' }]);
  await session.receive({ t: 'task', id: 1, text: 'x' });
  assert.equal(sent.some((m) => m.t === 'call'), false);
  assert.match(seen[1].at(-1).content, /not valid JSON/);
});

test('pixel models are converted using the last screenshot', async () => {
  const image = { width: 1280, height: 800, data: 'AA' };
  const { session, sent } = harness(
    [{ calls: [['look_at_screen', {}]] }, { calls: [['click', { x: 640, y: 200 }]] }, { content: 'ok' }],
    { coords: 'pixels' }, () => ({ text: 'ok', image }));
  await session.receive({ t: 'task', id: 1, text: 'x' });
  assert.deepEqual(sent.filter((m) => m.t === 'call')[1].args, { x: 500, y: 250 });
});

test('sloppy coordinates are understood', () => {
  const { session } = harness([]);
  const parse = (args) => session.parse({ args: JSON.stringify(args) });
  assert.deepEqual(parse({ x: [467, 492] }), { x: 467, y: 492 });
  assert.deepEqual(parse({ x: [467, 485], y: 492 }), { x: 467, y: 492 });
  assert.deepEqual(parse({ x: '10', y: '20', x2: [3, 4] }), { x: 10, y: 20, x2: 3, y2: 4 });
});

test('stopping mid-tool leaves a history the next task can use', async () => {
  const { session, sent, seen } = harness(
    [{ calls: [['run_command', { command: 'sleep' }], ['click', { x: 1, y: 1 }]] }, { content: 'fresh' }], {}, () => null);
  const first = session.receive({ t: 'task', id: 1, text: 'one' });
  await new Promise((r) => setTimeout(r, 10));
  session.receive({ t: 'stop' });
  await first;
  assert.equal(sent.at(-1).stopped, true);
  assert.equal(sent.filter((m) => m.t === 'call').length, 1);
  await session.receive({ t: 'task', id: 2, text: 'two' });
  const calls = seen[1].flatMap((m) => m.tool_calls ?? []).length;
  assert.equal(seen[1].filter((m) => m.role === 'tool').length, calls);
});

for (const [when, delay, turns] of [
  ['mid-request', 10, [{ hang: true }, { content: 'second' }]],
  ['immediately', 0, [{ content: 'second' }]],
]) {
  test(`a new task sent ${when} replaces the first`, async () => {
    const { session, sent } = harness(turns);
    const first = session.receive({ t: 'task', id: 1, text: 'one' });
    if (delay) await new Promise((r) => setTimeout(r, delay));
    await session.receive({ t: 'task', id: 2, text: 'two' });
    await first;
    assert.deepEqual(sent.filter((m) => m.t === 'done').map((m) => [m.task, m.stopped]), [[1, true], [2, false]]);
  });
}

test('steering reaches the next step', async () => {
  let session;
  const h = harness([{ calls: [['wait', { seconds: 1 }]] }, { content: 'ok' }], {}, () => { session.receive({ t: 'steer', text: 'use blue' }); return { text: 'ok' }; });
  session = h.session;
  await session.receive({ t: 'task', id: 1, text: 'x' });
  assert.equal(h.seen[1].at(-1).content, 'use blue');
});

test('only recent screenshots are kept', () => {
  const shot = { role: 'user', content: [{ type: 'text', text: 's' }] };
  assert.equal(trim([shot, shot, shot, shot]).filter((m) => Array.isArray(m.content)).length, 2);
});

test('parses split streams and parallel tool calls', async () => {
  const chunk = (delta) => `data: ${JSON.stringify({ choices: [{ delta }] })}\n\n`;
  const body = chunk({ content: 'Hé' })
    + chunk({ tool_calls: [{ index: 0, id: 'a', function: { name: 'read_file', arguments: '{"pa' } }] })
    + chunk({ tool_calls: [{ index: 0, function: { arguments: 'th":"x"}' } }] })
    + chunk({ tool_calls: [{ index: 0, id: 'b', function: { name: 'wait', arguments: '{}' } }] }) + 'data: [DONE]\n\n';
  const server = createServer(async (_req, res) => {
    for (const byte of Buffer.from(body)) { res.write(Buffer.from([byte])); }
    res.end();
  }).listen(0, '127.0.0.1');
  await new Promise((r) => server.once('listening', r));
  const out = await complete({ config: { url: `http://127.0.0.1:${server.address().port}`, model: 'm' }, messages: [], tools: [] });
  server.close();
  assert.equal(out.content, 'Hé');
  assert.deepEqual(out.calls.map((c) => [c.name, c.args]), [['read_file', '{"path":"x"}'], ['wait', '{}']]);
});

test('a wrong connection key fails the handshake', async () => {
  const key = newKey();
  let clients = 0;
  const server = await listen({ key, port: 0, address: '127.0.0.1' }, () => { clients++; });
  const attempt = (k) => new Promise((resolve) => {
    const socket = tls.connect({ ...TLS, host: '127.0.0.1', port: server.port, checkServerIdentity: () => undefined,
      pskCallback: () => ({ psk: Buffer.from(k, 'base64url'), identity: IDENTITY }) }, () => { socket.destroy(); resolve(true); });
    socket.on('error', () => resolve(false));
  });
  assert.equal(await attempt(key), true);
  assert.equal(await attempt(newKey()), false);
  assert.equal(clients, 0);
  await server.close();
});

test('the key is stable, private, and replaceable', () => {
  const path = join(mkdtempSync(join(tmpdir(), 'updraft-')), 'host.json');
  const first = loadConfig({ port: '5000' }, path);
  assert.equal(loadConfig({}, path).key, first.key);
  assert.equal(loadConfig({}, path).port, 5000);
  if (process.platform !== 'win32') assert.equal(statSync(path).mode & 0o777, 0o600);
  assert.notEqual(loadConfig({ 'new-key': true }, path).key, first.key);
});
