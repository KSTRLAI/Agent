const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { app, BrowserWindow, Menu, Tray, desktopCapturer, dialog, globalShortcut, ipcMain, nativeImage, safeStorage, screen, session, shell, systemPreferences } = require('electron');
const { Executor } = require('./executor');
const { Hands, sleep } = require('./hands');
const { Link, parseLink } = require('./link');
const { MODES, tidy } = require('./policy');
const { killAll } = require('./files');

const isMac = process.platform === 'darwin';
const SHORTCUT = isMac ? 'Control+Space' : 'Control+Shift+Space';
const BAR = { width: 600, top: 10 };
const SHOT_WIDTH = 1280;
const ui = (file) => path.join(__dirname, '..', 'ui', file);

let bar;
let overlay;
let tray;
let link;
let task = null; // { id, abort }
let nextTask = Date.now();
let online = false;
const approvals = new Map();
const hands = new Hands();

// Settings

const settingsPath = () => path.join(app.getPath('userData'), 'settings.json');
let settings = { workspace: path.join(os.homedir(), 'Updraft'), mode: 'balanced', link: '' };

function loadSettings() {
  try {
    const saved = JSON.parse(fs.readFileSync(settingsPath(), 'utf8'));
    if (typeof saved.workspace === 'string') settings.workspace = saved.workspace;
    if (MODES.includes(saved.mode)) settings.mode = saved.mode;
    if (saved.sealed) settings.link = safeStorage.decryptString(Buffer.from(saved.sealed, 'base64'));
    else if (saved.link) settings.link = saved.link;
  } catch (error) {
    if (error.code !== 'ENOENT') console.error('Settings could not be read:', error.message);
  }
}

function saveSettings() {
  const { workspace, mode } = settings;
  const secret = safeStorage.isEncryptionAvailable()
    ? { sealed: safeStorage.encryptString(settings.link).toString('base64') } : { link: settings.link };
  fs.mkdirSync(path.dirname(settingsPath()), { recursive: true });
  fs.writeFileSync(settingsPath(), JSON.stringify({ workspace, mode, ...secret }), { mode: 0o600 });
}

const publicSettings = () => ({ workspace: tidy(settings.workspace), mode: settings.mode, paired: Boolean(settings.link), shortcut: SHORTCUT.replaceAll('+', ' '), mac: isMac });

// Windows

const toBar = (type, data) => { if (bar && !bar.isDestroyed()) bar.webContents.send('event', type, data); };
const toOverlay = (type, data) => { if (overlay && !overlay.isDestroyed()) overlay.webContents.send('event', type, data); };

function makeWindow(file, options) {
  const win = new BrowserWindow({
    frame: false, transparent: true, resizable: false, hasShadow: false, skipTaskbar: true, show: false,
    fullscreenable: false, maximizable: false, minimizable: false, alwaysOnTop: true, ...options,
    webPreferences: { preload: path.join(__dirname, 'preload.js'), contextIsolation: true, sandbox: true, nodeIntegration: false },
  });
  win.setAlwaysOnTop(true, 'screen-saver');
  win.setVisibleOnAllWorkspaces(true, { visibleOnFullScreen: true });
  // Keeps our own windows out of the screenshots the model sees, where the system supports it.
  win.setContentProtection(!process.env.UPDRAFT_VISIBLE);
  win.webContents.setWindowOpenHandler(() => ({ action: 'deny' }));
  win.webContents.on('will-navigate', (event) => event.preventDefault());
  win.loadFile(ui(file));
  return win;
}

function layout() {
  const { bounds, workArea } = screen.getPrimaryDisplay();
  overlay.setBounds(bounds);
  const [, height] = bar.getSize();
  bar.setBounds({ x: Math.round(workArea.x + (workArea.width - BAR.width) / 2), y: workArea.y + BAR.top, width: BAR.width, height });
}

function createWindows() {
  overlay = makeWindow('overlay.html', { focusable: false, enableLargerThanScreen: true, ...(isMac && { type: 'panel' }) });
  overlay.setIgnoreMouseEvents(true);
  bar = makeWindow('bar.html', { width: BAR.width, height: 90, ...(isMac && { type: 'panel' }) });
  layout();
  overlay.once('ready-to-show', () => overlay.showInactive());
  bar.once('ready-to-show', () => showBar());
  bar.on('close', (event) => { if (!app.quitting) { event.preventDefault(); hideBar(); } });
  for (const change of ['display-metrics-changed', 'display-added', 'display-removed']) screen.on(change, layout);
}

function showBar() { bar.show(); bar.focus(); toBar('focus'); }
function hideBar() { if (!task) bar.hide(); }
function toggleBar() { if (bar.isVisible() && bar.isFocused()) hideBar(); else showBar(); }

