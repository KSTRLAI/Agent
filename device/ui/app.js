/* Violoop device UI controller: routing, live events, chat, plan approval, orb flow. */
(function () {
  "use strict";
  const $ = (s) => document.querySelector(s);
  const $$ = (s) => Array.from(document.querySelectorAll(s));
  const API = location.origin;
  const state = {
    screen: "orb", conv: null, mode: "chat", withScreen: true, status: null, plan: null,
    orbConv: localStorage.getItem("orbConv"), orbQuestion: "", busy: false,
  };

  // ---------------------------------------------------------------- helpers
  const esc = (s) => String(s).replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c]));
  const fmtBytes = (b) => { if (!b) return "0 B"; const u = ["B","KB","MB","GB","TB"]; const i = Math.min(4, Math.floor(Math.log(b) / Math.log(1024))); return (b / 1024 ** i).toFixed(i >= 3 ? 1 : 0) + " " + u[i]; };
  async function api(path, opts = {}) {
    const r = await fetch(API + path, { headers: { "Content-Type": "application/json" }, ...opts });
    if (!r.ok) throw new Error((await r.json().catch(() => ({}))).detail || r.statusText);
    return r.json();
  }
  const post = (path, body) => api(path, { method: "POST", body: JSON.stringify(body || {}) });
  let toastT;
  function toast(msg) { const t = $("#toast"); t.textContent = msg; t.classList.add("on"); clearTimeout(toastT); toastT = setTimeout(() => t.classList.remove("on"), 2600); }

  // fit the 960x544 canvas when previewed in a bigger browser window
  function fit() {
    const k = Math.min(innerWidth / 960, innerHeight / 544);
    $("#device").style.transform = k > 1.02 || k < 0.98 ? `scale(${k})` : "";
  }
  addEventListener("resize", fit); fit();

  setInterval(() => { const d = new Date(); $("#clock").textContent = d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }); }, 1000);

  // ---------------------------------------------------------------- routing
  function go(name) {
    state.screen = name;
    $$(".screen").forEach((s) => s.classList.toggle("active", s.id === "screen-" + name));
    $$("#rail button").forEach((b) => b.classList.toggle("active", b.dataset.go === name));
    $("#pill-text").textContent = $("#screen-" + name).dataset.label;
    if (name !== "chat") OSK.hide();
    if (name === "home") refreshHome();
    if (name === "chat") loadConvs();
    if (name === "settings") refreshStats();
    if (name === "plan") renderPlan();
  }
  document.addEventListener("click", (e) => { const b = e.target.closest("[data-go]"); if (b) go(b.dataset.go); });

  // ---------------------------------------------------------------- status
  function applyStatus(s) {
    state.status = s;
    const ok = s.model && s.model.ok;
    $("#led").className = "led " + (ok ? "ok" : "warn");
    const chip = (el, label, good) => { el.textContent = label; el.className = "chip " + (good ? "ok" : "bad"); };
    chip($("#chip-model"), "MODEL " + (ok ? "READY" : "OFFLINE"), ok);
    chip($("#chip-screen"), s.screen.signal ? "SCREEN LIVE" : "NO SIGNAL", s.screen.signal);
    chip($("#chip-pc"), s.pc_app_connected ? "PC APP LINKED" : "PC APP OFF", s.pc_app_connected);
    $(".screen-card").classList.toggle("nosig", !s.screen.signal);
    $("#ver").textContent = "v" + s.version;
    if (s.plan) setPlan(s.plan, false);
    if (s.update) applyUpdate(s.update);
  }
  async function refreshStatus() { try { applyStatus(await api("/api/status")); } catch { $("#led").className = "led"; } }

  // ---------------------------------------------------------------- events
  let ws;
  function connectEvents() {
    ws = new WebSocket(API.replace(/^http/, "ws") + "/ws/events?client=device");
    ws.onmessage = (m) => onEvent(JSON.parse(m.data));
    ws.onclose = () => setTimeout(connectEvents, 1500);
  }
  function onEvent(e) {
    switch (e.type) {
      case "hello": applyStatus(e.status); break;
      case "screen.signal": refreshStatus(); break;
      case "screen.changed": if (state.screen === "home") loadShot($("#screen-img")); break;
      case "pc.connected": refreshStatus(); break;
      case "plan.proposed": setPlan(e.plan, true); break;
      case "plan.running": case "plan.stopped": case "plan.finished": setPlan(e.plan, false); break;
      case "plan.step": if (state.plan && state.plan.id === e.plan_id) { const st = state.plan.steps[e.index]; st.status = e.status; if (e.status === "running") state.plan.current = e.index; renderPlan(); } break;
      case "voice.start": if (e.origin === "orb") { Orb.setMode("listening"); Orb.setRingText(""); } break;
      case "voice.level": if (e.origin === "orb" || state.screen === "orb") { Orb.setLevel(e.level); wave(e.level); } break;
      case "voice.partial": if (e.origin === "orb") Orb.setRingText(e.text); else if (e.origin === "device-chat") $("#input").textContent = e.text; break;
      case "voice.final": onVoiceFinal(e); break;
      case "voice.error": toast("Voice: " + e.error); break;
      case "chat.user": if (e.origin === "notch" && state.screen === "chat" && state.conv === e.conversation_id) loadMessages(); break;
      case "update.status": applyUpdate(e.status); break;
    }
  }

  // ---------------------------------------------------------------- ORB
  const waveBars = $$("#wave i");
  function wave(level) {
    waveBars.forEach((b, i) => { const k = Math.sin((i / waveBars.length) * Math.PI); b.style.height = 5 + Math.round(k * level * 26 * (0.6 + Math.random() * 0.6)) + "px"; });
  }
  $("#orb").addEventListener("click", async () => {
    if (Orb.mode === "listening") { await post("/api/voice/stop", { origin: "orb" }); return; }
    if (Orb.mode === "thinking") return;
    Orb.setMode("listening");
    Orb.setRingText("");
    $("#orb-listen-label").textContent = "LISTENING";
    try {
      const r = await post("/api/voice/listen", { origin: "orb" });
      if (r.source === "pc" && !r.pc_connected) {
        $("#orb-listen-label").textContent = "OPEN THE WINDOWS APP FOR VOICE";
        setTimeout(() => { if (Orb.mode === "listening") { Orb.setMode("idle"); go("chat"); OSK.show($("#input"), send); } }, 2200);
      }
    } catch (err) { toast(err.message); Orb.setMode("idle"); }
  });
  function onVoiceFinal(e) {
    if (e.origin === "device-chat") { if (e.text) { $("#input").textContent = e.text; send(); } $("#mic-btn").classList.remove("rec"); return; }
    if (e.origin !== "orb") return;
    if (!e.text) { Orb.setMode("idle"); return; }
    askFromOrb(e.text);
  }
  async function askFromOrb(question) {
    state.orbQuestion = question;
    Orb.setRingText(question);
    Orb.setMode("thinking");
    $("#orb-q").textContent = "“" + question + "”";
    $("#orb-a").textContent = "";
    let shown = false;
    await streamChat({ text: question, conversation_id: state.orbConv, mode: "chat", include_screen: true, origin: "orb" }, {
      meta: (m) => { state.orbConv = m.conversation_id; localStorage.setItem("orbConv", m.conversation_id); },
      token: (t) => { if (!shown) { shown = true; Orb.setMode("answer"); } $("#orb-a").textContent += t; },
      done: (d) => { Orb.setMode("answer"); $("#orb-a").textContent = d.text; },
      error: (err) => { Orb.setMode("answer"); $("#orb-a").textContent = "Sorry — " + err; },
    });
  }
  $("#orb-continue").addEventListener("click", () => { state.conv = state.orbConv; Orb.setMode("idle"); go("chat"); });
  $("#orb-dismiss").addEventListener("click", () => Orb.setMode("idle"));

  // ---------------------------------------------------------------- SSE chat
  async function streamChat(body, h) {
    state.busy = true;
    try {
      const r = await fetch(API + "/api/chat", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
      const reader = r.body.getReader();
      const dec = new TextDecoder();
      let buf = "";
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        buf += dec.decode(value, { stream: true });
        let i;
        while ((i = buf.indexOf("\n\n")) >= 0) {
          const line = buf.slice(0, i).trim(); buf = buf.slice(i + 2);
          if (!line.startsWith("data:")) continue;
          const ev = JSON.parse(line.slice(5));
          if (h[ev.type]) h[ev.type](ev.type === "token" ? ev.text : ev.type === "error" ? ev.error : ev);
        }
      }
    } catch (err) { h.error && h.error(err.message); }
    finally { state.busy = false; }
  }

  // ---------------------------------------------------------------- HOME
  const ICONS = {
    eye: '<path d="M2 12s4-7 10-7 10 7 10 7-4 7-10 7S2 12 2 12z"/><circle cx="12" cy="12" r="3"/>',
    alert: '<path d="M12 3l10 18H2z"/><path d="M12 10v4M12 17h.01"/>',
    pen: '<path d="M4 20h4L20 8l-4-4L4 16z"/>',
    grid: '<rect x="4" y="4" width="7" height="7" rx="1"/><rect x="13" y="4" width="7" height="7" rx="1"/><rect x="4" y="13" width="7" height="7" rx="1"/><rect x="13" y="13" width="7" height="7" rx="1"/>',
    spark: '<path d="M12 3v6M12 15v6M3 12h6M15 12h6"/>',
  };
  function loadShot(img) { img.src = API + "/api/screen.jpg?max_side=720&t=" + Date.now(); }
  async function refreshHome() {
    const h = new Date().getHours();
    $("#greet").textContent = h < 5 ? "STILL UP?" : h < 12 ? "GOOD MORNING" : h < 18 ? "GOOD AFTERNOON" : "GOOD EVENING";
    loadShot($("#screen-img"));
    try {
      const sug = await api("/api/suggestions");
      $("#suggestions").innerHTML = sug.map((s, i) => `<button data-i="${i}"><span class="ic"><svg viewBox="0 0 24 24">${ICONS[s.icon] || ICONS.spark}</svg></span><span><div class="t">${esc(s.title)}</div><div class="m">${s.mode === "act" ? "DO IT FOR ME" : "ASK"}</div></span></button>`).join("");
      $$("#suggestions button").forEach((b) => b.onclick = () => { const s = sug[b.dataset.i]; state.conv = null; setMode(s.mode); go("chat"); $("#input").textContent = s.prompt; send(); });
    } catch {}
  }
  setInterval(() => { if (state.screen === "home") loadShot($("#screen-img")); }, 4000);

  // ---------------------------------------------------------------- CHAT
  async function loadConvs() {
    try {
      const list = await api("/api/conversations");
      $("#conv-list").innerHTML = list.map((c) => `<button data-id="${c.id}" class="${c.id === state.conv ? "on" : ""}">${esc(c.title)}</button>`).join("");
      $$("#conv-list button").forEach((b) => b.onclick = () => { state.conv = b.dataset.id; loadConvs(); });
      await loadMessages();
    } catch {}
  }
  function bubble(role, text, meta) {
    const d = document.createElement("div");
    d.className = "msg " + role;
    d.innerHTML = (meta ? `<span class="meta">${esc(meta)}</span>` : "") + `<span class="txt">${esc(text)}</span>`;
    $("#messages").appendChild(d);
    $("#messages").scrollTop = 1e9;
    return d;
  }
  async function loadMessages() {
    const box = $("#messages");
    if (!state.conv) { box.innerHTML = `<div class="empty"><h1>WHAT CAN I DO?</h1><p>Ask about your screen, or switch to ACT to let me do it.</p></div>`; return; }
    const msgs = await api(`/api/conversations/${state.conv}/messages`);
    box.innerHTML = "";
    msgs.forEach((m) => bubble(m.role, m.content, m.role === "user" && m.has_image ? "WITH SCREEN" : m.in_window ? "" : "FROM NVME"));
  }
  function setMode(m) { state.mode = m; $$("#mode-seg button").forEach((b) => b.classList.toggle("on", b.dataset.mode === m)); }
  $$("#mode-seg button").forEach((b) => b.onclick = () => setMode(b.dataset.mode));
  $("#screen-toggle").onclick = () => { state.withScreen = !state.withScreen; $("#screen-toggle").classList.toggle("on", state.withScreen); };
  $("#new-chat").onclick = () => { state.conv = null; loadConvs(); };
  $("#mic-btn").onclick = async () => {
    const r = await post("/api/voice/listen", { origin: "device-chat" }).catch((e) => ({ error: e.message }));
    if (r.listening) $("#mic-btn").classList.add("rec"); else toast(r.error || "Open the Windows app to use the PC microphone");
  };
  OSK.attach($("#input"), send);
  $("#send").onclick = send;

  async function send() {
    const text = $("#input").textContent.trim();
    if (!text || state.busy) return;
    $("#input").textContent = "";
    OSK.hide();
    if (!state.conv) $("#messages").innerHTML = "";
    bubble("user", text, state.withScreen ? "WITH SCREEN" : "");
    const out = bubble("assistant", "");
    out.classList.add("typing");
    const txt = out.querySelector(".txt");
    let raw = "";
    await streamChat({ text, conversation_id: state.conv, mode: state.mode, include_screen: state.withScreen, origin: "device" }, {
      status: (s) => { txt.textContent = s.text; },
      meta: (m) => { state.conv = m.conversation_id; if (m.recalled && m.recalled.length) out.querySelector(".txt").insertAdjacentHTML("beforebegin", `<span class="meta">RECALLED ${m.recalled.length} FROM HISTORY</span>`); },
      token: (t) => { raw += t; txt.textContent = raw.split("```")[0]; $("#messages").scrollTop = 1e9; },
      done: (d) => {
        out.classList.remove("typing");
        txt.textContent = d.text;
        if (d.plan) out.insertAdjacentHTML("beforeend", `<br><button class="btn ghost small plan-link" data-go="plan">REVIEW PLAN · ${d.plan.steps.length} STEPS</button>`);
        if (d.plan_error) out.insertAdjacentHTML("beforeend", `<span class="meta" style="color:var(--danger)">PLAN REJECTED: ${esc(d.plan_error)}</span>`);
        loadConvs();
      },
      error: (err) => { out.classList.remove("typing"); txt.textContent = "⚠ " + err; },
    });
  }

  // ---------------------------------------------------------------- PLAN
  function setPlan(p, jump) {
    state.plan = p;
    $("#plan-dot").classList.toggle("on", p && p.status === "pending");
    if (jump && p.status === "pending") go("plan"); else if (state.screen === "plan") renderPlan();
  }
  function renderPlan() {
    const p = state.plan;
    const live = p && (p.status === "pending" || p.status === "running");
    $("#plan-approve").disabled = !(p && p.status === "pending");
    $("#plan-stop").disabled = !live;
    if (!p) { $("#plan-title").textContent = "NOTHING TO APPROVE"; $("#plan-status").textContent = "NO PLAN"; $("#steps").innerHTML = ""; $("#plan-marks").innerHTML = ""; return; }
    const label = { pending: "APPROVAL NEEDED", running: "RUNNING ON YOUR PC", done: "COMPLETED", stopped: "STOPPED", failed: "FAILED", rejected: "REJECTED" }[p.status];
    $("#plan-status").textContent = `${label} · ${p.steps.length} STEPS`;
    $("#plan-title").textContent = p.title;
    const activeIdx = p.status === "running" ? p.current : p.status === "pending" ? 0 : -1;
    $("#steps").innerHTML = p.steps.map((s, i) => {
      const cls = ["step", s.status, i === activeIdx ? "active" : ""].join(" ");
      const st = { pending: "QUEUED", running: "RUNNING", done: "DONE", failed: "FAILED", skipped: "SKIPPED" }[s.status];
      return `<div class="${cls}"><span class="n">${String(i + 1).padStart(2, "0")}</span><span class="d">${esc(s.description)}${s.error ? `<br><small class="fine">${esc(s.error)}</small>` : ""}</span><span class="s">${st}</span></div>`;
    }).join("");
    const act = $("#steps .active"); if (act) act.scrollIntoView({ block: "nearest" });
    // where clicks will land, drawn over the current screenshot
    $("#plan-marks").innerHTML = p.steps.map((s, i) => s.x == null ? "" :
      `<circle cx="${s.x}" cy="${s.y}" r="26"/><circle class="lbl" cx="${s.x}" cy="${s.y}" r="0"/><text x="${s.x + 32}" y="${s.y + 12}" class="lbl">${i + 1}</text>`).join("");
    if (!$("#plan-shot").src || p.status === "pending") loadShot($("#plan-shot"));
  }
  $("#plan-approve").onclick = async () => { try { setPlan(await post("/api/plan/approve", { plan_id: state.plan.id })); } catch (e) { toast(e.message); } };
  $("#plan-stop").onclick = async () => { try { const p = await post("/api/plan/stop"); if (p) setPlan(p); toast("Stopped"); } catch (e) { toast(e.message); } };

  // ---------------------------------------------------------------- SETTINGS
  async function refreshStats() {
    try {
      const s = await api("/api/context/stats");
      const r = s.ram, n = s.nvme;
      $("#ram-num").textContent = `${fmtBytes(r.used)} / ${fmtBytes(r.total)}`;
      $("#ram-bar").style.width = (100 * r.used / Math.max(1, r.total)).toFixed(1) + "%";
      $("#ram-window").textContent = `${r.window_tokens.toLocaleString()} / ${r.window_budget.toLocaleString()} tok`;
      $("#win-bar").style.width = (100 * r.window_tokens / Math.max(1, r.window_budget)).toFixed(1) + "%";
      $("#ram-cached").textContent = r.cached_windows;
      $("#ram-swap").textContent = fmtBytes(r.swap_used);
      const used = n.total - n.free;
      $("#nvme-num").textContent = `${fmtBytes(used)} / ${fmtBytes(n.total)}`;
      const parts = [n.history_db + n.frames, n.kv_cache, n.models, Math.max(0, used - n.history_db - n.frames - n.kv_cache - n.models)];
      $("#nvme-stack").innerHTML = parts.map((b) => `<i style="width:${(100 * b / Math.max(1, n.total)).toFixed(2)}%"></i>`).join("");
      $("#nv-hist").textContent = `${fmtBytes(n.history_db)} · ${n.conversations} chats`;
      $("#nv-kv").textContent = fmtBytes(n.kv_cache);
      $("#nv-frames").textContent = fmtBytes(n.frames);
      $("#nv-models").textContent = fmtBytes(n.models);
      $("#nv-off").textContent = `${n.messages_offloaded} / ${n.messages}`;
      $("#kv-line").textContent = `${s.kv.offloads} saved to NVMe · ${s.kv.restores} restored${r.active_conversation ? " · live chat in RAM" : " · nothing live"}`;
    } catch {}
  }
  setInterval(() => { if (state.screen === "settings") refreshStats(); }, 3000);
  $("#offload-now").onclick = async () => { await post("/api/context/offload"); refreshStats(); toast("Context saved to NVMe"); };
  function applyUpdate(u) {
    const line = { idle: "Up to date check pending", checking: "Checking GitHub…", "up-to-date": "Up to date", offline: "Offline — will retry", available: `Version ${u.available} available`, downloading: `Downloading… ${u.progress}%`, verifying: "Verifying signature…", ready: `Version ${u.available} ready to install`, installing: "Installing — the device will restart", error: "Update failed: " + (u.error || "") }[u.state] || u.state;
    $("#upd-line").textContent = line;
    $("#upd-install").hidden = !(u.state === "available" || u.state === "ready");
  }
  $("#upd-check").onclick = async () => { try { applyUpdate(await post("/api/update/check")); } catch (e) { toast(e.message); } };
  $("#upd-install").onclick = async () => { try { applyUpdate(await post("/api/update/install")); } catch (e) { toast(e.message); } };

  // ---------------------------------------------------------------- boot
  connectEvents();
  refreshStatus();
  setInterval(refreshStatus, 15000);
  // demo hooks for the test plan / screenshots: ?screen=plan, ?orb=listening
  const q = new URLSearchParams(location.search);
  if (q.get("screen")) go(q.get("screen"));
  window.__violoop = { go, askFromOrb, state, Orb };
})();
