import { html, render, useState, useEffect, useRef } from './vendor/preact.js';
import { Marked } from './vendor/marked.js';
import DOMPurify from './vendor/purify.js';
import hljs from './vendor/highlight.js';

// ---- helpers

const api = async (path, opt = {}) => {
  if (opt.json !== undefined) opt = { method: 'POST', ...opt, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(opt.json) };
  const r = await fetch(path, opt);
  if (!r.ok) {
    let e = await r.text();
    try { e = JSON.parse(e).error || e; } catch { /* plain text */ }
    throw new Error(e || r.statusText);
  }
  const t = await r.text();
  return t ? JSON.parse(t) : null;
};

// ndjson calls fn with each object of a streamed reply.
async function ndjson(path, opt, fn) {
  const r = await fetch(path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, ...opt });
  if (!r.ok) {
    const t = await r.text();
    let m = t;
    try { m = JSON.parse(t).error; } catch { /* plain text */ }
    throw new Error(m || r.statusText);
  }
  const rd = r.body.pipeThrough(new TextDecoderStream()).getReader();
  for (let buf = ''; ;) {
    const { done, value } = await rd.read();
    if (done) return;
    const lines = (buf + value).split('\n');
    buf = lines.pop();
    for (const l of lines) if (l) fn(JSON.parse(l));
  }
}

