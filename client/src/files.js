const fs = require('node:fs/promises');
const path = require('node:path');
const { spawn, spawnSync } = require('node:child_process');

const MAX_TEXT = 24_000;
const MAX_READ = 2_000_000;

function clip(text, max = MAX_TEXT) {
  if (text.length <= max) return text;
  const half = Math.floor(max / 2);
  return `${text.slice(0, half)}\n\n(${text.length - max} characters left out)\n\n${text.slice(-half)}`;
}

async function readText(full) {
  const info = await fs.stat(full);
  if (!info.isFile()) throw new Error('That is not a file.');
  if (info.size > MAX_READ) throw new Error('That file is over 2 MB. Use a command to read part of it.');
  const data = await fs.readFile(full);
  if (data.includes(0)) throw new Error('That is a binary file.');
  return data.toString('utf8');
}

async function existing(full) {
  try { return await readText(full); } catch (error) { if (error.code === 'ENOENT') return ''; throw error; }
}

async function writeText(full, content) {
  if (typeof content !== 'string') throw new Error('Content must be text.');
  await fs.mkdir(path.dirname(full), { recursive: true });
  await fs.writeFile(full, content);
}

function applyEdit(before, oldText, newText) {
  if (!oldText || typeof oldText !== 'string' || typeof newText !== 'string') throw new Error('old_text and new_text are required.');
  const count = before.split(oldText).length - 1;
  if (count !== 1) throw new Error(count ? `old_text occurs ${count} times. Include more around it.` : 'old_text was not found. Read the file again.');
  // A function, so "$&" in code is not treated as a pattern.
  return before.replace(oldText, () => newText);
}

async function listFolder(full) {
  const entries = await fs.readdir(full, { withFileTypes: true });
  const lines = entries.map((e) => (e.isDirectory() ? `${e.name}/` : e.name)).sort();
  return clip(lines.join('\n') || '(empty)', 8000);
}

// Changed lines only, for showing the user what a write does.
function diff(before, after) {
  const lines = (text) => (text ? text.replace(/\n$/, '').split('\n') : []);
  const a = lines(before);
  const b = lines(after);
  let start = 0;
  while (start < a.length && start < b.length && a[start] === b[start]) start++;
  let end = 0;
  while (end < a.length - start && end < b.length - start && a[a.length - 1 - end] === b[b.length - 1 - end]) end++;
  const removed = a.slice(start, a.length - end);
  const added = b.slice(start, b.length - end);
  return { line: start + 1, removed: removed.slice(0, 200), added: added.slice(0, 200), minus: removed.length, plus: added.length };
}

const running = new Set();

function kill(child) {
  if (process.platform === 'win32') spawnSync('taskkill', ['/pid', String(child.pid), '/T', '/F'], { windowsHide: true });
  else try { process.kill(-child.pid, 'SIGKILL'); } catch { /* already gone */ }
}

function runCommand({ command, cwd, timeout, background, signal }) {
  if (typeof command !== 'string' || !command.trim()) throw new Error('A command is required.');
  const seconds = Math.min(Math.max(Number(timeout) || 60, 1), 600);
  return new Promise((resolve, reject) => {
    const child = spawn(command, { cwd, shell: true, detached: process.platform !== 'win32', windowsHide: true, stdio: ['ignore', 'pipe', 'pipe'] });
    running.add(child);
    let output = '';
    let finished = false;
    const collect = (data) => {
      if (finished) return;
      output += data;
      if (output.length > MAX_TEXT * 4) output = clip(output, MAX_TEXT * 2);
    };
    child.stdout.setEncoding('utf8').on('data', collect);
    child.stderr.setEncoding('utf8').on('data', collect);
    const finish = (status) => {
      if (finished) return;
      finished = true;
      clearTimeout(timer);
      signal?.removeEventListener('abort', onAbort);
      resolve({ status, output: clip(output.trimEnd()) });
    };
    const onAbort = () => { kill(child); finish('stopped by the user'); };
    const timer = setTimeout(() => {
      if (background) return finish('still running in the background');
      kill(child);
      finish(`killed after ${seconds} seconds`);
    }, background ? 3000 : seconds * 1000);
    signal?.addEventListener('abort', onAbort, { once: true });
    child.on('error', (error) => { running.delete(child); clearTimeout(timer); reject(error); });
    child.on('exit', () => running.delete(child));
    child.on('close', (code, sig) => finish(`exit code ${code ?? sig}`));
  });
}

function killAll() { for (const child of running) kill(child); }

module.exports = { applyEdit, clip, diff, existing, killAll, listFolder, readText, runCommand, writeText };
