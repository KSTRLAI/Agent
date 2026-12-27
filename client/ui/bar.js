import { canopy } from './canopy.js';
import { Recorder } from './recorder.js';

const $ = (id) => document.getElementById(id);
const surface = $('surface');
const prompt = $('prompt');
const thread = $('thread');

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text != null) node.textContent = text;
  return node;
}

const ICONS = {
  mic: 'M9 2.5a2.2 2.2 0 0 0-2.2 2.2v4a2.2 2.2 0 0 0 4.4 0v-4A2.2 2.2 0 0 0 9 2.5ZM4 8.7a5 5 0 0 0 10 0M9 13.7v2',
  send: 'M9 14.5v-11M4.5 8 9 3.5 13.5 8',
  gear: 'M3 5.5h6M13 5.5h2M3 12.5h2M9 12.5h6M11 3.7v3.6M7 10.7v3.6',
  close: 'M5 5l8 8M13 5l-8 8',
  stop: 'M5.5 5.5h7v7h-7Z',
};
for (const [id, d] of Object.entries(ICONS)) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('viewBox', '0 0 18 18');
  svg.setAttribute('aria-hidden', 'true');
  const path = document.createElementNS('http://www.w3.org/2000/svg', 'path');
  path.setAttribute('d', d);
  if (id === 'stop') path.setAttribute('fill', 'currentColor');
  svg.append(path);
  $(id).append(svg);
}
const mark = canopy();
$('mark').append(mark.svg);

const state = {
  paired: false, online: false, working: false, yours: false, listening: false, thinking: false,
  voice: false, model: '', problem: '', threadOpen: false, settingsOpen: false, approval: null, caption: '',
};
let steps = new Map();
let speech = null;

function render() {
  const { paired, online, working, yours, listening } = state;
  surface.dataset.state = listening ? 'listening' : !online ? 'offline' : yours && working ? 'yours' : state.approval ? 'asking' : working ? 'working' : 'idle';
  prompt.disabled = !online || state.thinking;
  prompt.placeholder = !paired ? 'Not connected' : !online ? 'Connecting to your host' : listening ? 'Listening'
    : state.thinking ? 'Writing down what you said' : working ? 'Change direction' : 'What should I do?';
  $('row').classList.toggle('busy', working);
  $('yours').hidden = !(yours && working);
  $('mic').hidden = !(state.voice && online);
  $('mic').setAttribute('aria-label', listening ? 'Finish speaking' : 'Speak');
  $('send').hidden = working && !prompt.value.trim();
  $('send').disabled = !online || !prompt.value.trim();
  $('stop').hidden = !working;
  $('gear').hidden = !paired;
  $('setup').hidden = paired;
  $('settings').hidden = !(paired && state.settingsOpen);
  $('gear').setAttribute('aria-expanded', String(state.settingsOpen));
  $('approval').hidden = !state.approval;
  const wasHidden = thread.hidden;
  thread.hidden = !(paired && state.threadOpen && !state.settingsOpen && thread.childElementCount);
  if (wasHidden && !thread.hidden) thread.scrollTop = thread.scrollHeight;
  // With the activity folded away, one line still says what is going on.
  const line = state.problem || (thread.hidden && !state.settingsOpen && !state.approval ? state.caption : '');
  $('notice').hidden = !(paired && line);
  $('notice').textContent = line;
  $('mark').setAttribute('aria-expanded', String(!thread.hidden));
  $('host').textContent = online ? `Connected, using ${state.model}` : 'Not connected right now';
}

const ask = (name, ...args) => updraft.request(name, ...args).catch((error) => { state.problem = error.message; render(); });

function follow(change) {
  const atEnd = thread.scrollHeight - thread.scrollTop - thread.clientHeight < 40;
  const result = change();
  if (atEnd) thread.scrollTop = thread.scrollHeight;
  return result;
}
const add = (node) => follow(() => { thread.append(node); return node; });

function diffView({ removed, added, plus, minus }) {
  const pre = el('pre');
  for (const line of removed) pre.append(el('span', 'del', line));
  for (const line of added) pre.append(el('span', 'add', line));
  const hidden = plus + minus - removed.length - added.length;
  if (hidden > 0) pre.append(el('span', '', `${hidden} more changed lines`));
  return pre;
}

function stepView(step) {
  const body = step.diff ? diffView(step.diff) : step.output ? el('pre', '', step.output) : null;
  const node = el(body ? 'details' : 'div', 'step');
  node.dataset.state = step.state;
  const head = el(body ? 'summary' : 'div');
  head.append(el('span', 'dot'), el('span', 'title', step.title));
  const tail = el('span', 'tail');
  if (step.state === 'asking') tail.textContent = 'Waiting for you';
  else if (step.state === 'denied') tail.textContent = 'Declined';
  else if (step.state === 'stopped') tail.textContent = 'Stopped';
  else if (step.diff && step.state === 'done') tail.append(el('span', 'plus', `+${step.diff.plus}`), ' ', el('span', 'minus', `−${step.diff.minus}`));
  head.append(tail);
  node.append(head);
  if (step.note) node.append(el('p', step.state === 'failed' ? 'note' : 'note calm', step.note));
  if (body) node.append(body);
  return node;
}

function showApproval(request) {
  state.approval = request;
  const box = $('approval');
  box.replaceChildren();
  if (request) {
    box.append(el('h1', '', request.question));
    if (request.diff || request.command === undefined || request.canRemember === false) box.append(el('p', '', request.title));
    if (request.where && !request.title.includes(request.where)) box.append(el('p', 'where', `In ${request.where}`));
    if (request.command) box.append(el('pre', '', request.command));
    if (request.diff) box.append(diffView(request.diff));
    const choices = el('div', 'choices');
    const choice = (label, answer, className) => {
      const button = el('button', className, label);
      button.type = 'button';
      button.onclick = () => ask('answer', request.id, answer);
      choices.append(button);
    };
    choice(request.canRemember ? 'Allow once' : 'Go ahead', 'once', 'primary');
    if (request.canRemember) choice('Allow for this task', 'task');
    choice('Don’t allow', 'deny');
    box.append(choices);
  }
}

