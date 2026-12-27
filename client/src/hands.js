// Real mouse and keyboard, with the user always able to take over.
const { EventEmitter } = require('node:events');
const { ClipboardItem, clipboard, screen } = require('electron');

const native = require(`@nut-tree-fork/libnut-${process.platform}`);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const SLACK = 6; // physical pixels of drift that don't count as the user moving
const IDLE_MS = 1500;
const ALIASES = {
  ctrl: 'control', cmd: 'meta', command: 'meta', win: 'meta', windows: 'meta', super: 'meta', option: 'alt', opt: 'alt',
  return: 'enter', esc: 'escape', del: 'delete', ins: 'insert', spacebar: 'space',
  arrowup: 'up', arrowdown: 'down', arrowleft: 'left', arrowright: 'right', page_up: 'pageup', page_down: 'pagedown', plus: '+',
};
const MODIFIERS = new Set(['control', 'meta', 'alt', 'shift']);

function parseKeys(text) {
  const parts = String(text ?? '').trim().toLowerCase().replace(/\+\+$/, '+plus').split(/\s*\+\s*/).map((k) => ALIASES[k] ?? k);
  const key = parts.pop();
  if (!key || parts.some((p) => !MODIFIERS.has(p))) throw new Error(`"${text}" is not a shortcut. Use a form like ctrl+s.`);
  return { key, modifiers: parts };
}

// Electron works in scaled points; the input driver uses physical pixels except on macOS.
function toPhysical(point) {
  if (process.platform === 'darwin') return point;
  if (process.platform === 'win32') return screen.dipToScreenPoint(point);
  const scale = screen.getPrimaryDisplay().scaleFactor;
  return { x: Math.round(point.x * scale), y: Math.round(point.y * scale) };
}

// Read out in full, because the items stop being readable once the clipboard changes.
async function copyClipboard() {
  const copies = [];
  for (const item of await clipboard.read()) {
    const data = {};
    for (const type of item.types) {
      try { data[type] = await item.getType(type); } catch { /* a format only its own app can read */ }
    }
    if (Object.keys(data).length) copies.push(new ClipboardItem(data));
  }
  return copies;
}

class Hands extends EventEmitter {
  constructor() {
    super();
    native.setMouseDelay(0);
    native.setKeyboardDelay(8);
    this.lastSet = null;
    this.movedAt = 0;
  }

  // From 0-1000 to a point on the main display.
  place(x, y) {
    if (![x, y].every((n) => Number.isFinite(n) && n >= 0 && n <= 1000)) throw new Error('Coordinates must be on the screen, from 0 to 1000.');
    const { bounds } = screen.getPrimaryDisplay();
    return {
      x: Math.round(bounds.x + (x / 1000) * (bounds.width - 1)),
      y: Math.round(bounds.y + (y / 1000) * (bounds.height - 1)),
    };
  }

  start() {
    this.lastSet = native.getMousePos();
    this.movedAt = 0;
    clearInterval(this.watcher);
    this.watcher = setInterval(() => this.checkForUser(), 60);
  }

  stop() {
    clearInterval(this.watcher);
    this.setYours(false);
  }

  checkForUser() {
    const now = native.getMousePos();
    if (Math.hypot(now.x - this.lastSet.x, now.y - this.lastSet.y) > SLACK) {
      this.lastSet = now;
      this.movedAt = Date.now();
      this.setYours(true);
      return true;
    }
    if (Date.now() - this.movedAt > IDLE_MS) this.setYours(false);
    return false;
  }

  setYours(yours) {
    if (yours === Boolean(this.yours)) return;
    this.yours = yours;
    this.emit('yours', yours);
  }

  // Resolves true if the user had the mouse and the action should be reconsidered.
  async waitForTurn(signal) {
    let waited = this.checkForUser();
    while (Date.now() - this.movedAt < IDLE_MS) {
      waited = true;
      signal.throwIfAborted();
      await sleep(60);
    }
    return waited;
  }

  async moveTo(point, signal) {
    const from = screen.getCursorScreenPoint();
    const distance = Math.hypot(point.x - from.x, point.y - from.y);
    const duration = Math.min(420, 120 + distance * 0.35);
    const began = performance.now();
    for (let t = 0; t < 1;) {
      signal.throwIfAborted();
      if (this.checkForUser()) throw Object.assign(new Error('The user moved the mouse, so this did not happen. Look at the screen again.'), { takeover: true });
      t = Math.min(1, (performance.now() - began) / duration);
      const eased = 1 - (1 - t) ** 3;
      const at = { x: Math.round(from.x + (point.x - from.x) * eased), y: Math.round(from.y + (point.y - from.y) * eased) };
      const physical = toPhysical(at);
      native.moveMouse(physical.x, physical.y);
      this.lastSet = native.getMousePos();
      this.emit('move', at);
      await sleep(10);
    }
  }

  async click(point, { button = 'left', double = false }, signal) {
    if (!['left', 'right', 'middle'].includes(button)) throw new Error('button must be left, right or middle.');
    await this.moveTo(point, signal);
    this.emit('press', point);
    native.mouseClick(button, Boolean(double));
  }

  async drag(from, to, signal) {
    await this.moveTo(from, signal);
    native.mouseToggle('down', 'left');
    try { await sleep(80); await this.moveTo(to, signal); await sleep(80); } finally { native.mouseToggle('up', 'left'); }
  }

  async scroll(point, direction, amount = 5, signal) {
    const vector = { up: [0, 1], down: [0, -1], left: [-1, 0], right: [1, 0] }[direction];
    if (!vector) throw new Error('direction must be up, down, left or right.');
    const notches = Math.min(Math.max(Math.round(Number(amount) || 5), 1), 50);
    await this.moveTo(point, signal);
    // Windows and macOS count in finer units than X11's whole notches.
    const unit = { win32: 120, darwin: 40, linux: 1 }[process.platform];
    for (let i = 0; i < notches; i++) {
      signal.throwIfAborted();
      native.scrollMouse(vector[0] * unit, vector[1] * unit);
      await sleep(16);
    }
  }

  async type(text, signal) {
    if (typeof text !== 'string' || !text) throw new Error('Text is required.');
    // The X11 driver drops Shift, so on Linux only the plainest text is typed key by key.
    const typeable = process.platform === 'linux' ? /^[a-zA-Z0-9 ]*$/ : /^[\x20-\x7e]*$/;
    if (typeable.test(text)) {
      for (const piece of text.match(/.{1,40}/g)) {
        signal.throwIfAborted();
        native.typeString(piece);
        await sleep(4);
      }
      return;
    }
    // Everything else goes through the clipboard, which is then put back.
    const saved = await copyClipboard();
    await clipboard.writeText(text);
    await sleep(60);
    native.keyTap('v', process.platform === 'darwin' ? 'meta' : 'control');
    await sleep(350);
    if (saved.length) await clipboard.write(saved).catch(() => {}); else clipboard.clear();
  }

  press(keys) {
    const { key, modifiers } = parseKeys(keys);
    native.keyTap(key, modifiers);
  }
}

module.exports = { Hands, parseKeys, sleep };
