// Encrypted, mutually authenticated transport. Both ends prove they hold the
// connection key through TLS-PSK, so there are no certificates to manage and
// an unpaired machine never gets past the handshake.
import tls from 'node:tls';
import https from 'node:https';
import { randomBytes } from 'node:crypto';
import { WebSocketServer } from 'ws';

export const IDENTITY = 'updraft';
export const TLS = { ciphers: 'ECDHE-PSK-CHACHA20-POLY1305', minVersion: 'TLSv1.2', maxVersion: 'TLSv1.2' };
export const MAX_FRAME = 32 * 1024 * 1024;

export const newKey = () => randomBytes(32).toString('base64url');
export const makeLink = (host, port, key) => `updraft://${host}:${port}/#${key}`;

export function listen({ key, port, address = '0.0.0.0' }, onClient) {
  const psk = Buffer.from(key, 'base64url');
  if (psk.length !== 32) throw new Error('The connection key must be 32 bytes. Run again with --new-key.');
  const server = https.createServer({ ...TLS, pskCallback: (_socket, id) => (id === IDENTITY ? psk : null) });
  const wss = new WebSocketServer({ server, maxPayload: MAX_FRAME });

  wss.on('connection', (ws, req) => {
    ws.alive = true;
    ws.on('pong', () => { ws.alive = true; });
    ws.on('error', () => ws.terminate());
    onClient(ws, req.socket.remoteAddress);
  });
  const heartbeat = setInterval(() => {
    for (const ws of wss.clients) {
      if (!ws.alive) { ws.terminate(); continue; }
      ws.alive = false;
      ws.ping();
    }
  }, 20_000);
  heartbeat.unref();

  return new Promise((resolve, reject) => {
    server.once('error', reject);
    wss.once('error', reject);
    server.listen(port, address, () => resolve({
      port: server.address().port,
      close: () => new Promise((done) => {
        clearInterval(heartbeat);
        for (const ws of wss.clients) ws.terminate();
        wss.close();
        server.close(done);
      }),
    }));
  });
}