// Tasks

const executor = new Executor({
  settings: () => settings,
  ui: {
    step: (entry) => toBar('step', entry),
    annotate: (shape) => toOverlay('annotate', shape),
    clear: () => toOverlay('clear'),
    approve: (request, signal) => new Promise((resolve, reject) => {
      const settle = (answer) => { approvals.delete(request.id); signal.removeEventListener('abort', onAbort); toBar('approval', null); resolve(answer); };
      const onAbort = () => { approvals.delete(request.id); toBar('approval', null); reject(new Error('stopped')); };
      signal.addEventListener('abort', onAbort, { once: true });
      approvals.set(request.id, settle);
      if (!bar.isVisible()) bar.showInactive();
      toBar('approval', request);
    }),
  },
  desktop: {
    hands,
    capture,
    open: async (target) => {
      if (/^https?:/i.test(target)) return shell.openExternal(target);
      const failure = await shell.openPath(target);
      if (failure) throw new Error(failure);
    },
    // The model must never be able to press its own Allow button, so while it
    // acts, clicks fall through the bar and the bar can't hold the keyboard.
    pointer: async (act) => {
      needsAccessibility();
      toOverlay('control', true);
      bar.setIgnoreMouseEvents(true);
      try { await act(); await sleep(40); } finally { bar.setIgnoreMouseEvents(false); }
    },
    keyboard: async (act) => {
      needsAccessibility();
      toOverlay('control', true);
      bar.setFocusable(false);
      if (bar.isFocused()) bar.blur();
      globalShortcut.unregister('Escape');
      globalShortcut.unregister(SHORTCUT);
      try {
        await sleep(120);
        if (bar.isFocused()) throw new Error('Click into the app first, so it has keyboard focus.');
        await act();
        await sleep(60);
      } finally {
        bar.setFocusable(true);
        bar.setAlwaysOnTop(true, 'screen-saver');
        bar.setSkipTaskbar(true);
        globalShortcut.register(SHORTCUT, toggleBar);
        if (task) globalShortcut.register('Escape', onEscape);
      }
    },
  },
});

function needsAccessibility() {
  if (isMac && !systemPreferences.isTrustedAccessibilityClient(true)) {
    throw new Error('macOS has not allowed Updraft to control this Mac. The user needs to turn it on in System Settings, Privacy & Security, Accessibility.');
  }
}

async function capture() {
  if (isMac && systemPreferences.getMediaAccessStatus('screen') === 'denied') {
    throw new Error('macOS has not allowed screen recording. The user needs to turn it on in System Settings, Privacy & Security, Screen Recording.');
  }
  const display = screen.getPrimaryDisplay();
  const width = Math.min(SHOT_WIDTH, display.size.width);
  const height = Math.round((width * display.size.height) / display.size.width);
  const sources = await desktopCapturer.getSources({ types: ['screen'], thumbnailSize: { width, height } });
  const source = sources.find((s) => s.display_id === String(display.id)) ?? sources[0];
  if (!source || source.thumbnail.isEmpty()) throw new Error('The screen could not be captured.');
  const shot = source.thumbnail.resize({ width, height });
  return { width, height, data: shot.toJPEG(78).toString('base64') };
}

let lastEscape = 0;
function onEscape() {
  if (Date.now() - lastEscape < 1000) { lastEscape = 0; return stopTask(); }
  lastEscape = Date.now();
  // The grab swallowed this press, so hand it on to the app that was meant to get it.
  globalShortcut.unregister('Escape');
  hands.press('escape');
  setTimeout(() => { if (task) globalShortcut.register('Escape', onEscape); }, 40);
}

function startTask(text) {
  if (!online) return;
  stopTask();
  task = { id: nextTask++, abort: new AbortController() };
  executor.reset();
  hands.start();
  toOverlay('clear');
  globalShortcut.register('Escape', onEscape);
  toBar('task', { text });
  link.send({ t: 'task', id: task.id, text });
}

function endTask(outcome) {
  if (!task) return;
  task.abort.abort();
  task = null;
  executor.reset();
  hands.stop();
  globalShortcut.unregister('Escape');
  toOverlay('control', false);
  toBar('done', outcome);
}

function stopTask() {
  if (!task) return;
  link?.send({ t: 'stop' });
  endTask({ stopped: true });
}

