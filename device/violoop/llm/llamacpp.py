"""llama.cpp `llama-server` backend (OpenAI-compatible API + slot save/restore).

llama-server is started by violoop-llm.service with (see os/overlay/etc/violoop/llm.env):
  --model <vlm>.gguf --mmproj <mmproj>.gguf --ctx-size 8192 --parallel 1
  --cache-type-k q8_0 --cache-type-v q8_0 --flash-attn
  --slot-save-path /var/lib/violoop/kv  --threads 4 (pinned to the A76 cores)

Slot 0 holds the active conversation. `save_state` writes its KV cache to the
NVMe, `restore_state` loads it back. Because the prompt prefix (system + summary
+ window) is kept stable, llama.cpp's prompt cache then skips re-processing it.
"""
from __future__ import annotations

import base64
import json
import re
from typing import AsyncIterator

import httpx

from .base import Backend

_SAFE = re.compile(r"[^A-Za-z0-9_.-]")


class LlamaCppBackend(Backend):
    name = "llamacpp"

    def __init__(self, url: str, timeout: float = 600) -> None:
        self.url = url.rstrip("/")
        self.client = httpx.AsyncClient(timeout=httpx.Timeout(timeout, connect=5))

    @staticmethod
    def _to_openai(messages: list[dict]) -> list[dict]:
        out = []
        for m in messages:
            imgs = m.get("images") or []
            if not imgs:
                out.append({"role": m["role"], "content": m["content"]})
                continue
            parts: list[dict] = [
                {"type": "image_url", "image_url": {"url": "data:image/jpeg;base64," + base64.b64encode(b).decode()}}
                for b in imgs
            ]
            parts.append({"type": "text", "text": m["content"]})
            out.append({"role": m["role"], "content": parts})
        return out

    async def stream_chat(self, messages, max_tokens, temperature) -> AsyncIterator[str]:
        body = {
            "messages": self._to_openai(messages),
            "stream": True,
            "max_tokens": max_tokens,
            "temperature": temperature,
            "cache_prompt": True,
            "id_slot": 0,
        }
        async with self.client.stream("POST", f"{self.url}/v1/chat/completions", json=body) as r:
            if r.status_code != 200:
                detail = (await r.aread()).decode(errors="replace")[:300]
                raise RuntimeError(f"llama-server HTTP {r.status_code}: {detail}")
            async for line in r.aiter_lines():
                if not line.startswith("data:"):
                    continue
                data = line[5:].strip()
                if data == "[DONE]":
                    break
                try:
                    chunk = json.loads(data)
                except json.JSONDecodeError:
                    continue
                for ch in chunk.get("choices", []):
                    delta = ch.get("delta", {}).get("content")
                    if delta:
                        yield delta

    async def health(self) -> dict:
        try:
            r = await self.client.get(f"{self.url}/health", timeout=3)
            props = {}
            try:
                pr = await self.client.get(f"{self.url}/props", timeout=3)
                if pr.status_code == 200:
                    j = pr.json()
                    props = {"model": j.get("model_path", ""), "n_ctx": j.get("default_generation_settings", {}).get("n_ctx")}
            except httpx.HTTPError:
                pass
            return {"ok": r.status_code == 200, "status": r.json().get("status", "") if r.status_code == 200 else r.text[:80], **props}
        except httpx.HTTPError as e:
            return {"ok": False, "status": f"unreachable: {e.__class__.__name__}"}

    async def _slot(self, action: str, key: str | None = None) -> bool:
        body = {"filename": _SAFE.sub("_", key) + ".bin"} if key else {}
        try:
            r = await self.client.post(f"{self.url}/slots/0", params={"action": action}, json=body, timeout=60)
            return r.status_code == 200
        except httpx.HTTPError:
            return False

    async def save_state(self, key: str) -> bool:
        return await self._slot("save", key)

    async def restore_state(self, key: str) -> bool:
        return await self._slot("restore", key)

    async def drop_state(self) -> None:
        await self._slot("erase")

    async def close(self) -> None:
        await self.client.aclose()
