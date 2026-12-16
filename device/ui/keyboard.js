/* Minimal on-screen keyboard for the touch display (Chromium on Linux has none).
   Works on a <div class="input"> text model, so the OS never pops its own IME. */
(function () {
  "use strict";
  const osk = document.getElementById("osk");
  const LAYOUTS = {
    abc: [["q","w","e","r","t","y","u","i","o","p"], ["a","s","d","f","g","h","j","k","l","'"], ["⇧","z","x","c","v","b","n","m","⌫"], ["123",",","space",".","?","↵"]],
    sym: [["1","2","3","4","5","6","7","8","9","0"], ["@","#","$","%","&","*","-","+","(",")"], ["abc","!",":",";","/","\"","_","=","⌫"], ["hide",",","space",".","?","↵"]],
  };
  let layout = "abc", shift = false, target = null, onEnter = null;

  function render() {
    osk.innerHTML = "";
    for (const row of LAYOUTS[layout]) {
      const r = document.createElement("div");
      r.className = "r";
      for (const k of row) {
        const b = document.createElement("button");
        b.dataset.k = k;
        b.textContent = k === "space" ? "" : (shift && k.length === 1 ? k.toUpperCase() : k);
        if (["⇧","⌫","123","abc","hide"].includes(k)) b.className = "w";
        if (k === "space") b.className = "space";
        if (k === "↵") b.className = "go w";
        if (k === "⇧" && shift) b.classList.add("on");
        r.appendChild(b);
      }
      osk.appendChild(r);
    }
  }

  function type(k) {
    if (!target) return;
    let v = target.textContent;
    if (k === "⌫") v = v.slice(0, -1);
    else if (k === "space") v += " ";
    else if (k === "↵") { if (onEnter) onEnter(); return; }
    else if (k === "⇧") { shift = !shift; render(); return; }
    else if (k === "123") { layout = "sym"; render(); return; }
    else if (k === "abc") { layout = "abc"; render(); return; }
    else if (k === "hide") { OSK.hide(); return; }
    else { v += shift ? k.toUpperCase() : k; if (shift) { shift = false; render(); } }
    target.textContent = v;
    target.scrollTop = target.scrollHeight;
  }

  osk.addEventListener("pointerdown", (e) => {
    const b = e.target.closest("button");
    if (!b) return;
    e.preventDefault();
    type(b.dataset.k);
  });

  // physical keyboard (dev browsers, or a USB keyboard plugged into the device)
  document.addEventListener("keydown", (e) => {
    if (!target || !target.classList.contains("focus")) return;
    if (e.key === "Enter" && !e.shiftKey) { e.preventDefault(); if (onEnter) onEnter(); return; }
    if (e.key === "Backspace") { e.preventDefault(); target.textContent = target.textContent.slice(0, -1); return; }
    if (e.key === "Escape") { OSK.hide(); return; }
    if (e.key.length === 1 && !e.ctrlKey && !e.metaKey) { e.preventDefault(); target.textContent += e.key; }
  });
  document.addEventListener("paste", (e) => {
    if (target && target.classList.contains("focus")) { e.preventDefault(); target.textContent += e.clipboardData.getData("text"); }
  });

  window.OSK = {
    attach(el, enter) {
      el.addEventListener("pointerdown", () => OSK.show(el, enter));
    },
    show(el, enter) {
      target = el; onEnter = enter;
      el.classList.add("focus");
      render();
      osk.hidden = false;
      document.getElementById("device").classList.add("osk-open");
    },
    hide() {
      osk.hidden = true;
      if (target) target.classList.remove("focus");
      document.getElementById("device").classList.remove("osk-open");
    },
  };
})();