const size = n => { let i = 0; while (n >= 1000 && i < 3) { n /= 1000; i++; } return `${n >= 100 || !i ? n.toFixed(0) : n.toFixed(1)} ${['B', 'KB', 'MB', 'GB'][i]}`; };
const secs = ms => ms < 1000 ? `${Math.round(ms)} ms` : ms < 60000 ? `${(ms / 1000).toFixed(1)} s` : `${Math.floor(ms / 60000)} min ${Math.round(ms % 60000 / 1000)} s`;
const count = n => (n || 0).toLocaleString();
const short = n => n.replace(/^hf\.co\//, '').replace(/:latest$/, '');
const copy = async t => {
  try { await navigator.clipboard.writeText(t); toast('Copied'); } catch { toast('The browser blocked copying'); }
};

const P = {
  plus: 'M12 5v14M5 12h14', send: 'M12 19V5M6 11l6-6 6 6', stop: 'M7 7h10v10H7z', chat: 'M4 5h16v11H9l-5 4z', cube: 'M12 3l8 4.5v9L12 21l-8-4.5v-9zM4 7.5l8 4.5 8-4.5M12 12v9',
  pulse: 'M3 12h4l3-8 4 16 3-8h4', plug: 'M9 3v5M15 3v5M6 8h12v3a6 6 0 0 1-12 0zM12 17v4', gear: 'M4 7h10M18 7h2M4 17h2M10 17h10M14 5v4M8 15v4', copy: 'M9 9h11v11H9zM5 15H4V4h11v1',
  edit: 'M4 20l1-4L16 5l3 3L8 19zM14 7l3 3', trash: 'M5 7h14M10 7V4h4v3M7 7l1 13h8l1-13', chev: 'M9 6l6 6-6 6', down: 'M12 4v11M7 11l5 5 5-5M5 20h14', globe: 'M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18zM3 12h18M12 3c3 3 3 15 0 18M12 3c-3 3-3 15 0 18',
  bulb: 'M9 18h6M10 21h4M8.5 15a6 6 0 1 1 7 0v1h-7z', redo: 'M20 11a8 8 0 1 0-2 6M20 5v6h-6', x: 'M6 6l12 12M18 6L6 18', menu: 'M4 7h16M4 12h16M4 17h16', file: 'M7 3h7l4 4v14H7zM14 3v4h4', clip: 'M20 11l-8.5 8.5a5 5 0 0 1-7-7L13 4a3.4 3.4 0 0 1 5 5l-8.5 8.5a1.7 1.7 0 0 1-2.4-2.4L15 7',
};
const Icon = ({ n, c = '' }) => html`<svg class="i ${c}" viewBox="0 0 24 24" aria-hidden="true"><path d=${P[n]} /></svg>`;

// ---- shared state

const S = { chats: [], models: [], settings: null, system: null, pulls: [], act: null, loaded: [], open: {}, live: {}, toast: '', history: [] };
const subs = new Set();
const changed = () => { for (const f of subs) f(); };
const useStore = () => { const [, set] = useState(0); useEffect(() => { const f = () => set(x => x + 1); subs.add(f); return () => subs.delete(f); }, []); };
let toastTimer;
function toast(t) { S.toast = t; clearTimeout(toastTimer); toastTimer = setTimeout(() => { S.toast = ''; changed(); }, 4000); changed(); }
const guard = f => async (...a) => { try { return await f(...a); } catch (e) { toast(e.message); } };

const loadChats = async () => { S.chats = await api('/ui/api/chats'); changed(); };
const loadModels = async () => { S.models = (await api('/api/tags')).models; changed(); };
const loadSettings = async () => { S.settings = await api('/ui/api/settings'); changed(); };
const loadSystem = async () => { S.system = await api('/ui/api/system'); changed(); };
const saveSettings = guard(async v => { S.settings = await api('/ui/api/settings', { json: v }); changed(); });

let polling = false;
async function watchPulls() {
  if (polling) return;
  polling = true;
  try {
    for (; ;) {
      const before = S.pulls;
      S.pulls = await api('/ui/api/pulls') || [];
      if (S.pulls.some(p => p.done && !p.error && !before.some(b => b.name === p.name && b.done))) await loadModels();
      changed();
      if (!S.pulls.some(p => !p.done)) return;
      await new Promise(r => setTimeout(r, 500));
    }
  } finally { polling = false; }
}
const pull = guard(async name => { await api('/ui/api/pulls', { json: { name } }); await watchPulls(); });
const cancelPull = guard(async name => { await api('/ui/api/pulls?name=' + encodeURIComponent(name), { method: 'DELETE' }); await watchPulls(); });

const chatModels = () => S.models.filter(m => (m.capabilities || []).includes('completion'));
function currentModel() {
  const ms = chatModels(), want = S.settings?.settings.selected_model;
  return ms.find(m => m.name === want) || ms[0];
}
const can = (m, c) => !!m && (m.capabilities || []).includes(c);

function listen() {
  const es = new EventSource('/ui/api/activity');
  es.onmessage = e => { const d = JSON.parse(e.data); S.act = d.activity; S.loaded = d.loaded; changed(); };
}
setInterval(() => {
  S.history.push({ t: Date.now(), v: S.act?.active.length ? S.act.tps : 0 });
  if (S.history.length > 120) S.history.shift();
  if (location.hash === '#/activity') changed();
}, 500);

// ---- chatting

const newID = () => Array.from(crypto.getRandomValues(new Uint8Array(12)), b => b.toString(16).padStart(2, '0')).join('');

async function send(id, req) {
  const m = currentModel();
  if (!m) return toast('Download a model first');
  const chat = S.open[id] ||= { id, title: '', messages: [] };
  if (S.live[id]) return;
  if (req.index !== undefined) chat.messages = chat.messages.slice(0, req.index);
  if (req.regenerate) while (chat.messages.length && chat.messages.at(-1).role !== 'user') chat.messages.pop();
  else chat.messages.push({ role: 'user', content: req.content, attachments: req.attachments });
  const ctl = new AbortController();
  const live = S.live[id] = { ctl, phase: 'Loading ' + short(m.name), tokens: 0, tps: 0, now: 0 };
  let cur = null, queued = false;
  // Tokens can arrive faster than it is useful to redraw.
  const redraw = () => { if (!queued) { queued = true; setTimeout(() => { queued = false; changed(); }, 50); } };
  const reply = () => { if (!cur) chat.messages.push(cur = { role: 'assistant', content: '', thinking: '', model: m.name, streaming: true, began: Date.now() }); return cur; };
  const st = S.settings.settings;
  changed();
  try {
    await ndjson(`/ui/api/chats/${id}/send`, {
      signal: ctl.signal,
      body: JSON.stringify({ ...req, model: m.name, think: thinkValue(m, st.think), web_search: st.web_search && can(m, 'tools') }),
    }, e => {
      switch (e.type) {
        case 'start': chat.title = e.chat.title; loadChats(); break;
        case 'prompt': live.phase = `Reading prompt, ${count(e.done)} of ${count(e.total)} tokens`; break;
        case 'delta': {
          const c = reply();
          c.content += e.content; c.thinking += e.thinking; c.thinking_ms = e.thinking_ms;
          Object.assign(live, { phase: '', tokens: e.tokens, tps: e.tps, now: e.tps_now });
          break;
        }
        case 'tool_calls': case 'done':
          if (cur) chat.messages.pop();
          chat.messages.push(e.message); cur = null;
          if (e.type === 'tool_calls') live.phase = 'Using the web';
          break;
        case 'tool_result': chat.messages.push(e.message); live.phase = 'Reading results'; break;
        case 'error': cur = null; chat.messages.push({ role: 'assistant', content: '', error: e.error }); break;
      }
      redraw();
    });
  } catch (e) {
    if (e.name !== 'AbortError') chat.messages.push({ role: 'assistant', content: '', error: e.message });
  }
  if (cur) cur.streaming = false;
  delete S.live[id];
  changed();
  loadChats().catch(() => {});
}

const levels = m => /gpt-?oss/i.test(m?.details?.family + m?.name);
function thinkValue(m, v) {
  if (!can(m, 'thinking')) return null;
  if (levels(m)) return ['low', 'medium', 'high'].includes(v) ? v : 'medium';
  return v !== 'false';
}

// ---- markdown

let katexState = 0;
function math(tex, block) {
  if (window.katex) return window.katex.renderToString(tex, { displayMode: block, throwOnError: false });
  if (!katexState) {
    katexState = 1;
    const s = document.createElement('script');
    s.src = '/ui/vendor/katex.js'; s.onload = () => { cache.clear(); changed(); };
    document.head.append(s);
  }
  return esc(tex);
}
const esc = t => t.replace(/[&<>"']/g, c => `&#${c.charCodeAt(0)};`);
const marked = new Marked({ gfm: true, breaks: true });
marked.use({
  extensions: [
    { name: 'mathBlock', level: 'block', start: s => s.search(/\$\$|\\\[/), tokenizer(s) { const m = /^(?:\$\$([\s\S]+?)\$\$|\\\[([\s\S]+?)\\\])/.exec(s); if (m) return { type: 'mathBlock', raw: m[0], tex: m[1] ?? m[2] }; }, renderer: t => `<p>${math(t.tex, true)}</p>` },
    { name: 'mathInline', level: 'inline', start: s => s.search(/\$|\\\(/), tokenizer(s) { const m = /^(?:\\\(([\s\S]+?)\\\)|\$(?![\s\d$])([^$\n]+?)(?<!\s)\$(?!\d))/.exec(s); if (m) return { type: 'mathInline', raw: m[0], tex: m[1] ?? m[2] }; }, renderer: t => math(t.tex, false) },
  ],
  renderer: {
    code({ text, lang }) {
      const l = (lang || '').split(/\s/)[0];
      const body = l && hljs.getLanguage(l) ? hljs.highlight(text, { language: l }).value : esc(text);
      return `<div class="code"><button type="button" class="copy">Copy</button><pre><code>${body}</code></pre></div>`;
    },
  },
});
DOMPurify.addHook('afterSanitizeAttributes', n => { if (n.tagName === 'A') { n.setAttribute('target', '_blank'); n.setAttribute('rel', 'noopener noreferrer'); } });
const cache = new Map();
function toHTML(t, keep) {
  if (cache.has(t)) return cache.get(t);
  const h = DOMPurify.sanitize(marked.parse(t), { FORBID_TAGS: ['style', 'form', 'input'], ADD_ATTR: ['target'] });
  if (keep) { if (cache.size > 300) cache.clear(); cache.set(t, h); }
  return h;
}
const Markdown = ({ text, streaming }) => html`<div class="md" dangerouslySetInnerHTML=${{ __html: toHTML(text, !streaming) }} />`;
document.addEventListener('click', e => { if (e.target.matches?.('.code>.copy')) copy(e.target.parentNode.querySelector('code').textContent); });

// ---- chat page

const Attachment = ({ a, remove }) => html`<div class="att">
  ${a.type === 'image' ? html`<img src=${'data:image/*;base64,' + a.data} alt=${a.name} style="height:96px;border-radius:12px;display:block" />` : html`<div class="file"><${Icon} n="file" />${a.name}</div>`}
  ${remove && html`<button aria-label=${'Remove ' + a.name} onClick=${remove}><${Icon} n="x" /></button>`}</div>`;

const Stats = ({ s }) => html`<span class="stats num" tabindex="0"><b>${s.tps.toFixed(1)}</b> tok/s · ${count(s.tokens)} tokens · ${secs(s.total_ms)}
  <span class="pop small"><span>Generation</span><span>${s.tps.toFixed(1)} tok/s</span><span>Prompt</span><span>${count(s.prompt_tokens)} tokens</span>
  <span>From cache</span><span>${count(s.cached_tokens)} tokens</span><span>Prompt speed</span><span>${s.prompt_tps.toFixed(1)} tok/s</span>
  <span>First token</span><span>${secs(s.ttft_ms)}</span>${s.load_ms > 50 && html`<span>Model load</span><span>${secs(s.load_ms)}</span>`}</span></span>`;

function Thinking({ m }) {
  const busy = m.streaming && !m.content;
  return html`<details class="think" open=${busy}><summary><${Icon} n="chev" c="chev" />${busy ? 'Thinking…' : m.thinking_ms ? `Thought for ${secs(m.thinking_ms)}` : 'Thoughts'}</summary>
    <div class="body"><${Markdown} text=${m.thinking} streaming=${m.streaming} /></div></details>`;
}

function Tool({ m, call }) {
  let a = {};
  try { a = typeof call?.function.arguments === 'string' ? JSON.parse(call.function.arguments) : call?.function.arguments || {}; } catch { /* show without details */ }
  const what = m.tool_name === 'web_search' ? `Searched for “${a.query || ''}”` : m.tool_name === 'web_fetch' ? `Read ${a.url || 'a page'}` : m.tool_name;
  return html`<details class="tool"><summary><${Icon} n="globe" /><span class="ell">${what}</span></summary><pre>${m.content}</pre></details>`;
}

function Message({ m, i, id, last, calls, edit }) {
  if (m.role === 'tool') return html`<${Tool} m=${m} call=${calls[m.tool_call_id]} />`;
  if (m.role === 'user') return html`<div class="msg user">
    ${m.attachments?.length > 0 && html`<div class="thumbs">${m.attachments.map(a => html`<${Attachment} a=${a} />`)}</div>`}
    ${m.content && html`<div class="bubble">${m.content}</div>`}
    <div class="acts"><button aria-label="Copy message" onClick=${() => copy(m.content)}><${Icon} n="copy" /></button>
    <button aria-label="Edit message" disabled=${!!S.live[id]} onClick=${() => edit(i)}><${Icon} n="edit" /></button></div></div>`;
  return html`<div class="msg">
    ${m.thinking && html`<${Thinking} m=${m} />`}
    ${m.content && html`<${Markdown} text=${m.content} streaming=${m.streaming} />`}
    ${m.error && html`<div class="err" role="alert">${m.error}</div>`}
    ${!m.streaming && !m.tool_calls?.length && html`<div class="acts">
      ${m.content && html`<button aria-label="Copy reply" onClick=${() => copy(m.content)}><${Icon} n="copy" /></button>`}
      ${last && html`<button aria-label="Regenerate" disabled=${!!S.live[id]} onClick=${() => send(id, { regenerate: true })}><${Icon} n="redo" /></button>`}
      ${m.stats && html`<${Stats} s=${m.stats} />`}</div>`}</div>`;
}

function ModelPicker() {
  const [open, setOpen] = useState(false), [q, setQ] = useState(''), ref = useRef();
  const [rec, setRec] = useState([]);
  const m = currentModel();
  useEffect(() => {
    if (!open) return;
    setQ('');
    loadModels().catch(() => {});
    api('/ui/api/catalog').then(setRec).catch(() => {});
    const f = e => { if (!ref.current?.contains(e.target)) setOpen(false); };
    document.addEventListener('mousedown', f);
    return () => document.removeEventListener('mousedown', f);
  }, [open]);
  const hit = n => n.toLowerCase().includes(q.toLowerCase());
  const have = chatModels().filter(x => hit(x.name));
  const more = rec.filter(r => !r.tags?.includes('embedding') && !S.models.some(x => x.name.toLowerCase() === r.name.toLowerCase()) && hit(r.name + r.title));
  return html`<div class="pick" ref=${ref} onKeyDown=${e => { if (e.key === 'Escape') setOpen(false); }}>
    <button aria-haspopup="true" aria-expanded=${open} onClick=${() => setOpen(!open)}><span class="ell">${m ? short(m.name) : 'Choose a model'}</span><${Icon} n="chev" c="chev" /></button>
    ${open && html`<div class="menu"><input aria-label="Find model" placeholder="Find model…" value=${q} onInput=${e => setQ(e.target.value)} ref=${e => { if (e && !e.dataset.f) { e.dataset.f = 1; e.focus(); } }} />
      <div>${have.map(x => html`<button class=${x === m ? 'on' : ''} onClick=${() => { saveSettings({ selected_model: x.name }); setOpen(false); }}><span class="ell grow">${short(x.name)}</span><span class="mute small">${size(x.size)}</span></button>`)}
      ${more.map(x => html`<button class="mute" onClick=${() => { pull(x.name); location.hash = '#/models'; }}><span class="ell grow">${x.title}</span><span class="small">${size(x.size)}</span><${Icon} n="down" /></button>`)}
      ${!have.length && !more.length && html`<p class="mute small" style="padding:0 10px">No match. Search more on the Models page.</p>`}</div></div>`}</div>`;
}

function readFile(f) {
  return new Promise((ok, no) => {
    const r = new FileReader();
    r.onload = () => ok(r.result.slice(r.result.indexOf(',') + 1));
    r.onerror = () => no(r.error);
    r.readAsDataURL(f);
  });
}
// toPNG re-encodes formats the engine cannot decode.
async function toPNG(f) {
  const b = await createImageBitmap(f), c = document.createElement('canvas');
  c.width = b.width; c.height = b.height; c.getContext('2d').drawImage(b, 0, 0);
  return c.toDataURL('image/png').split(',')[1];
}

function Composer({ id, editing, stopEdit }) {
  const [text, setText] = useState(''), [files, setFiles] = useState([]), [drop, setDrop] = useState(false);
  const ta = useRef(), fi = useRef(), live = S.live[id], m = currentModel(), st = S.settings?.settings;
  const msg = editing !== null ? S.open[id]?.messages[editing] : null;
  useEffect(() => { ta.current?.focus(); setText(msg ? msg.content : ''); setFiles(msg?.attachments || []); }, [id, editing]);
  useEffect(() => { const e = ta.current; if (e) { e.style.height = 'auto'; e.style.height = Math.min(240, e.scrollHeight) + 'px'; } }, [text]);
  const add = guard(async list => {
    const out = [];
    for (const f of list) {
      if (f.size > 20e6) throw new Error(`${f.name} is larger than 20 MB`);
      const image = f.type.startsWith('image/');
      if (image) out.push({ name: f.name, type: 'image', data: /png|jpeg/.test(f.type) ? await readFile(f) : await toPNG(f) });
      else {
        if ((await f.slice(0, 8000).text()).includes('\0')) throw new Error(`${f.name} is not a text file or an image`);
        out.push({ name: f.name, type: 'text', data: await readFile(f) });
      }
    }
    setFiles(x => [...x, ...out]);
  });
  const go = () => {
    if (live) return live.ctl.abort();
    if (!text.trim() && !files.length) return;
    send(id, { content: text, attachments: files, ...(editing !== null ? { index: editing } : {}) });
    stopEdit(); setText(''); setFiles([]);
    if (location.hash !== '#/c/' + id) location.hash = '#/c/' + id;
  };
  const noVision = files.some(f => f.type === 'image') && m && !can(m, 'vision');
  const think = thinkValue(m, st?.think);
  return html`<div class="compose"><div class="col">
    <div class="livebar num" role="status">${live && (live.phase ? html`<span class="dot" />${live.phase}…` : html`<span class="dot" /><b>${live.now.toFixed(1)}</b> tok/s <span>· ${count(live.tokens)} tokens · average ${live.tps.toFixed(1)}</span>`)}
      ${!live && msg && html`Editing a message. What followed it will be replaced. <button class="btn alt" onClick=${stopEdit}>Cancel</button>`}
      ${!live && noVision && html`<span class="bad">${short(m.name)} cannot see images.</span>`}</div>
    <div class="box ${drop ? 'drop' : ''}" onDragOver=${e => { e.preventDefault(); setDrop(true); }} onDragLeave=${() => setDrop(false)} onDrop=${e => { e.preventDefault(); setDrop(false); add([...e.dataTransfer.files]); }}>
      ${files.length > 0 && html`<div class="thumbs" style="padding:6px 6px 10px">${files.map((a, i) => html`<${Attachment} a=${a} remove=${() => setFiles(files.filter((_, j) => j !== i))} />`)}</div>`}
      <textarea ref=${ta} rows="1" aria-label="Message" placeholder="Send a message" value=${text} onInput=${e => setText(e.target.value)}
        onPaste=${e => { const f = [...e.clipboardData.files]; if (f.length) { e.preventDefault(); add(f); } }}
        onKeyDown=${e => { if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); if (!live) go(); } if (e.key === 'Escape') { if (live) go(); else stopEdit(); } }} />
      <div class="tools">
        <button class="icon" aria-label="Attach files" title="Attach images or text files" onClick=${() => fi.current.click()}><${Icon} n="clip" /></button>
        <input ref=${fi} type="file" multiple hidden onChange=${e => { add([...e.target.files]); e.target.value = ''; }} />
        ${can(m, 'thinking') && (levels(m)
          ? html`<select class="small" style="background:none;border:0" aria-label="Thinking effort" value=${think} onChange=${e => saveSettings({ think: e.target.value })}><option value="low">Think: low</option><option value="medium">Think: medium</option><option value="high">Think: high</option></select>`
          : html`<button class="icon ${think ? 'on' : ''}" aria-pressed=${think} aria-label="Thinking" title=${think ? 'Thinking is on' : 'Thinking is off'} onClick=${() => saveSettings({ think: think ? 'false' : 'true' })}><${Icon} n="bulb" /></button>`)}
        ${can(m, 'tools') && st && !st.offline && html`<button class="icon ${st.web_search ? 'on' : ''}" aria-pressed=${st.web_search} aria-label="Web access"
          title=${S.settings.search_ready ? 'Let the model search the web' : 'Let the model open web pages. Set up a search provider in Settings to search.'} onClick=${() => saveSettings({ web_search: !st.web_search })}><${Icon} n="globe" /></button>`}
        <span class="grow" /><${ModelPicker} />
        <button class="send" aria-label=${live ? 'Stop' : 'Send'} disabled=${!live && !text.trim() && !files.length} onClick=${go}><${Icon} n=${live ? 'stop' : 'send'} /></button>
      </div></div></div></div>`;
}

function EngineNote() {
  const [p, setP] = useState(null);
  if (!S.system || S.system.engine.installed) return null;
  const go = async () => {
    setP({ status: 'Starting' });
    try { await ndjson('/ui/api/engine', {}, e => { if (e.error) throw new Error(e.error); setP(e); }); await loadSystem(); } catch (e) { toast(e.message); }
    setP(null);
  };
  return html`<div class="note"><b>The inference engine is not installed yet.</b><div class="small mute">Corral runs models with llama.cpp. The ${S.system.engine.suggested} build suits this machine.</div>
    ${p ? html`<${Progress} p=${p} />` : html`<button class="btn" style="margin-top:10px" onClick=${go}>Install engine</button>`}</div>`;
}
const Progress = ({ p }) => html`<div class="small num" style="margin-top:6px">${p.status}${p.total > 0 && ` · ${size(p.completed || 0)} of ${size(p.total)}`}
  <div class="prog"><i style=${{ width: (p.total ? 100 * (p.completed || 0) / p.total : 0) + '%' }} /></div></div>`;

function ChatPage({ id }) {
  const chat = S.open[id], box = useRef(), stick = useRef(true), [editing, setEditing] = useState(null);
  const known = !!chat || !!S.live[id];
  useEffect(() => {
    stick.current = true; setEditing(null);
    if (!known && location.hash.startsWith('#/c/')) api('/ui/api/chats/' + id).then(c => { c.messages ||= []; S.open[id] = c; changed(); }).catch(e => { toast(e.message); location.hash = '#/'; });
  }, [id]);
  useEffect(() => { const e = box.current; if (e && stick.current) e.scrollTop = e.scrollHeight; });
  const msgs = chat?.messages || [], calls = {};
  for (const m of msgs) for (const c of m.tool_calls || []) calls[c.id] = c;
  return html`<div class="scroll" ref=${box} onScroll=${e => { const t = e.currentTarget; stick.current = t.scrollHeight - t.scrollTop - t.clientHeight < 60; }}>
    <div class="col" style=${msgs.length ? '' : 'height:100%'}>${msgs.length ? msgs.map((m, i) => html`<${Message} key=${i} m=${m} i=${i} id=${id} last=${i === msgs.length - 1} calls=${calls} edit=${setEditing} />`)
      : html`<div class="empty"><img src="/ui/logo.svg" alt="" /><${EngineNote} />${S.settings && !chatModels().length && html`<div>No chat model is installed yet.</div><a class="btn" href="#/models">Get a model</a>`}</div>`}</div></div>
    <${Composer} id=${id} editing=${editing} stopEdit=${() => setEditing(null)} />`;
}

// ---- other pages

const Command = ({ text }) => html`<div class="cmd"><code>${text}</code><button class="icon" aria-label="Copy command" onClick=${() => copy(text)}><${Icon} n="copy" /></button></div>`;

function ModelsPage() {
  const [q, setQ] = useState(''), [res, setRes] = useState(null), [busy, setBusy] = useState(false), [repo, setRepo] = useState(null), [info, setInfo] = useState(null);
  const latest = useRef(0);
  useEffect(() => { loadModels().catch(() => {}); watchPulls().catch(() => {}); }, []);
  useEffect(() => {
    const n = ++latest.current;
    const t = setTimeout(async () => {
      setBusy(true);
      try { const r = await api('/ui/api/catalog?q=' + encodeURIComponent(q.trim())); if (n === latest.current) { setRes(r); setRepo(null); } } catch (e) { toast(e.message); }
      if (n === latest.current) setBusy(false);
    }, q ? 400 : 0);
    return () => clearTimeout(t);
  }, [q]);
  const openRepo = guard(async name => {
    if (repo?.name === name) return setRepo(null);
    setRepo({ name });
    const files = await api(`/ui/api/catalog?q=x&repo=${encodeURIComponent(name.replace('hf.co/', ''))}`);
    setRepo({ name, files });
  });
  const has = n => S.models.some(m => m.name.toLowerCase() === n.toLowerCase() || m.name.toLowerCase() === n.toLowerCase() + ':latest');
  const del = guard(async m => { if (confirm(`Remove ${m.name}? Its files are deleted from this machine.`)) { await api('/api/delete', { method: 'DELETE', body: JSON.stringify({ model: m.name }) }); await loadModels(); } });
  const show = guard(async m => setInfo(info?.name === m.name ? null : { name: m.name, ...await api('/api/show', { json: { model: m.name } }) }));
  const get = n => has(n) ? html`<span class="mute small">Installed</span>` : html`<button class="btn alt" disabled=${S.pulls.some(p => p.name === n && !p.done)} onClick=${() => pull(n)}>Download</button>`;
  return html`<div class="page"><h1>Models</h1><p>Models are stored in ${S.settings?.models_dir}.</p><${EngineNote} />
    ${S.pulls.filter(p => !p.done || p.error).map(p => html`<div class="note row"><div class="grow"><b class="ell">${short(p.name)}</b>${p.error ? html`<div class="small bad">${p.error}</div>` : html`<${Progress} p=${p} />`}</div>
      ${p.error && html`<button class="btn alt" onClick=${() => pull(p.name)}>Retry</button>`}<button class="icon" aria-label="Cancel download" onClick=${() => cancelPull(p.name)}><${Icon} n="x" /></button></div>`)}
    <h2>Installed</h2><div class="list">${S.models.map(m => html`<div class="item"><div class="grow"><button class="ell" style="font-weight:500;max-width:100%" onClick=${() => show(m)}>${short(m.name)}</button>
      <div class="small mute">${[m.details.parameter_size, m.details.quantization_level, size(m.size)].filter(Boolean).join(' · ')}</div></div>
      ${(m.capabilities || []).filter(c => c !== 'completion').map(c => html`<span class="tag">${c}</span>`)}
      ${can(m, 'completion') && html`<button class="btn alt" onClick=${() => { saveSettings({ selected_model: m.name }); location.hash = '#/'; }}>Chat</button>`}
      <button class="icon" aria-label=${'Remove ' + m.name} onClick=${() => del(m)}><${Icon} n="trash" /></button></div>
      ${info?.name === m.name && html`<div class="note small"><div class="tbl"><table><tbody>
        <tr><td>Architecture</td><td>${info.details.family}</td></tr><tr><td>Context length</td><td class="num">${count(info.details.context_length)}</td></tr>
        ${info.system && html`<tr><td>System</td><td style="white-space:normal">${info.system}</td></tr>`}${info.parameters && html`<tr><td>Parameters</td><td><pre style="margin:0">${info.parameters}</pre></td></tr>`}</tbody></table></div></div>`}`)}
      ${!S.models.length && html`<div class="item mute">Nothing yet. Download one below.</div>`}</div>
    <h2>Get models</h2><input class="in" id="find" aria-label="Search Hugging Face" placeholder="Search Hugging Face, or type a full name such as qwen3:8b" value=${q} onInput=${e => setQ(e.target.value)} />
    ${/[:/]/.test(q) && !/\s/.test(q.trim()) && html`<div class="item"><span class="grow ell">Download <b>${q.trim()}</b></span>${get(q.trim())}</div>`}
    <div class="list" style="margin-top:12px">${busy && html`<div class="item mute">Searching…</div>`}
      ${!busy && res?.map(r => html`<div class="item"><div class="grow"><b style="font-weight:500" class="ell">${r.title}</b><div class="small mute">${r.description}${r.downloads ? ` · ${count(r.downloads)} downloads` : ''}</div></div>
        ${(r.tags || []).map(t => html`<span class="tag">${t}</span>`)}${r.size ? html`<span class="small mute num">${size(r.size)}</span>${get(r.name)}` : html`<button class="btn alt" onClick=${() => openRepo(r.name)}>Versions</button>`}</div>
        ${repo?.name === r.name && html`<div class="note">${!repo.files ? 'Loading…' : repo.files.length ? repo.files.map(f => html`<div class="row" style="padding:4px 0"><span class="grow">${f.title}</span><span class="small mute num">${size(f.size)}</span>${get(f.name)}</div>`) : 'No single-file GGUF versions here.'}</div>`}`)}
      ${!busy && res && !res.length && html`<div class="item mute">Nothing found.</div>`}</div></div>`;
}

function SpeedChart() {
  const [at, setAt] = useState(null), ref = useRef(), h = S.history, W = 800, H = 180, base = H - 22, now = Date.now();
  const max = Math.max(10, ...h.map(p => p.v)) * 1.15, x = p => W - (now - p.t) / 60000 * W, y = v => base - v / max * (base - 8);
  const step = [5, 10, 20, 50, 100, 200, 500, 1000].find(s => max / s <= 4) || 2000, grid = [];
  for (let v = 0; v < max; v += step) grid.push(v);
  const pts = h.map(p => `${x(p).toFixed(1)},${y(p.v).toFixed(1)}`).join(' ');
  const hit = at !== null && h.length ? h.reduce((a, b) => Math.abs(x(b) - at) < Math.abs(x(a) - at) ? b : a) : null;
  return html`<div class="chart" ref=${ref} onPointerMove=${e => { const r = ref.current.getBoundingClientRect(); setAt((e.clientX - r.left) / r.width * W); }} onPointerLeave=${() => setAt(null)}>
    <svg viewBox="0 0 ${W} ${H}" preserveAspectRatio="none" role="img" aria-label="Tokens per second over the last minute">
      ${grid.map(v => html`<line x1="0" x2=${W} y1=${y(v)} y2=${y(v)} stroke="var(--line)" vector-effect="non-scaling-stroke" />`)}
      ${h.length > 1 && html`<polygon points="${x(h[0])},${base} ${pts} ${x(h.at(-1))},${base}" fill="var(--accent)" opacity=".1" /><polyline points=${pts} fill="none" stroke="var(--accent)" stroke-width="2" stroke-linejoin="round" vector-effect="non-scaling-stroke" />`}
      ${hit && html`<line x1=${x(hit)} x2=${x(hit)} y1="0" y2=${base} stroke="var(--mute)" vector-effect="non-scaling-stroke" />`}</svg>
    ${grid.map(v => html`<span class="small mute num" style=${{ position: 'absolute', left: 0, top: y(v) - 19 + 'px' }}>${v}</span>`)}
    <div class="row small mute" style="justify-content:space-between;margin-top:-20px"><span>1 min ago</span><span>now</span></div>
    ${hit && html`<div class="tip num" style=${{ left: Math.min(84, Math.max(0, x(hit) / W * 100)) + '%' }}>${hit.v.toFixed(1)} tok/s, ${Math.round((now - hit.t) / 1000)} s ago</div>`}</div>`;
}

const STATE = { loading: 'Loading model', prompt: 'Reading prompt', generating: 'Generating', done: 'Done', error: 'Failed', canceled: 'Stopped' };
function ActivityPage() {
  const a = S.act;
  if (!a) return html`<div class="page"><h1>Activity</h1></div>`;
  const t = a.totals, unload = guard(name => api('/api/chat', { json: { model: name, keep_alive: 0 } }));
  return html`<div class="page"><h1>Activity</h1><p>Every request to this server, from any app.</p>
    <div class="tiles num"><div><span class="mute small">Speed now</span><b>${(a.active.length ? a.tps : 0).toFixed(1)}</b><span class="small mute">tok/s</span></div>
      <div><span class="mute small">Average speed</span><b>${(t.eval_seconds ? t.tokens / t.eval_seconds : 0).toFixed(1)}</b><span class="small mute">tok/s since start</span></div>
      <div><span class="mute small">Generated</span><b>${count(t.tokens)}</b><span class="small mute">tokens</span></div>
      <div><span class="mute small">Prompts</span><b>${count(t.prompt_tokens)}</b><span class="small mute">tokens, ${t.prompt_tokens ? Math.round(100 * t.cached_tokens / t.prompt_tokens) : 0}% cached</span></div></div>
    <h2>Tokens per second</h2><${SpeedChart} />
    <h2>Running</h2><div class="list">${a.active.map(r => html`<div class="item"><div class="grow"><b style="font-weight:500">${r.client}</b> <span class="mute">on ${short(r.model)}</span>
      <div class="small mute num">${STATE[r.state]}${r.state === 'prompt' ? `, ${count(r.prompt_done)} of ${count(r.prompt_tokens)} tokens` : r.state === 'generating' ? `, ${count(r.tokens)} tokens` : ''} · ${secs(r.duration_ms)}</div>
      ${r.state === 'prompt' && html`<div class="prog"><i style=${{ width: 100 * r.prompt_done / (r.prompt_tokens || 1) + '%' }} /></div>`}</div>
      <div class="num"><b style="font-size:20px">${(r.state === 'prompt' ? r.prompt_tps : r.tps_now).toFixed(1)}</b> <span class="small mute">tok/s</span></div></div>`)}
      ${!a.active.length && html`<div class="item mute">Nothing is running.</div>`}</div>
    <h2>In memory</h2><div class="list">${S.loaded.map(m => html`<div class="item"><div class="grow"><b style="font-weight:500">${short(m.name)}</b><div class="small mute num">${m.loading ? 'Loading' : `${size(m.size)}, ${m.vram ? Math.round(100 * m.vram / m.size) + '% on GPU' : 'on CPU'} · ${count(m.num_ctx)} tokens of context`}</div></div>
      <button class="btn alt" disabled=${m.loading || m.active > 0} onClick=${() => unload(m.name)}>Unload</button></div>`)}
      ${!S.loaded.length && html`<div class="item mute">No model is loaded.</div>`}</div>
    <h2>Recent</h2><div class="tbl"><table class="num"><thead><tr><th>Client</th><th>Model</th><th>Result</th><th class="r">Prompt</th><th class="r">Tokens</th><th class="r">tok/s</th><th class="r">First token</th><th class="r">Total</th></tr></thead><tbody>
      ${a.recent.map(r => html`<tr key=${r.id}><td>${r.client}</td><td>${short(r.model)}</td><td title=${r.error || ''} class=${r.state === 'error' ? 'bad' : ''}>${STATE[r.state]}</td><td class="r">${count(r.prompt_tokens)}</td><td class="r">${count(r.tokens)}</td><td class="r">${r.tps ? r.tps.toFixed(1) : '–'}</td><td class="r">${r.ttft_ms ? secs(r.ttft_ms) : '–'}</td><td class="r">${secs(r.duration_ms)}</td></tr>`)}</tbody></table></div></div>`;
}

function AppsPage() {
  const [apps, setApps] = useState([]), [test, setTest] = useState(null), m = S.models.filter(x => can(x, 'tools'));
  const [model, setModel] = useState('');
  useEffect(() => { api('/ui/api/apps').then(setApps).catch(e => toast(e.message)); }, []);
  const pick = model || m.find(x => x.name === currentModel()?.name)?.name || m[0]?.name || 'MODEL';
  const url = S.settings?.url, claude = apps.find(a => a.name === 'claude');
  const run = async () => { setTest({ busy: true }); try { setTest(await api('/ui/api/apps/claude/test', { json: { model: pick } })); } catch (e) { setTest({ error: e.message }); } };
  return html`<div class="page"><h1>Apps</h1><p>Run coding agents on your own models. Nothing in their settings or logins is changed; each command sets up only the session it starts.</p>
    <div class="row"><label for="appmodel">Model</label><select id="appmodel" class="in" style="max-width:420px" value=${pick} onChange=${e => { setModel(e.target.value); setTest(null); }}>${m.map(x => html`<option value=${x.name}>${short(x.name)}</option>`)}${!m.length && html`<option>MODEL</option>`}</select></div>
    ${!m.length && html`<div class="note">None of the installed models can use tools, which coding agents need. <a href="#/models">Get one that can.</a></div>`}
    ${claude && html`<h2>Claude Code</h2><p class="mute" style="margin:0 0 10px">Runs the real Claude Code CLI against this server's Anthropic-compatible API.</p>
      <${Command} text=${`corral launch claude --model ${pick}`} />
      <p class="small mute" style="margin:10px 0 6px">On a small model or a CPU, this trims Claude Code's instructions so replies start much sooner:</p>
      <${Command} text=${`corral launch claude --model ${pick} --lite`} />
      <div class="row" style="margin-top:12px"><button class="btn" disabled=${!claude.installed || !m.length || test?.busy} onClick=${run}>${test?.busy ? 'Testing…' : 'Test connection'}</button>
        <span class="small mute">${claude.installed ? 'Claude Code is installed.' : 'Not installed yet; the command above offers to install it.'}</span></div>
      ${test?.reply && html`<div class="note"><b>Connected.</b> Claude Code replied in ${secs(test.ms)}: ${test.reply}</div>`}${test?.error && html`<div class="err" style="margin-top:12px">${test.error}</div>`}`}
    <h2>Other agents</h2>${apps.filter(a => a.name !== 'claude').map(a => html`<div style="margin-bottom:16px"><div class="row" style="margin-bottom:6px"><b style="font-weight:500">${a.title}</b><span class="small mute grow">${a.description}</span><span class="small mute">${a.installed ? 'Installed' : html`<a href=${a.url} target="_blank" rel="noopener">Get it</a>`}</span></div><${Command} text=${`corral launch ${a.name} --model ${pick}`} /></div>`)}
    <h2>Anything else</h2><div class="tbl"><table><tbody><tr><td>OpenAI-compatible</td><td><code>${url}/v1</code></td></tr><tr><td>Anthropic-compatible</td><td><code>${url}</code></td></tr><tr><td>Ollama-compatible</td><td><code>${url}</code></td></tr></tbody></table></div></div>`;
}

const Field = ({ id, title, help, children }) => html`<div class="set"><div><label for=${id}>${title}</label>${help && html`<p>${help}</p>`}</div>${children}</div>`;
const CTX = [0, 4096, 8192, 16384, 32768, 65536, 131072, 262144];
function SettingsPage() {
  const d = S.settings, s = d?.settings, sys = S.system;
  if (!d) return null;
  const set = k => e => saveSettings({ [k]: e.target.type === 'checkbox' ? e.target.checked : e.target.type === 'number' ? Number(e.target.value) : e.target.value });
  const text = (k, ph = '', type = 'text') => html`<input id=${k} type=${type} class="in" placeholder=${ph} value=${s[k]} onChange=${set(k)} />`;
  return html`<div class="page"><h1>Settings</h1><p>Changes are saved as you make them. Context, parallel requests and model location apply the next time a model loads.</p>
    <${Field} id="context_length" title="Context length" help="How much of a conversation the model can use. Longer needs more memory."><select id="context_length" class="in" value=${s.context_length} onChange=${e => saveSettings({ context_length: Number(e.target.value) })}>
      ${CTX.map(c => html`<option value=${c}>${c ? `${c / 1024}k tokens` : 'Automatic'}</option>`)}${!CTX.includes(s.context_length) && html`<option value=${s.context_length}>${s.context_length}</option>`}</select><//>
    <${Field} id="keep_alive" title="Keep models loaded" help="Time after the last request, such as 5m, 1h, or -1 for always.">${text('keep_alive', '5m')}<//>
    <${Field} id="num_parallel" title="Parallel requests" help="Per model. Each one needs its own context memory. 0 uses the default."><input id="num_parallel" type="number" min="0" max="16" class="in" value=${s.num_parallel} onChange=${set('num_parallel')} /><//>
    <${Field} id="models_dir" title="Model location" help="Models already downloaded are not moved.">${text('models_dir', d.models_dir)}<//>
    <${Field} id="expose" title="Allow other machines" help=${d.host_from_env ? 'CORRAL_HOST decides this.' : 'Lets devices on your network use the API. Anyone who can reach it can use your models unless CORRAL_API_KEY is set.'}><input id="expose" type="checkbox" checked=${s.expose} disabled=${d.host_from_env} onChange=${set('expose')} /><//>
    <h2>Chat</h2><${Field} id="system_prompt" title="System message" help="Added to every chat, unless the model has its own."><textarea id="system_prompt" class="in" rows="3" value=${s.system_prompt} onChange=${set('system_prompt')} /><//>
    <h2>Claude Code</h2><${Field} id="claude_model" title="Stand-in for claude-* models" help="Used when an app asks for a Claude model by name."><select id="claude_model" class="in" value=${s.claude_model} onChange=${set('claude_model')}><option value="">Whichever is loaded</option>${chatModels().map(m => html`<option value=${m.name}>${short(m.name)}</option>`)}</select><//>
    <h2>Web</h2><${Field} id="offline" title="Stay offline" help="Turns off web search, page reading and model search."><input id="offline" type="checkbox" checked=${s.offline} onChange=${set('offline')} /><//>
    <${Field} id="search_provider" title="Search provider" help="Used when web access is on in a chat, and by Claude Code's web search."><select id="search_provider" class="in" value=${s.search_provider} onChange=${e => saveSettings({ search_provider: e.target.value, ...(e.target.value === 'searxng' && !s.search_url ? { search_url: 'http://localhost:8080' } : {}) })}>
      <option value="">None</option><option value="searxng">SearXNG (your own)</option><option value="brave">Brave Search</option><option value="ollama">Ollama web search</option></select><//>
    ${s.search_provider === 'searxng' && html`<${Field} id="search_url" title="SearXNG address">${text('search_url')}<//>`}
    ${['brave', 'ollama'].includes(s.search_provider) && html`<${Field} id="search_key" title="API key" help=${d.has_search_key ? 'A key is saved.' : ''}>${text('search_key', d.has_search_key ? '••••••••' : '', 'password')}<//>`}
    ${sys && html`<h2>This machine</h2><div class="tbl"><table><tbody><tr><td>Corral</td><td>${sys.version}</td></tr><tr><td>Engine</td><td>${sys.engine.installed ? `llama.cpp ${sys.engine.release}${sys.engine.flavor ? ', ' + sys.engine.flavor : ''}` : 'not installed'}</td></tr>
      <tr><td>Processor</td><td>${sys.cpus} threads</td></tr><tr><td>Memory</td><td>${size(sys.ram)}, ${size(sys.ram_free)} free</td></tr>${(sys.gpus || []).map(g => html`<tr><td>GPU</td><td>${g.name}, ${size(g.total)}</td></tr>`)}</tbody></table></div><${EngineNote} />`}</div>`;
}

// ---- shell

function group(chats) {
  const day = new Date(); day.setHours(0, 0, 0, 0);
  const g = { Today: [], 'This week': [], Older: [] };
  for (const c of chats) { const t = new Date(c.updated_at); g[t >= day ? 'Today' : day - t < 6 * 864e5 ? 'This week' : 'Older'].push(c); }
  return Object.entries(g).filter(([, v]) => v.length);
}

function Sidebar({ route }) {
  const [ren, setRen] = useState(null);
  const rename = guard(async (c, title) => { setRen(null); if (title.trim() && title !== c.title) { await api('/ui/api/chats/' + c.id, { method: 'PUT', json: { title } }); await loadChats(); } });
  const del = guard(async c => { if (!confirm(`Delete “${c.title}”?`)) return; await api('/ui/api/chats/' + c.id, { method: 'DELETE' }); delete S.open[c.id]; if (route === '/c/' + c.id) location.hash = '#/'; await loadChats(); });
  const nav = (to, icon, t) => html`<a class="nav ${route === to ? 'on' : ''}" href=${'#' + to}><${Icon} n=${icon} />${t}</a>`;
  const act = S.act, live = act?.active.length > 0;
  return html`<nav class="side"><div class="brand"><img src="/ui/logo.svg" alt="" />Corral</div>
    ${nav('/', 'plus', 'New chat')}${nav('/models', 'cube', 'Models')}${nav('/apps', 'plug', 'Apps')}${nav('/activity', 'pulse', 'Activity')}${nav('/settings', 'gear', 'Settings')}
    <div class="chats">${group(S.chats).map(([k, v]) => html`<h2>${k}</h2>${v.map(c => html`<div key=${c.id} class="chat ${route === '/c/' + c.id ? 'on' : ''}">
      ${ren === c.id ? html`<input aria-label="Chat title" value=${c.title} ref=${e => { if (e && !e.dataset.f) { e.dataset.f = 1; e.select(); } }} onBlur=${e => rename(c, e.target.value)} onKeyDown=${e => { if (e.key === 'Enter') e.target.blur(); if (e.key === 'Escape') { e.target.value = c.title; e.target.blur(); } }} />`
        : html`<a class="ell" href=${'#/c/' + c.id}>${c.title}</a><button aria-label=${'Rename ' + c.title} onClick=${() => setRen(c.id)}><${Icon} n="edit" /></button><button aria-label=${'Delete ' + c.title} onClick=${() => del(c)}><${Icon} n="trash" /></button>`}</div>`)}`)}</div>
    <a class="speed num ${live ? 'live' : ''}" href="#/activity"><b>${live ? act.tps.toFixed(1) : '0.0'}</b> tok/s<div class="small mute ell">${live ? act.active.map(r => r.client).join(', ') : S.loaded.length ? short(S.loaded[0].name) + ' ready' : 'No model loaded'}</div></a></nav>`;
}

function App() {
  useStore();
  const [route, setRoute] = useState(location.hash.slice(1) || '/'), [side, setSide] = useState(innerWidth > 760), fresh = useRef(newID());
  useEffect(() => {
    const f = () => { setRoute(location.hash.slice(1) || '/'); if (innerWidth <= 760) setSide(false); };
    addEventListener('hashchange', f);
    return () => removeEventListener('hashchange', f);
  }, []);
  const id = route.startsWith('/c/') ? route.slice(3) : fresh.current;
  if (route.startsWith('/c/') && route.slice(3) === fresh.current) fresh.current = newID();
  const page = { '/models': ModelsPage, '/activity': ActivityPage, '/apps': AppsPage, '/settings': SettingsPage }[route];
  return html`<div class="app ${side ? '' : 'closed'}">${side && html`<${Sidebar} route=${route} />`}
    <main class="main"><div class="top"><button class="icon" aria-label="Toggle sidebar" onClick=${() => setSide(!side)}><${Icon} n="menu" /></button><span class="ell grow mute">${!page && S.open[id]?.title}</span></div>
      ${page ? html`<div class="scroll"><${page} /></div>` : html`<${ChatPage} id=${id} />`}</main></div>
    ${S.toast && html`<div class="toast" role="alert">${S.toast}</div>`}`;
}

render(html`<${App} />`, document.getElementById('app'));
listen();
for (const f of [loadSettings, loadModels, loadChats, loadSystem, watchPulls]) f().catch(e => toast(e.message));
