// The Updraft mark: a five-panel parachute, drawn so each panel can be lit on its own.
const NS = 'http://www.w3.org/2000/svg';

export function canopy() {
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('viewBox', '0 0 30 30');
  svg.setAttribute('aria-hidden', 'true');
  const edge = [2, 7.2, 12.4, 17.6, 22.8, 28];
  const path = (className, d) => {
    const p = document.createElementNS(NS, 'path');
    p.setAttribute('class', className);
    p.setAttribute('d', d);
    svg.append(p);
    return p;
  };
  for (const x of [2.6, 10, 20, 27.4]) path('line', `M${x} 15.5 L15 27.5`);
  const gores = edge.slice(0, -1).map((left, i) => {
    const l = left + 0.35;
    const r = edge[i + 1] - 0.35;
    const p = path('gore', `M15 3 Q${l} 3.4 ${l} 16 Q${(l + r) / 2} 13.2 ${r} 16 Q${r} 3.4 15 3Z`);
    p.style.setProperty('--i', i);
    return p;
  });
  return { svg, gores };
}
