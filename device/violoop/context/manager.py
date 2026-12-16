"""Context offloading: hot window in RAM, history + KV cache on NVMe.

Prompt layout (order matters for llama.cpp prompt caching):

  [system: instructions + rolling digest of evicted turns]   <- changes only on eviction
  [window turns, oldest -> newest]                           <- append-only between evictions
  [user: <recalled snippets> + question (+ screenshot)]      <- the only part that varies per turn

Because the recalled snippets live in the *last* message, the cached KV prefix
stays valid turn after turn, so restoring a conversation's KV from NVMe skips
re-encoding its history.
"""
from __future__ import annotations

import asyncio
import logging
import os
import time
from collections import OrderedDict
from pathlib import Path

from ..llm.base import Backend
from .store import HistoryStore, estimate_tokens

log = logging.getLogger("violoop.context")

SYSTEM_CHAT = (
    "You are Violoop, a private AI assistant running entirely on a small device next to the user's PC. "
    "You can see the PC screen when a screenshot is attached. Be concise and concrete. "
    "If the user wants something done on the PC, explain briefly and tell them to switch on Act mode."
)
SYSTEM_ACT = (
    "You are Violoop in ACTION MODE. You control the user's Windows PC through a USB keyboard and mouse, "
    "and you see the PC screen in the attached screenshot. Every plan is shown to the user for approval "
    "before it runs. Reply with one short sentence, then a JSON block:\n"
    '```json\n{"plan": {"title": "...", "steps": [{"action": "click", "x": 0-1000, "y": 0-1000, "label": "..."}]}}\n```\n'
    "Coordinates are on a 0..1000 grid over the screenshot (0,0 = top-left). Allowed actions: "
    "click, double_click, right_click, move (x,y); drag (x,y,x2,y2); scroll (amount: + up, - down); "
    "type (text); key (keys like \"ctrl+s\", \"win\", \"enter\", \"alt+tab\"); wait (seconds). "
    "Use at most 12 steps. Prefer keyboard shortcuts when reliable. Never enter passwords or payment details. "
    "If the task is unsafe or unclear, reply without a plan and ask."
)


def mem_info() -> dict[str, int]:
    out: dict[str, int] = {}
    try:
        with open("/proc/meminfo") as f:
            for line in f:
                k, v = line.split(":", 1)
                out[k] = int(v.split()[0]) * 1024
    except OSError:
        pass
    return out


def dir_bytes(p: Path) -> int:
    total = 0
    if p.exists():
        for root, _dirs, files in os.walk(p):
            for fn in files:
                try:
                    total += os.path.getsize(os.path.join(root, fn))
                except OSError:
                    pass
    return total