const events = {
  focus: () => { if (state.paired) prompt.focus(); else $('link').focus(); },
  connecting: () => { state.online = false; state.problem = ''; },
  online: ({ model, voice }) => { Object.assign(state, { online: true, problem: '', model, voice }); setTimeout(events.focus); },
  offline: (problem) => { Object.assign(state, { online: false, thinking: false, problem }); recorder.cancel(); state.listening = false; },
  task: ({ text }) => {
    Object.assign(state, { working: true, threadOpen: true, settingsOpen: false, problem: '', caption: '' });
    state.folded = false;
    steps = new Map();
    speech = null;
    add(el('p', 'you', text));
    setTimeout(() => { thread.scrollTop = thread.scrollHeight; });
  },
  steer: ({ text }) => { speech = null; add(el('p', 'you', text)); },
  say: (delta) => follow(() => {
    speech ??= thread.appendChild(el('p', 'says'));
    speech.textContent = (speech.textContent + delta).trimStart();
    state.caption = speech.textContent;
  }),
  step: (step) => follow(() => {
    if (step.state === 'running') state.caption = step.title;
    // Get out of the way of the app being used, once, unless the user reopens it.
    if ((step.kind === 'control' || step.pointsOut) && step.state === 'running' && !state.folded) Object.assign(state, { folded: true, threadOpen: false });
    if (speech && !speech.textContent.trim()) speech.remove();
    speech = null;
    const view = stepView(step);
    const old = steps.get(step.id);
    if (old) { if (old.open) view.open = true; old.replaceWith(view); } else thread.append(view);
    steps.set(step.id, view);
  }),
  approval: showApproval,
  yours: (yours) => { state.yours = yours; },
  transcript: ({ text, error }) => {
    state.thinking = false;
    if (error) state.problem = `Your speech could not be transcribed. ${error}`;
    else if (!text) state.problem = 'Nothing was heard. Try again a little closer to the microphone.';
    else { state.problem = ''; ask('send', text); }
  },
  done: ({ error, stopped }) => {
    state.working = false;
    state.yours = false;
    speech = null;
    if (error || stopped) {
      state.caption = error || 'Stopped.';
      add(el('p', error ? 'says error' : 'says', state.caption));
    }
    if (!prompt.disabled) prompt.focus();
  },
};
updraft.on((type, data) => { events[type]?.(data); render(); });

// Controls

$('row').onsubmit = (event) => {
  event.preventDefault();
  const text = prompt.value.trim();
  if (!text || !state.online) return;
  prompt.value = '';
  ask('send', text);
  render();
};
prompt.oninput = render;
prompt.onkeydown = (event) => { if (event.key === 'Escape' && !state.working) { if (prompt.value) { prompt.value = ''; render(); } else ask('hide'); } };
$('stop').onclick = () => ask('stop');
$('close').onclick = () => { if (state.working) { state.threadOpen = false; render(); } else { state.caption = ''; ask('hide'); } };
$('mark').onclick = () => { state.settingsOpen = false; state.threadOpen = !state.threadOpen; render(); };
$('gear').onclick = () => { state.settingsOpen = !state.settingsOpen; render(); };

const recorder = new Recorder((level) => mark.gores.forEach((gore, i) => {
  // The middle panel answers first, then the sides as it gets louder.
  const reach = 1 - Math.abs(i - 2) * 0.3;
  gore.style.opacity = state.listening ? String(0.22 + 0.78 * Math.min(1, Math.max(0, level * 2.4 * reach))) : '';
}));
$('mic').onclick = async () => {
  try {
    if (!state.listening) {
      if (!await updraft.request('microphone')) throw new Error('Updraft isn\'t allowed to use the microphone. Turn it on in System Settings.');
      await recorder.start();
      Object.assign(state, { listening: true, problem: '' });
    } else {
      state.listening = false;
      state.thinking = true;
      render();
      await updraft.request('audio', await recorder.finish());
    }
  } catch (error) {
    Object.assign(state, { listening: false, thinking: false, problem: error.name === 'NotFoundError' ? 'No microphone was found.' : error.message });
  }
  render();
};

function applySettings(settings) {
  if (!settings) return;
  state.paired = settings.paired;
  $('workspace').textContent = settings.workspace;
  document.querySelector(`input[name=mode][value=${settings.mode}]`).checked = true;
  $('keys').textContent = `${settings.shortcut} shows and hides this bar. Esc twice stops a task. Moving your mouse pauses it.`;
}
$('pair').onsubmit = async (event) => {
  event.preventDefault();
  $('pairError').hidden = true;
  try {
    applySettings(await updraft.request('pair', $('link').value));
    $('link').value = '';
  } catch (error) {
    $('pairError').textContent = error.message;
    $('pairError').hidden = false;
  }
  render();
};
$('pick').onclick = async () => { applySettings(await ask('workspace')); render(); };
$('unpair').onclick = async () => { applySettings(await ask('unpair')); Object.assign(state, { online: false, settingsOpen: false, problem: '' }); render(); $('link').focus(); };
for (const radio of document.querySelectorAll('input[name=mode]')) radio.onchange = () => ask('mode', radio.value);

new ResizeObserver(() => updraft.request('resize', surface.offsetHeight + 20)).observe(surface);
applySettings(await ask('ready'));
render();
