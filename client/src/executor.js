// Carries out one action at a time, after the policy allows it.
const { KIND, locate, needsApproval, tidy } = require('./policy');
const files = require('./files');

const sleep = (ms, signal) => new Promise((resolve, reject) => {
  const onAbort = () => { clearTimeout(timer); reject(new Error('stopped')); };
  const timer = setTimeout(() => { signal.removeEventListener('abort', onAbort); resolve(); }, ms);
  signal.addEventListener('abort', onAbort, { once: true });
});
const short = (text, max = 90) => { const s = String(text ?? '').replace(/\s+/g, ' ').trim(); return s.length > max ? `${s.slice(0, max - 1)}…` : s; };

const TITLES = {
  run_command: (a) => `Run ${short(a.command)}`,
  read_file: (a) => `Read ${a.path}`,
  write_file: (a) => `Write ${a.path}`,
  edit_file: (a) => `Edit ${a.path}`,
  list_folder: (a) => `List ${a.path === '.' ? 'the workspace' : a.path}`,
  open: (a) => `Open ${short(a.target)}`,
  look_at_screen: () => 'Look at the screen',
  click: (a) => (a.double ? 'Double-click' : a.button === 'right' ? 'Right-click' : 'Click'),
  drag: () => 'Drag',
  scroll: (a) => `Scroll ${a.direction}`,
  type_text: (a) => `Type “${short(a.text, 50)}”`,
  press_keys: (a) => `Press ${a.keys}`,
  wait: () => 'Wait',
  annotate: (a) => (a.text ? `Point out “${short(a.text, 50)}”` : 'Point something out'),
  confirm: (a) => short(a.action, 300),
};

const QUESTIONS = {
  command: 'Run this command?',
  read: 'Read this?',
  'read-outside': 'Read outside the workspace?',
  write: 'Change this file?',
  'write-outside': 'Change a file outside the workspace?',
  open: 'Open this?',
  control: 'Use your mouse and keyboard?',
  confirm: 'Go ahead with this?',
};

class Executor {
  // ui: { step(entry), approve(request, signal) -> 'once' | 'task' | 'deny', annotate(shape), clear() }
  // desktop: { hands, capture(), open(target), keyboard(fn), pointer(fn) }
  constructor({ settings, ui, desktop }) {
    Object.assign(this, { settings, ui, desktop, grants: new Set(), queue: Promise.resolve() });
  }

  reset() { this.grants.clear(); }

  run(call, signal) {
    const result = this.queue.then(() => this.perform(call, signal));
    this.queue = result.catch(() => {});
    return result;
  }

  async perform({ id, name, args }, signal) {
    if (!Object.hasOwn(KIND, name)) return { text: `Error: there is no tool called ${short(name)}.` };
    const entry = { id, kind: KIND[name], title: TITLES[name](args), state: 'running', pointsOut: name === 'annotate' };
    this.ui.step(entry);
    try {
      signal.throwIfAborted();
      const plan = await this.plan(name, args);
      if (plan.detail) Object.assign(entry, plan.detail);
      const { mode } = this.settings();
      const grant = needsApproval({ mode, name, inside: plan.inside, grants: this.grants });
      if (grant) {
        this.ui.step({ ...entry, state: 'asking' });
        const answer = await this.ui.approve({ id, question: QUESTIONS[grant], title: entry.title, where: plan.where && tidy(plan.where), ...plan.detail, canRemember: grant !== 'confirm' }, signal);
        signal.throwIfAborted();
        if (answer !== 'once' && answer !== 'task') {
          this.ui.step({ ...entry, state: 'denied' });
          return { text: 'The user declined this.' };
        }
        if (answer === 'task' && grant !== 'confirm') this.grants.add(grant);
        this.ui.step(entry);
      }
      const result = await plan.act(signal);
      this.ui.step({ ...entry, ...result.detail, state: result.failed ? 'failed' : 'done' });
      return { text: result.text, image: result.image };
    } catch (error) {
      if (error.takeover && !signal.aborted) {
        this.ui.step({ ...entry, state: 'stopped', note: 'You moved the mouse, so this was skipped.' });
        return { text: error.message };
      }
      this.ui.step({ ...entry, state: signal.aborted ? 'stopped' : 'failed', note: signal.aborted ? undefined : error.message });
      return { text: signal.aborted ? 'The user stopped this.' : `Error: ${error.message}` };
    }
  }

