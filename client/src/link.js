const tls = require('node:tls');
const { EventEmitter } = require('node:events');
const { WebSocket } = require('ws');

const TLS = { ciphers: 'ECDHE-PSK-CHACHA20-POLY1305', minVersion: 'TLSv1.2', maxVersion: 'TLSv1.2' };

function parseLink(text) {
  let url;
  try { url = new URL(String(text).trim()); } catch { throw new Error('That isn\'t a connection link. Copy the whole updraft:// line from the host.'); }
  const key = url.hash.slice(1);
  if (url.protocol !== 'updraft:' || !url.hostname || !/^[\w-]{43}$/.test(key)) {
    throw new Error('That link is incomplete. Copy the whole updraft:// line from the host.');
  }
  return { host: url.hostname.replace(/^\[|\]$/g, ''), port: Number(url.port || 4820), key };
}

// Holds one connection to the host and reopens it when it drops.
class Link extends EventEmitter {
  constructor(link, hello) {
    super();
    Object.assign(this, parseLink(link), { hello, delay: 1000, closed: false });
  }

  open() {
    const psk = Buffer.from(this.key, 'base64url');
    const address = this.host.includes(':') ? `[${this.host}]` : this.host;
    const ws = this.ws = new WebSocket(`wss://${address}:${this.port}`, {
      handshakeTimeout: 8000,
      maxPayload: 32 * 1024 * 1024,
      // The shared key authenticates the host: the handshake only completes if it holds the same one.
      createConnection: () => tls.connect({
        ...TLS, host: this.host, port: this.port, checkServerIdentity: () => undefined,
        pskCallback: () => ({ psk, identity: 'updraft' }),
      }),
    });
    let reason = '';
    let watchdog;
    const alive = () => { clearTimeout(watchdog); watchdog = setTimeout(() => ws.terminate(), 50_000); };
    ws.on('open', () => { this.delay = 1000; alive(); this.send(this.hello()); });
    ws.on('ping', alive);
    ws.on('message', (raw) => {
      alive();
      let msg;
      try { msg = JSON.parse(raw); } catch { return; }
      this.emit('message', msg);
    });
    ws.on('error', (error) => {
      reason = /SSL|ALERT|MAC/i.test(`${error.code} ${error.message}`)
        ? 'The host refused this link. Copy a fresh one from it.'
        : `Can't reach ${this.host}. Check that the host is running and on the same network.`;
    });
    ws.on('close', () => {
      clearTimeout(watchdog);
      if (this.closed) return;
      this.emit('down', reason || 'The host disconnected.');
      this.timer = setTimeout(() => this.open(), this.delay);
      this.delay = Math.min(this.delay * 2, 15_000);
    });
  }

  send(msg) {
    if (this.ws?.readyState !== WebSocket.OPEN) return false;
    this.ws.send(JSON.stringify(msg));
    return true;
  }

  close() {
    this.closed = true;
    clearTimeout(this.timer);
    this.ws?.terminate();
  }
}

module.exports = { Link, parseLink };
