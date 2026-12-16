"""Model backend interface.

A message is {"role": "system"|"user"|"assistant", "content": str, "images": [jpeg bytes]}.
Backends stream text deltas and can park/restore their KV cache on NVMe so a
conversation resumes without re-reading its whole history.
"""
from __future__ import annotations

from abc import ABC, abstractmethod
from typing import AsyncIterator


class Backend(ABC):
    name = "base"
    supports_images = True

    @abstractmethod
    def stream_chat(self, messages: list[dict], max_tokens: int, temperature: float) -> AsyncIterator[str]:
        """Yield text deltas."""

    async def health(self) -> dict:
        return {"ok": True}

    # --- KV cache offloading (optional) -----------------------------------
    async def save_state(self, key: str) -> bool:
        """Write the live KV cache to NVMe under `key`. Returns True if saved."""
        return False

    async def restore_state(self, key: str) -> bool:
        """Load a KV cache saved under `key` back into memory."""
        return False

    async def drop_state(self) -> None:
        """Free the live KV cache (after saving) to release RAM."""

    async def abort(self) -> None:
        """Stop the current generation."""

    async def close(self) -> None:
        pass
