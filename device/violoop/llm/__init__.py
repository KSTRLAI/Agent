from __future__ import annotations

import logging
from pathlib import Path

from .base import Backend

log = logging.getLogger("violoop.llm")


def make_backend(cfg: dict, kv_dir: Path) -> Backend:
    kind = cfg["backend"]
    if kind == "mock":
        from .mock import MockBackend

        return MockBackend()
    if kind == "rkllm":
        try:
            from .rkllm import RKLLMBackend

            return RKLLMBackend(cfg, kv_dir)
        except Exception as e:  # noqa: BLE001 - any NPU failure falls back to llama.cpp
            log.error("RKLLM backend unavailable (%s); falling back to llama.cpp", e)
    from .llamacpp import LlamaCppBackend

    return LlamaCppBackend(cfg["llamacpp_url"])
