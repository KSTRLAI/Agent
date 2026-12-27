const $ = (id) => document.getElementById(id);
const NS = 'http://www.w3.org/2000/svg';
const LIFETIME = 25_000;
let expiry;

function stroke(d) {
  for (const name of ['under', 'over']) {
    const path = document.createElementNS(NS, 'path');
    path.setAttribute('class', name);
    path.setAttribute('pathLength', '1');
    path.setAttribute('d', d);
    $('shapes').append(path);
  }
}

function note(text, x, y) {
  if (!text) return;
  const node = document.createElement('div');
  node.textContent = text;
  $('notes').append(node);
  const { offsetWidth: w, offsetHeight: h } = node;
  node.style.left = `${Math.max(8, Math.min(x, innerWidth - w - 8))}px`;
  node.style.top = `${Math.max(8, Math.min(y, innerHeight - h - 8))}px`;
}

const events = {
  control: (on) => { document.body.classList.toggle('control', on); if (!on) document.body.classList.remove('yours'); },
  yours: (yours) => document.body.classList.toggle('yours', yours),
  move: ({ x, y }) => { $('pointer').style.transform = `translate(${x - screenX}px, ${y - screenY}px)`; },
  press: ({ x, y }) => {
    const ring = document.createElement('div');
    ring.className = 'ring';
    ring.style.left = `${x - screenX}px`;
    ring.style.top = `${y - screenY}px`;
    ring.onanimationend = () => ring.remove();
    document.body.append(ring);
  },
  clear: () => { clearTimeout(expiry); $('shapes').replaceChildren(); $('notes').replaceChildren(); },
  annotate: ({ shape, from, to, text }) => {
    clearTimeout(expiry);
    expiry = setTimeout(events.clear, LIFETIME);
    const x = from.x - screenX;
    const y = from.y - screenY;
    if (shape === 'note') return note(text, x, y);
    if (shape === 'box') {
      const l = Math.min(x, to.x - screenX) - 5, r = Math.max(x, to.x - screenX) + 5;
      const t = Math.min(y, to.y - screenY) - 5, b = Math.max(y, to.y - screenY) + 5;
      stroke(`M${l + 8} ${t}H${r - 8}Q${r} ${t} ${r} ${t + 8}V${b - 8}Q${r} ${b} ${r - 8} ${b}H${l + 8}Q${l} ${b} ${l} ${b - 8}V${t + 8}Q${l} ${t} ${l + 8} ${t}Z`);
      return note(text, l, b + 10 + 40 < innerHeight ? b + 10 : t - 46);
    }
    // Come in from whichever side has room.
    const dx = x > innerWidth / 2 ? -1 : 1;
    const dy = y > innerHeight / 2 ? -1 : 1;
    const tip = [x + dx * 6, y + dy * 6];
    stroke(`M${x + dx * 95} ${y + dy * 80}Q${x + dx * 25} ${y + dy * 80} ${tip[0]} ${tip[1]}M${tip[0] + dx * 20} ${tip[1] + dy * 3}L${tip[0]} ${tip[1]}L${tip[0] - dx * 5} ${tip[1] + dy * 20}`);
    note(text, dx > 0 ? x + 103 : x - 103 - Math.min(280, text.length * 8 + 28), y + dy * 80 - 17);
  },
};
updraft.on((type, data) => events[type]?.(data));
