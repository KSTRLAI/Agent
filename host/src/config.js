import { chmodSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { homedir } from 'node:os';
import { dirname, join } from 'node:path';
import { newKey } from './link.js';

export const CONFIG_PATH = process.env.UPDRAFT_HOST_CONFIG ?? join(homedir(), '.updraft', 'host.json');
const DEFAULTS = {
  port: 4820,
  url: 'http://127.0.0.1:11434/v1',
  model: 'qwen3-vl:8b',
  coords: 'normalized',
  maxSteps: 80,
  voiceUrl: '',
  voiceModel: 'whisper-1',
};

export function loadConfig(flags = {}, path = CONFIG_PATH) {
  let saved = {};
  try {
    saved = JSON.parse(readFileSync(path, 'utf8'));
  } catch (error) {
    if (error.code !== 'ENOENT') throw new Error(`Can't read ${path}: ${error.message}`);
  }
  const given = Object.fromEntries(Object.entries(flags).filter(([k, v]) => k in DEFAULTS && v !== undefined));
  const config = { ...DEFAULTS, ...saved, ...given };
  config.port = Number(config.port);
  config.url = config.url.replace(/\/+$/, '');
  if (!['normalized', 'pixels'].includes(config.coords)) throw new Error('--coords must be normalized or pixels.');
  if (!config.key || flags['new-key']) config.key = newKey();
  mkdirSync(dirname(path), { recursive: true, mode: 0o700 });
  writeFileSync(path, JSON.stringify(config, null, 2), { mode: 0o600 });
  chmodSync(path, 0o600);
  // Kept out of the file on purpose.
  return { ...config, apiKey: process.env.UPDRAFT_API_KEY ?? '' };
}
