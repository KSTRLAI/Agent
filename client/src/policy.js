// What the host may do without asking. This runs on the controlled computer,
// so it holds even if the host or the model misbehaves.
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const MODES = ['ask', 'balanced', 'full'];

const KIND = {
  look_at_screen: 'look', wait: 'look', annotate: 'look',
  read_file: 'read', list_folder: 'read',
  write_file: 'write', edit_file: 'write',
  run_command: 'command', open: 'open',
  click: 'control', drag: 'control', scroll: 'control', type_text: 'control', press_keys: 'control',
  confirm: 'confirm',
};

// Follows symlinks in whatever part of the path already exists.
function realPath(target) {
  let base = path.resolve(target);
  const rest = [];
  for (;;) {
    try { return path.join(fs.realpathSync.native(base), ...rest); } catch (error) {
      if (error.code !== 'ENOENT') throw error;
    }
    // A dangling link would otherwise look like a plain new file.
    if (fs.lstatSync(base, { throwIfNoEntry: false })?.isSymbolicLink()) throw new Error(`${base} is a broken link.`);
    const parent = path.dirname(base);
    if (parent === base) return path.join(base, ...rest);
    rest.unshift(path.basename(base));
    base = parent;
  }
}

function locate(workspace, target) {
  if (typeof target !== 'string' || !target) throw new Error('A path is required.');
  const expanded = target === '~' || /^~[\\/]/.test(target) ? path.join(os.homedir(), target.slice(1)) : target;
  const full = realPath(path.resolve(workspace, expanded));
  const relative = path.relative(realPath(workspace), full);
  const inside = relative !== '..' && !relative.startsWith(`..${path.sep}`) && !path.isAbsolute(relative);
  return { full, inside };
}

// For showing to people.
function tidy(full) {
  const home = os.homedir();
  return full === home || full.startsWith(home + path.sep) ? `~${full.slice(home.length)}` : full;
}

// Returns the grant to ask for, or null when the action may go ahead.
function needsApproval({ mode, name, inside = false, grants }) {
  const kind = KIND[name];
  if (!kind) throw new Error(`Unknown action ${name}.`);
  if (kind === 'confirm') return kind;
  if (kind === 'look' || mode === 'full') return null;
  if (kind === 'read' && inside) return null;
  if (kind === 'write' && inside && mode === 'balanced') return null;
  const grant = (kind === 'read' || kind === 'write') && !inside ? `${kind}-outside` : kind;
  return grants.has(grant) ? null : grant;
}

module.exports = { KIND, MODES, locate, needsApproval, tidy };