async function onHostMessage(msg) {
  if (msg.t === 'welcome') {
    online = true;
    return toBar('online', { model: String(msg.model), voice: Boolean(msg.voice) });
  }
  if (msg.t === 'transcript') return toBar('transcript', { text: msg.text, error: msg.error });
  // Nothing happens on this computer outside a task its user started.
  if (!task || msg.task !== task.id) return;
  if (msg.t === 'say') toBar('say', String(msg.delta));
  else if (msg.t === 'done') endTask({ error: msg.error });
  else if (msg.t === 'call' && Number.isInteger(msg.id)) {
    const { id: current, abort } = task;
    const args = msg.args && typeof msg.args === 'object' ? msg.args : {};
    const result = await executor.run({ id: msg.id, name: String(msg.name), args }, abort.signal);
    if (task?.id === current) link.send({ t: 'result', id: msg.id, ...result });
  }
}

function connect() {
  link?.close();
  endTask({ stopped: true });
  online = false;
  if (!settings.link) return;
  toBar('connecting');
  const shellName = process.platform === 'win32' ? 'cmd.exe' : '/bin/sh';
  link = new Link(settings.link, () => ({ t: 'hello', name: os.hostname(), platform: `${os.type()} ${os.release()}`, shell: shellName, workspace: settings.workspace }));
  link.on('message', onHostMessage);
  link.on('down', (reason) => { online = false; endTask({ error: 'The connection to the host dropped.' }); toBar('offline', reason); });
  link.open();
}

// Bar requests

const requests = {
  ready: () => { if (settings.link) connect(); return publicSettings(); },
  resize: (height) => { if (Number.isFinite(height)) bar.setSize(BAR.width, Math.min(Math.max(Math.ceil(height), 60), screen.getPrimaryDisplay().workArea.height - BAR.top)); },
  send: (text) => {
    const message = String(text).trim();
    if (!message) return;
    if (task) { link.send({ t: 'steer', text: message }); toBar('steer', { text: message }); } else startTask(message);
  },
  stop: stopTask,
  hide: hideBar,
  clear: () => { stopTask(); link?.send({ t: 'reset' }); toOverlay('clear'); },
  answer: (id, answer) => approvals.get(id)?.(answer),
  audio: (data) => link?.send({ t: 'audio', data: String(data) }),
  microphone: () => (isMac ? systemPreferences.askForMediaAccess('microphone') : true),
  pair: (text) => { parseLink(text); settings.link = String(text).trim(); saveSettings(); connect(); return publicSettings(); },
  unpair: () => { stopTask(); link?.close(); online = false; settings.link = ''; saveSettings(); return publicSettings(); },
  mode: (mode) => { if (MODES.includes(mode)) { settings.mode = mode; saveSettings(); } return publicSettings(); },
  workspace: async () => {
    const picked = await dialog.showOpenDialog(bar, { title: 'Choose the workspace folder', defaultPath: settings.workspace, properties: ['openDirectory', 'createDirectory'] });
    if (!picked.canceled) { settings.workspace = picked.filePaths[0]; saveSettings(); if (settings.link) connect(); }
    return publicSettings();
  },
};

ipcMain.handle('request', async (event, name, ...args) => {
  if (event.sender !== bar.webContents || !Object.hasOwn(requests, name)) throw new Error('Not allowed.');
  try { return { value: await requests[name](...args) }; } catch (error) { return { error: error.message }; }
});

// App

if (!app.requestSingleInstanceLock()) app.quit();
else {
  app.on('second-instance', () => showBar());
  app.on('window-all-closed', () => {});
  app.on('before-quit', () => { app.quitting = true; });
  app.on('will-quit', () => { stopTask(); link?.close(); killAll(); globalShortcut.unregisterAll(); });
  app.whenReady().then(() => {
    if (isMac) app.dock?.hide();
    loadSettings();
    fs.mkdirSync(settings.workspace, { recursive: true });
    session.defaultSession.setPermissionRequestHandler((contents, permission, done) => done(contents === bar?.webContents && permission === 'media'));
    session.defaultSession.setPermissionCheckHandler((contents, permission) => contents === bar?.webContents && permission === 'media');
    hands.on('move', (point) => toOverlay('move', point));
    hands.on('press', (point) => toOverlay('press', point));
    hands.on('yours', (yours) => { toBar('yours', yours); toOverlay('yours', yours); });
    createWindows();
    globalShortcut.register(SHORTCUT, toggleBar);
    const icon = nativeImage.createFromPath(ui(isMac ? 'trayTemplate.png' : 'tray.png'));
    if (isMac) icon.setTemplateImage(true);
    tray = new Tray(icon);
    tray.setToolTip('Updraft');
    tray.on('click', showBar);
    tray.setContextMenu(Menu.buildFromTemplate([
      { label: 'Show Updraft', click: showBar },
      { label: 'Stop', click: stopTask },
      { type: 'separator' },
      { label: 'Quit Updraft', click: () => app.quit() },
    ]));
  });
}
