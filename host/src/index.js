#!/usr/bin/env node
import { networkInterfaces } from 'node:os';
import { parseArgs } from 'node:util';
import { CONFIG_PATH, loadConfig } from './config.js';
import { listen, makeLink } from './link.js';
import { listModels } from './model.js';
import { Session } from './session.js';

const HELP = `updraft-host: run the model, drive connected computers

  --model <name>       Model to use (default qwen3-vl:8b)
  --url <address>      OpenAI-compatible server (default http://127.0.0.1:11434/v1, Ollama)
  --port <number>      Port to listen on (default 4820)
  --coords <kind>      normalized (0-1000: Qwen3-VL, Gemini) or pixels
  --voiceUrl <address> Speech-to-text endpoint, e.g. http://127.0.0.1:8080/v1/audio/transcriptions
  --voiceModel <name>  Model name to send to that endpoint
  --new-key            Replace the connection key, which disconnects every paired computer

Settings are remembered in ${CONFIG_PATH}. Set UPDRAFT_API_KEY if the model server needs a key.`;

const tint = process.stdout.isTTY ? (code, s) => `\x1b[${code}m${s}\x1b[0m` : (_c, s) => s;
const orange = (s) => tint('38;5;202', s);
const dim = (s) => tint('2', s);
const log = (who, what) => console.log(`${dim(new Date().toLocaleTimeString())}  ${who}  ${what}`);

const string = { type: 'string' };
async function main() {
  const { values } = parseArgs({ options: {
    model: string, url: string, port: string, coords: string, voiceUrl: string, voiceModel: string,
    'new-key': { type: 'boolean' }, help: { type: 'boolean', short: 'h' },
  } });
  if (values.help) return console.log(HELP);
  const config = loadConfig(values);

  const { port } = await listen(config, (ws, address) => {
    let who = address;
    const session = new Session({
      config,
      send: (msg) => { if (ws.readyState === ws.OPEN) ws.send(JSON.stringify(msg)); },
      log: (what) => log(who, what),
    });
    ws.on('message', (raw) => {
      let msg;
      try { msg = JSON.parse(raw); } catch { return ws.close(1003, 'bad message'); }
      if (msg?.t === 'hello') { who = String(msg.name).slice(0, 40); log(who, 'connected'); }
      session.receive(msg).catch((error) => log(who, `error: ${error.message}`));
    });
    ws.on('close', () => { session.stop(); log(who, 'disconnected'); });
  });

  const addresses = Object.values(networkInterfaces()).flat().filter((a) => a.family === 'IPv4' && !a.internal).map((a) => a.address);
  console.log(`\n  ${orange('Updraft host')}  ${config.model} ${dim(`at ${config.url}`)}\n`);
  console.log('  Paste this into Updraft on the other computer:\n');
  for (const address of addresses.length ? addresses : ['127.0.0.1']) console.log(`    ${makeLink(address, port, config.key)}`);
  console.log(dim('\n  The link is a password. Anyone who has it can use this model.\n'));

  try {
    const models = await listModels(config);
    if (models.length && !models.some((id) => id === config.model || id === `${config.model}:latest`)) {
      console.log(`  ${config.model} isn't installed there. Available: ${models.join(', ')}\n`);
    }
  } catch {
    console.log(`  No model server answered at ${config.url}. Start it, and tasks will work.\n`);
  }
}

main().catch((error) => { console.error(error.message); process.exit(1); });
