import { complete, transcribe } from './model.js';
import { POINT_KEYS, systemPrompt, toolsFor } from './tools.js';

const KEEP_IMAGES = 2;
const KEEP_FULL_RESULTS = 12;
const OLD_RESULT_CHARS = 500;

// One connected computer: its conversation, and the loop that drives it.
export class Session {
  constructor({ config, send, log = () => {}, model = complete }) {
    Object.assign(this, { config, send, log, model });
    this.history = [];
    this.waiting = new Map();
    this.steering = [];
    this.nextCall = 1;
    this.run = null;
    this.screen = null;
  }

  async receive(msg) {
    switch (msg.t) {
      case 'hello':
        this.client = msg;
        this.send({ t: 'welcome', model: this.config.model, voice: Boolean(this.config.voiceUrl) });
        break;
      case 'task': return this.start(msg);
      case 'steer': if (this.run) this.steering.push(String(msg.text)); break;
      case 'stop': this.stop(); break;
      case 'reset': this.stop(); this.history = []; break;
      case 'result': this.waiting.get(msg.id)?.(msg); break;
      case 'audio': return this.hear(msg);
    }
  }

  async hear({ data }) {
    if (!this.config.voiceUrl) return;
    try {
      this.send({ t: 'transcript', text: await transcribe({ config: this.config, wav: Buffer.from(data, 'base64') }) });
    } catch (error) {
      this.send({ t: 'transcript', error: error.message });
    }
  }

  stop() { this.run?.abort.abort(); }

  async start({ id, text }) {
    if (!this.client) return;
    this.stop();
    // Claim the slot before waiting, so two quick tasks can't run side by side.
    const previous = this.run?.finished;
    const abort = new AbortController();
    let finish;
    const run = { id, abort, finished: new Promise((r) => { finish = r; }) };
    this.run = run;
    await previous;
    this.steering = [];
    this.history.push({ role: 'user', content: String(text) });
    this.log(`task: ${String(text).slice(0, 80)}`);
    let error;
    try {
      await this.loop(id, abort.signal);
    } catch (e) {
      if (!abort.signal.aborted) { error = e.message; this.log(`failed: ${e.message}`); }
    }
    if (this.run === run) this.run = null;
    finish();
    this.send({ t: 'done', task: id, stopped: abort.signal.aborted, error });
  }

  async loop(task, signal) {
    const tools = toolsFor(this.config.coords);
    for (let step = 0; step < this.config.maxSteps; step++) {
      signal.throwIfAborted();
      for (const text of this.steering.splice(0)) this.history.push({ role: 'user', content: text });
      const { content, calls } = await this.model({
        config: this.config, tools, signal,
        messages: [{ role: 'system', content: systemPrompt({ client: this.client, coords: this.config.coords }) }, ...trim(this.history)],
        onText: (delta) => this.send({ t: 'say', task, delta }),
      });
      signal.throwIfAborted();
      const turn = { role: 'assistant', content };
      if (calls.length) turn.tool_calls = calls.map((c) => ({ id: c.id, type: 'function', function: { name: c.name, arguments: c.args || '{}' } }));
      this.history.push(turn);
      if (!calls.length) {
        if (this.steering.length) continue;
        return;
      }
      await this.useTools(task, calls, signal);
    }
    throw new Error(`Stopped after ${this.config.maxSteps} steps. Send a message to carry on.`);
  }

  async useTools(task, calls, signal) {
    const images = [];
    for (const call of calls) {
      let reply;
      if (signal.aborted) reply = { text: 'The user stopped before this ran.' };
      else {
        try {
          reply = await this.ask(task, call.name, this.parse(call), signal);
        } catch (error) {
          reply = { text: signal.aborted ? 'The user stopped this.' : `Error: ${error.message}` };
        }
      }
      // Every call needs an answer, or the server rejects the next request.
      this.history.push({ role: 'tool', tool_call_id: call.id, content: reply.text || 'Done.' });
      if (reply.image) images.push(reply.image);
    }
    const image = images.at(-1);
    if (image) {
      this.screen = image;
      const size = this.config.coords === 'pixels' ? ` It is ${image.width} by ${image.height} pixels.` : '';
      this.history.push({ role: 'user', content: [
        { type: 'text', text: `The screen now.${size}` },
        { type: 'image_url', image_url: { url: `data:image/jpeg;base64,${image.data}` } },
      ] });
    }
    signal.throwIfAborted();
  }

  parse(call) {
    let args;
    try { args = JSON.parse(call.args || '{}'); } catch { throw new Error('The arguments were not valid JSON.'); }
    if (!args || typeof args !== 'object' || Array.isArray(args)) throw new Error('The arguments must be an object.');
    for (const [kx, ky] of POINT_KEYS) {
      // Vision models often answer {"x": [467, 492]} or quote the numbers.
      if (Array.isArray(args[kx])) {
        const [px, py] = args[kx];
        args[kx] = px;
        args[ky] ??= py;
      }
      for (const k of [kx, ky]) if (typeof args[k] === 'string' && args[k].trim()) args[k] = Number(args[k]);
    }
    // Clients always receive 0 to 1000, whatever the model speaks.
    if (this.config.coords === 'pixels' && this.screen) {
      for (const [kx, ky] of POINT_KEYS) {
        if (args[kx] != null) args[kx] = (args[kx] / this.screen.width) * 1000;
        if (args[ky] != null) args[ky] = (args[ky] / this.screen.height) * 1000;
      }
    }
    return args;
  }

  ask(task, name, args, signal) {
    const id = this.nextCall++;
    return new Promise((resolve, reject) => {
      const settle = () => { this.waiting.delete(id); signal.removeEventListener('abort', onAbort); };
      const onAbort = () => { settle(); reject(new Error('stopped')); };
      signal.addEventListener('abort', onAbort, { once: true });
      this.waiting.set(id, (msg) => { settle(); resolve({ text: String(msg.text ?? ''), image: msg.image }); });
      this.send({ t: 'call', task, id, name, args });
    });
  }
}

// Old screenshots and long outputs are the bulk of the context, and stale.
export function trim(history) {
  let images = 0;
  let results = 0;
  return history.toReversed().map((m) => {
    if (Array.isArray(m.content) && ++images > KEEP_IMAGES) return { role: 'user', content: '(An older screenshot was here.)' };
    if (m.role === 'tool' && ++results > KEEP_FULL_RESULTS && m.content.length > OLD_RESULT_CHARS) {
      return { ...m, content: `${m.content.slice(0, OLD_RESULT_CHARS)}\n(shortened)` };
    }
    return m;
  }).reverse();
}
