/* The orb: a soft glowing sphere with colored light flowing inside it.
   Modes: idle (slow breathing), listening (morphs and flows with voice level),
   thinking (fast swirl), answer (settled, small). */
(function () {
  "use strict";
  const canvas = document.getElementById("orb");
  const g = canvas.getContext("2d");
  const DPR = Math.min(2, window.devicePixelRatio || 1);
  const S = 400;
  canvas.width = canvas.height = S * DPR;
  g.scale(DPR, DPR);

  const MODES = {
    idle: { energy: 0.14, speed: 0.35, wobble: 0.01, glow: 0.45 },
    listening: { energy: 0.45, speed: 1.35, wobble: 0.07, glow: 0.85 },
    thinking: { energy: 0.35, speed: 2.4, wobble: 0.04, glow: 0.7 },
    answer: { energy: 0.12, speed: 0.3, wobble: 0.01, glow: 0.55 },
  };
  const blobs = [
    { c: "34,211,238", r: 0.78, sp: 0.55, ph: 0.0, orbit: 0.22, k: [2, 3] },
    { c: "56,189,248", r: 0.7, sp: -0.42, ph: 2.1, orbit: 0.28, k: [3, 5] },
    { c: "129,140,248", r: 0.6, sp: 0.73, ph: 4.2, orbit: 0.3, k: [2, 4] },
    { c: "45,212,191", r: 0.62, sp: -0.66, ph: 1.3, orbit: 0.25, k: [3, 2] },
    { c: "236,254,255", r: 0.32, sp: 0.9, ph: 3.3, orbit: 0.12, k: [2, 3] },
  ];

  let mode = "idle";
  let cur = Object.assign({}, MODES.idle);
  let level = 0, levelTarget = 0, t = 0, last = performance.now();

  function lerp(a, b, k) { return a + (b - a) * k; }

  function blobPath(cx, cy, R, wob, k, ph, time) {
    g.beginPath();
    const N = 72;
    for (let i = 0; i <= N; i++) {
      const a = (i / N) * Math.PI * 2;
      const r = R * (1 + wob * Math.sin(k[0] * a + ph + time * 1.3) + wob * 0.6 * Math.sin(k[1] * a - ph * 0.7 - time * 0.9));
      const x = cx + Math.cos(a) * r, y = cy + Math.sin(a) * r;
      i ? g.lineTo(x, y) : g.moveTo(x, y);
    }
    g.closePath();
  }

  function draw(now) {
    const dt = Math.min(0.05, (now - last) / 1000);
    last = now;
    const m = MODES[mode];
    for (const key in m) cur[key] = lerp(cur[key], m[key], Math.min(1, dt * 3));
    level = lerp(level, levelTarget, Math.min(1, dt * 10));
    levelTarget *= Math.pow(0.2, dt); // decay if no new level arrives
    const energy = cur.energy + (mode === "listening" ? level * 0.9 : 0);
    const breathe = mode === "idle" ? Math.sin(now / 1800) * 0.02 : 0;
    t += dt * (cur.speed + (mode === "listening" ? level * 2 : 0));

    const cx = S / 2, cy = S / 2;
    const R = S * (0.25 + breathe + energy * 0.04);
    g.clearRect(0, 0, S, S);

    // outer glow
    const glow = g.createRadialGradient(cx, cy, R * 0.6, cx, cy, R * 1.9);
    glow.addColorStop(0, `rgba(34,211,238,${0.32 * cur.glow + level * 0.25})`);
    glow.addColorStop(0.5, `rgba(8,145,178,${0.12 * cur.glow})`);
    glow.addColorStop(1, "rgba(0,0,0,0)");
    g.fillStyle = glow;
    g.fillRect(0, 0, S, S);

    // sphere body
    const wob = cur.wobble + (mode === "listening" ? level * 0.12 : 0);
    g.save();
    blobPath(cx, cy, R, wob, [3, 2], 0.5, t);
    const body = g.createRadialGradient(cx - R * 0.3, cy - R * 0.35, R * 0.1, cx, cy, R * 1.1);
    body.addColorStop(0, "#0e2a33");
    body.addColorStop(1, "#02070a");
    g.fillStyle = body;
    g.fill();
    g.clip();

    // flowing light inside
    g.globalCompositeOperation = "lighter";
    g.filter = `blur(${Math.round(R * 0.16)}px)`;
    for (const b of blobs) {
      const a = t * b.sp + b.ph;
      const ox = Math.cos(a) * R * b.orbit * (1 + energy), oy = Math.sin(a * 1.21) * R * b.orbit * (1 + energy);
      blobPath(cx + ox, cy + oy, R * b.r * (0.75 + energy * 0.5), 0.12 + energy * 0.2, b.k, b.ph, t * 1.7);
      const gr = g.createRadialGradient(cx + ox, cy + oy, 0, cx + ox, cy + oy, R * b.r);
      gr.addColorStop(0, `rgba(${b.c},${0.55 + energy * 0.35})`);
      gr.addColorStop(1, `rgba(${b.c},0)`);
      g.fillStyle = gr;
      g.fill();
    }
    g.filter = "none";
    g.globalCompositeOperation = "source-over";

    // glassy highlight
    const hl = g.createRadialGradient(cx - R * 0.35, cy - R * 0.45, 0, cx - R * 0.35, cy - R * 0.45, R * 0.7);
    hl.addColorStop(0, "rgba(255,255,255,0.22)");
    hl.addColorStop(1, "rgba(255,255,255,0)");
    g.fillStyle = hl;
    g.fillRect(0, 0, S, S);
    g.restore();

    // rim
    blobPath(cx, cy, R, wob, [3, 2], 0.5, t);
    g.strokeStyle = `rgba(103,232,249,${0.35 + cur.glow * 0.3})`;
    g.lineWidth = 1.4;
    g.shadowColor = "rgba(34,211,238,0.9)";
    g.shadowBlur = 16;
    g.stroke();
    g.shadowBlur = 0;

    requestAnimationFrame(draw);
  }
  requestAnimationFrame(draw);

  // ---- question text curving around the orb ------------------------------
  const ringText = document.getElementById("ring-text");
  const SVGNS = "http://www.w3.org/2000/svg";
  let shownWords = [];

  function setRingText(text) {
    let words = text.trim().split(/\s+/).filter(Boolean);
    // keep what fits on the circle (~60 chars of condensed caps)
    while (words.join(" ").length > 62 && words.length > 1) words.shift();
    const same = shownWords.length && words.slice(0, shownWords.length).join(" ") === shownWords.join(" ");
    if (!same) { ringText.textContent = ""; shownWords = []; }
    for (let i = shownWords.length; i < words.length; i++) {
      const ts = document.createElementNS(SVGNS, "tspan");
      ts.textContent = (i ? " " : "") + words[i];
      ts.style.animationDelay = `${(i - shownWords.length) * 0.08}s`;
      ringText.appendChild(ts);
    }
    shownWords = words;
    // center the phrase on the top of the circle: the path starts at 9 o'clock and runs
    // clockwise, so 12 o'clock is a quarter of the circumference (pi * r / 2 = 235.6) along it
    const len = ringText.getComputedTextLength ? ringText.getComputedTextLength() : 0;
    ringText.setAttribute("startOffset", Math.max(0, 235.6 - len / 2).toFixed(1));
  }

  window.Orb = {
    setMode(m) {
      if (!MODES[m]) return;
      mode = m;
      document.getElementById("orb-stage").className = m;
      if (m === "idle") setRingText("");
    },
    get mode() { return mode; },
    setLevel(v) { levelTarget = Math.max(levelTarget, Math.min(1, v * 1.6)); },
    setRingText,
  };
})();
