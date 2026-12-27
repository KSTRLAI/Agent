const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { test, beforeEach, after } = require('node:test');
const { Executor } = require('../src/executor');
const files = require('../src/files');
const { Link, parseLink } = require('../src/link');
const { locate, needsApproval } = require('../src/policy');

const root = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'updraft-')));
const workspace = path.join(root, 'work');
let asked;
let answer;
let clicks;
let steps;
let mode;

beforeEach(() => {
  fs.rmSync(workspace, { recursive: true, force: true });
  fs.mkdirSync(workspace);
  asked = []; clicks = []; steps = []; answer = 'once'; mode = 'balanced';
});
after(() => fs.rmSync(root, { recursive: true, force: true }));

function make() {
  const executor = new Executor({
    settings: () => ({ workspace, mode }),
    ui: {
      step: (s) => steps.push(s), annotate() {}, clear() {},
      approve: async (request) => { asked.push(request); return typeof answer === 'function' ? answer(request) : answer; },
    },
    desktop: {
      hands: { place: (x, y) => ({ x, y }), waitForTurn: async () => false, click: async (p) => clicks.push(p), press: (k) => clicks.push(k) },
      capture: async () => ({ width: 1, height: 1, data: '' }), open: async () => {}, pointer: (f) => f(), keyboard: (f) => f(),
    },
  });
  let id = 0;
  const signal = new AbortController().signal;
  return { executor, run: (name, args = {}, s = signal) => executor.run({ id: ++id, name, args }, s) };
}
const file = (name) => path.join(workspace, name);

test('edits inside the workspace go ahead, and outside it ask first', async () => {
  const { run } = make();
  await run('write_file', { path: 'src/a.txt', content: 'one $& two' });
  assert.equal(asked.length, 0);
  await run('edit_file', { path: 'src/a.txt', old_text: 'two', new_text: '$& 3' });
  assert.equal(fs.readFileSync(file('src/a.txt'), 'utf8'), 'one $& $& 3');
  answer = 'deny';
  const reply = await run('write_file', { path: '../outside.txt', content: 'x' });
  assert.match(reply.text, /declined/);
  assert.equal(fs.existsSync(path.join(root, 'outside.txt')), false);
});

test('links out of the workspace count as outside', { skip: process.platform === 'win32' }, () => {
  fs.symlinkSync(root, file('escape'));
  fs.symlinkSync(path.join(root, 'nowhere'), file('dangling'));
  assert.equal(locate(workspace, 'escape/new.txt').inside, false);
  assert.throws(() => locate(workspace, 'dangling'), /broken link/);
  assert.equal(locate(workspace, 'fine/new.txt').inside, true);
  assert.equal(locate(workspace, '..fine').inside, true);
  assert.equal(locate(workspace, '..').inside, false);
});

test('approval lasts for the task when asked to, and no longer', async () => {
  const { run, executor } = make();
  answer = 'task';
  await run('click', { x: 1, y: 1 });
  await run('press_keys', { keys: 'enter' });
  assert.equal(asked.length, 1);
  await run('run_command', { command: 'echo hi' });
  assert.equal(asked.length, 2);
  executor.reset();
  await run('click', { x: 1, y: 1 });
  assert.equal(asked.length, 3);
});

test('allowing changes inside the workspace does not cover outside it', () => {
  const grants = new Set(['write']);
  assert.equal(needsApproval({ mode: 'ask', name: 'write_file', inside: true, grants }), null);
  assert.equal(needsApproval({ mode: 'ask', name: 'write_file', inside: false, grants }), 'write-outside');
});

test('confirm always asks, even with approvals off', async () => {
  const { run } = make();
  mode = 'full';
  answer = 'task';
  await run('run_command', { command: 'echo hi' });
  assert.equal(asked.length, 0);
  await run('confirm', { action: 'Send it' });
  await run('confirm', { action: 'Send it' });
  assert.equal(asked.length, 2);
});

test('unknown tools and inherited names are refused', async () => {
  const { run } = make();
  for (const name of ['nope', 'constructor', '__proto__']) assert.match((await run(name)).text, /no tool called/);
});

test('one action runs at a time, so nothing happens behind an open question', async () => {
  const { run } = make();
  let allow;
  answer = () => new Promise((resolve) => { allow = resolve; });
  const command = run('run_command', { command: 'echo hi' });
  await new Promise((r) => setTimeout(r, 10));
  mode = 'full';
  const click = run('click', { x: 5, y: 5 });
  await new Promise((r) => setTimeout(r, 30));
  assert.equal(clicks.length, 0);
  allow('once');
  await Promise.all([command, click]);
  assert.equal(clicks.length, 1);
});

test('a file edited while waiting for approval is not overwritten', async () => {
  const { run } = make();
  mode = 'ask';
  fs.writeFileSync(file('a.txt'), 'old');
  answer = () => { fs.writeFileSync(file('a.txt'), 'mine'); return 'once'; };
  assert.match((await run('write_file', { path: 'a.txt', content: 'theirs' })).text, /changed in the meantime/);
  assert.equal(fs.readFileSync(file('a.txt'), 'utf8'), 'mine');
});

test('only web addresses can be opened by scheme', async () => {
  const { run } = make();
  assert.match((await run('open', { target: 'ms-settings:privacy' })).text, /Only http/);
});

test('commands report failure, time out, and stop with their children', { skip: process.platform === 'win32' }, async () => {
  const { run } = make();
  mode = 'full';
  assert.match((await run('run_command', { command: 'echo bad >&2; exit 3' })).text, /exit code 3\nbad/);
  assert.equal(steps.at(-1).state, 'failed');
  assert.match((await run('run_command', { command: 'sleep 9', timeout: 1 })).text, /killed after 1/);
  const abort = new AbortController();
  const pending = run('run_command', { command: 'sh -c "sleep 1; touch survived"; true' }, abort.signal);
  setTimeout(() => abort.abort(), 100);
  assert.match((await pending).text, /stopped/);
  await new Promise((r) => setTimeout(r, 1300));
  assert.equal(fs.existsSync(file('survived')), false);
});

test('diffs show only what changed', () => {
  assert.deepEqual(files.diff('a\nb\nc', 'a\nx\ny\nc'), { line: 2, removed: ['b'], added: ['x', 'y'], minus: 1, plus: 2 });
});

test('connection links are checked', () => {
  const key = 'a'.repeat(43);
  assert.deepEqual(parseLink(` updraft://10.0.0.2:4820/#${key} `), { host: '10.0.0.2', port: 4820, key });
  assert.throws(() => parseLink('updraft://10.0.0.2:4820'), /incomplete/);
  assert.throws(() => parseLink('hello'), /isn't a connection link/);
});

test('connects to a real host, and is refused with the wrong key', async () => {
  const { listen, makeLink, newKey } = await import('../../host/src/link.js');
  const key = newKey();
  const server = await listen({ key, port: 0, address: '127.0.0.1' }, (ws) => ws.on('message', (raw) => ws.send(raw)));
  const good = new Link(makeLink('127.0.0.1', server.port, key), () => ({ t: 'hello', name: 'é' }));
  const echoed = new Promise((resolve) => good.on('message', resolve));
  good.open();
  assert.deepEqual(await echoed, { t: 'hello', name: 'é' });
  good.close();
  const bad = new Link(makeLink('127.0.0.1', server.port, newKey()), () => ({}));
  const reason = new Promise((resolve) => bad.on('down', resolve));
  bad.open();
  assert.match(await reason, /refused this link/);
  bad.close();
  await server.close();
});
