"""Deterministic stand-in model for development and tests (VIOLOOP_MOCK=1)."""
from __future__ import annotations

import asyncio
import json
from typing import AsyncIterator

from .base import Backend


class MockBackend(Backend):
    name = "mock"

    def __init__(self, delay: float = 0.01) -> None:
        self.delay = delay
        self.saved: dict[str, int] = {}
        self.live_tokens = 0
        self.last_messages: list[dict] = []

    async def stream_chat(self, messages, max_tokens, temperature) -> AsyncIterator[str]:
        self.last_messages = messages
        user = next((m for m in reversed(messages) if m["role"] == "user"), {"content": ""})
        text = user["content"]
        sys_ = messages[0]["content"] if messages and messages[0]["role"] == "system" else ""
        has_img = bool(user.get("images"))
        if "ACTION MODE" in sys_:
            reply = (
                "I'll open the Start menu and search for Notepad.\n```json\n"
                + json.dumps({"plan": {"title": "Open Notepad", "steps": [
                    {"action": "key", "keys": "win", "label": "Open Start menu"},
                    {"action": "wait", "seconds": 0.5},
                    {"action": "type", "text": "notepad", "label": "Search for Notepad"},
                    {"action": "key", "keys": "enter", "label": "Launch Notepad"},
                    {"action": "click", "x": 500, "y": 400, "label": "Focus the editor"},
                ]}})
                + "\n```"
            )
        else:
            seen = " I can see your screen: a window with a blue title bar and a Submit button." if has_img else ""
            reply = f"(mock model) You said: \"{text[-200:]}\".{seen} Ask me to do something on the PC and I'll propose a plan."
        self.live_tokens += len(reply) // 4
        for word in reply.split(" "):
            await asyncio.sleep(self.delay)
            yield word + " "

    async def health(self) -> dict:
        return {"ok": True, "status": "mock", "model": "mock"}

    async def save_state(self, key: str) -> bool:
        self.saved[key] = self.live_tokens
        return True

    async def restore_state(self, key: str) -> bool:
        if key in self.saved:
            self.live_tokens = self.saved[key]
            return True
        return False

    async def drop_state(self) -> None:
        self.live_tokens = 0