class ContextManager:
    def __init__(self, cfg: dict, model_cfg: dict, store: HistoryStore, backend: Backend, data_dir: Path) -> None:
        self.cfg = cfg
        self.model_cfg = model_cfg
        self.store = store
        self.backend = backend
        self.data_dir = data_dir
        self.kv_dir = data_dir / "kv"
        self.kv_dir.mkdir(parents=True, exist_ok=True)
        self._ram: OrderedDict[str, list[dict]] = OrderedDict()
        self.active: str | None = None
        self.active_dirty = False  # live KV differs from what's on NVMe
        self.last_activity = time.time()
        self.offloads = 0
        self.restores = 0
        self.lock = asyncio.Lock()  # one generation at a time (single llama.cpp slot)

    # ---- RAM window cache -----------------------------------------------
    def window(self, cid: str) -> list[dict]:
        if cid in self._ram:
            self._ram.move_to_end(cid)
            return self._ram[cid]
        win = self.store.messages(cid, only_window=True)
        self._ram[cid] = win
        while len(self._ram) > int(self.cfg["ram_conversations"]):
            old, _ = self._ram.popitem(last=False)
            log.debug("window of %s dropped from RAM (still on NVMe)", old)
        return win

    def record(self, cid: str, role: str, content: str, image_path: str | None = None) -> int:
        mid = self.store.add_message(cid, role, content, image_path)
        self.window(cid).append({"id": mid, "role": role, "content": content, "image_path": image_path,
                                 "tokens": estimate_tokens(content), "in_window": 1})
        return mid

    # ---- KV cache switching ----------------------------------------------
    async def activate(self, cid: str) -> None:
        """Make `cid` the conversation held in the model's KV cache."""
        if self.active == cid:
            return
        if self.active and self.active_dirty:
            await self.offload_active("switch")
        else:
            await self.backend.drop_state()
        conv = self.store.conversation(cid)
        if conv and conv["kv_saved"] and await self.backend.restore_state(cid):
            self.restores += 1
            log.info("restored KV cache of %s from NVMe", cid)
        self.active = cid
        self.active_dirty = False

    async def offload_active(self, reason: str) -> bool:
        if not self.active:
            return False
        ok = await self.backend.save_state(self.active)
        if ok:
            self.store.set_kv_saved(self.active, True)
            self.offloads += 1
            log.info("KV cache of %s saved to NVMe (%s)", self.active, reason)
        await self.backend.drop_state()
        self.active, self.active_dirty = None, False
        return ok

    async def maintenance(self) -> None:
        """Periodic: idle offload and memory guard. Never runs during a generation."""
        if self.lock.locked() or not self.active:
            return
        async with self.lock:
            avail = mem_info().get("MemAvailable", 1 << 40)
            if avail < int(self.cfg["min_mem_available_mb"]) * 1024 * 1024:
                await self.offload_active(f"memory pressure, {avail >> 20} MB available")
            elif self.active_dirty and time.time() - self.last_activity > float(self.cfg["kv_idle_offload_s"]):
                await self.offload_active("idle")

    # ---- prompt building -------------------------------------------------
    def _evict_to_budget(self, cid: str, win: list[dict], budget: int) -> None:
        img_cost = int(self.model_cfg["image_tokens"])
        def cost(m: dict) -> int:
            return m["tokens"] + (img_cost if m.get("image_path") else 0)
        total = sum(cost(m) for m in win)
        evicted: list[dict] = []
        while win and total > budget:
            m = win.pop(0)
            total -= cost(m)
            evicted.append(m)
        # keep pairs aligned: never start the window with an assistant turn
        while win and win[0]["role"] == "assistant":
            m = win.pop(0)
            evicted.append(m)
        if not evicted:
            return
        self.store.evict([m["id"] for m in evicted])
        conv = self.store.conversation(cid) or {"summary": ""}
        lines = [f"- {m['role']}: {' '.join(m['content'].split())[:160]}" for m in evicted]
        digest = (conv["summary"] + "\n" + "\n".join(lines)).strip()
        self.store.set_summary(cid, digest[-1500:])  # keep the most recent part of the digest
        log.info("evicted %d messages of %s from the hot window", len(evicted), cid)

    def recall(self, cid: str, text: str, window_ids: set[int]) -> list[dict]:
        hits = self.store.search(text, limit=int(self.cfg["recall_hits"]), exclude_conv=cid, exclude_ids=window_ids)
        return hits

    def build(self, cid: str, user_text: str, image: bytes | None, act: bool) -> tuple[list[dict], list[dict]]:
        """Returns (messages for the model, recall hits shown to the user)."""
        system = SYSTEM_ACT if act else SYSTEM_CHAT
        conv = self.store.conversation(cid) or {"summary": ""}
        img_cost = int(self.model_cfg["image_tokens"])
        reserve = estimate_tokens(system) + estimate_tokens(conv["summary"]) + estimate_tokens(user_text) \
            + (img_cost if image else 0) + int(self.cfg["recall_max_chars"]) // 3
        win = self.window(cid)
        self._evict_to_budget(cid, win, max(512, int(self.cfg["window_tokens"]) - reserve))
        conv = self.store.conversation(cid) or {"summary": ""}
        if conv["summary"]:
            system += "\n\nEarlier in this conversation (older turns, stored on disk):\n" + conv["summary"]

        msgs: list[dict] = [{"role": "system", "content": system}]
        max_imgs = int(self.cfg["max_images_in_window"]) - (1 if image else 0)
        with_img = [m for m in win if m.get("image_path")][-max_imgs:] if max_imgs > 0 else []
        keep_ids = {m["id"] for m in with_img}
        for m in win:
            images: list[bytes] = []
            content = m["content"]
            if m.get("image_path"):
                if m["id"] in keep_ids:
                    try:
                        images = [Path(m["image_path"]).read_bytes()]
                    except OSError:
                        content = "[screenshot no longer available] " + content
                else:
                    content = "[screenshot] " + content
            msgs.append({"role": m["role"], "content": content, "images": images})

        hits = self.recall(cid, user_text, {m["id"] for m in win})
        prefix = ""
        if hits:
            budget = int(self.cfg["recall_max_chars"])
            lines = []
            for h in hits:
                snippet = " ".join(h["content"].split())[:300]
                line = f"- ({h['title']}, {h['role']}): {snippet}"
                if budget - len(line) < 0:
                    break
                budget -= len(line)
                lines.append(line)
            prefix = "Relevant earlier context from saved history:\n" + "\n".join(lines) + "\n\n"
        msgs.append({"role": "user", "content": prefix + user_text, "images": [image] if image else []})
        return msgs, hits

    # ---- stats -----------------------------------------------------------
    def stats(self) -> dict:
        mi = mem_info()
        win_tokens = 0
        if self.active and self.active in self._ram:
            win_tokens = sum(m["tokens"] for m in self._ram[self.active])
        st = self.store.stats()
        try:
            disk = os.statvfs(self.data_dir)
            disk_total, disk_free = disk.f_blocks * disk.f_frsize, disk.f_bavail * disk.f_frsize
        except OSError:
            disk_total = disk_free = 0
        rss = 0
        try:
            with open("/proc/self/status") as f:
                for line in f:
                    if line.startswith("VmRSS:"):
                        rss = int(line.split()[1]) * 1024
        except OSError:
            pass
        return {
            "ram": {
                "total": mi.get("MemTotal", 0), "available": mi.get("MemAvailable", 0),
                "used": mi.get("MemTotal", 0) - mi.get("MemAvailable", 0),
                "swap_used": mi.get("SwapTotal", 0) - mi.get("SwapFree", 0),
                "daemon_rss": rss,
                "active_conversation": self.active, "window_tokens": win_tokens,
                "window_budget": int(self.cfg["window_tokens"]),
                "cached_windows": len(self._ram),
            },
            "nvme": {
                "total": disk_total, "free": disk_free,
                "history_db": st["db_bytes"], "kv_cache": dir_bytes(self.kv_dir),
                "frames": dir_bytes(self.data_dir / "frames"), "models": dir_bytes(self.data_dir / "models"),
                "conversations": st["conversations"], "messages": st["messages"],
                "messages_offloaded": st["messages"] - st["in_window"],
            },
            "kv": {"offloads": self.offloads, "restores": self.restores, "dirty": self.active_dirty},
        }