  // Works out what an action will do before anyone is asked about it.
  async plan(name, args) {
    const { workspace } = this.settings();
    const { hands, capture, keyboard, pointer } = this.desktop;
    const at = (x, y) => hands.place(x, y);
    const see = async (text) => ({ text, image: await capture() });

    const control = (act) => ({
      act: async (signal) => {
        if (await hands.waitForTurn(signal)) return see('The user was using the mouse, so this was not done. Here is the screen now.');
        this.ui.clear();
        await act(signal);
        await sleep(650, signal);
        return see('Done. Here is the screen now.');
      },
    });

    switch (name) {
      case 'read_file': {
        const { full, inside } = locate(workspace, args.path);
        return { inside, where: full, act: async () => ({ text: files.clip(await files.readText(full)) || '(empty file)' }) };
      }
      case 'list_folder': {
        const { full, inside } = locate(workspace, args.path);
        return { inside, where: full, act: async () => ({ text: await files.listFolder(full) }) };
      }
      case 'write_file':
      case 'edit_file': {
        const { full, inside } = locate(workspace, args.path);
        const before = name === 'edit_file' ? await files.readText(full) : await files.existing(full);
        const after = name === 'edit_file' ? files.applyEdit(before, args.old_text, args.new_text) : args.content;
        if (typeof after !== 'string') throw new Error('content must be text.');
        return {
          inside, where: full, detail: { diff: files.diff(before, after) },
          act: async () => {
            // It may have sat waiting for approval while the user edited it.
            if (await files.existing(full) !== before) throw new Error('The file changed in the meantime. Read it again.');
            await files.writeText(full, after);
            return { text: 'Saved.' };
          },
        };
      }
      case 'run_command': {
        if (typeof args.command !== 'string' || !args.command.trim()) throw new Error('A command is required.');
        const { full } = locate(workspace, args.cwd || '.');
        return {
          where: full, detail: { command: args.command },
          act: async (signal) => {
            const { status, output } = await files.runCommand({ ...args, cwd: full, signal });
            return { text: `${status}\n${output}`, failed: !/^(exit code 0|still running)/.test(status), detail: { output, note: status === 'exit code 0' ? undefined : status } };
          },
        };
      }
      case 'open': {
        let target = String(args.target ?? '');
        if (!/^https?:\/\//i.test(target)) {
          if (/^[a-z][a-z\d+.-]+:/i.test(target)) throw new Error('Only http and https addresses, files and folders can be opened.');
          target = locate(workspace, target).full;
        }
        return { where: target, act: async (signal) => { await this.desktop.open(target); await sleep(1500, signal); return see('Opened. Here is the screen now.'); } };
      }
      case 'look_at_screen': return { act: () => see('Here is the screen.') };
      case 'wait': return { act: async (signal) => { await sleep(Math.min(Math.max(Number(args.seconds) || 1, 1), 30) * 1000, signal); return see('Here is the screen now.'); } };
      case 'click': { const p = at(args.x, args.y); return control((s) => pointer(() => hands.click(p, args, s))); }
      case 'drag': { const p = at(args.x, args.y); const q = at(args.x2, args.y2); return control((s) => pointer(() => hands.drag(p, q, s))); }
      case 'scroll': { const p = at(args.x, args.y); return control((s) => pointer(() => hands.scroll(p, args.direction, args.amount, s))); }
      case 'type_text': return { ...control((s) => keyboard(() => hands.type(args.text, s))), detail: { command: String(args.text ?? '') } };
      case 'press_keys': return control(() => keyboard(() => hands.press(args.keys)));
      case 'annotate': {
        if (!['box', 'arrow', 'note'].includes(args.shape)) throw new Error('shape must be box, arrow or note.');
        const from = at(args.x, args.y);
        const to = args.shape === 'box' ? at(args.x2, args.y2) : null;
        return { act: async () => { this.ui.annotate({ shape: args.shape, from, to, text: short(args.text, 160) }); return { text: 'Shown to the user.' }; } };
      }
      case 'confirm': return { act: async () => ({ text: 'The user approved this.' }) };
    }
  }
}

module.exports = { Executor };
