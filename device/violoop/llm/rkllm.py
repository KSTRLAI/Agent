"""RK3588 NPU backend using Rockchip's RKLLM runtime (librkllmrt.so) via ctypes.

* LLM: an RKLLM-converted model (.rkllm, e.g. Qwen2-VL-2B/7B or MiniCPM-V w8a8)
  built with rkllm-toolkit for target rk3588.
* Vision: the matching vision encoder converted to RKNN (.rknn) and run with
  rknn-toolkit-lite2 (`rknnlite`), which produces image embeddings fed to RKLLM
  as RKLLM_INPUT_MULTIMODAL.
* KV offload: RKLLM's prompt cache (`rkllm_load_prompt_cache` / save flag) is
  written to the NVMe per conversation.

The structs below match rkllm.h from rknn-llm **release-v1.2.3** (checked field by field). Rockchip changes these
structs between releases. If you install another runtime version, compare
the structs with its rkllm.h (the self-test `python -m violoop.llm.rkllm` prints sizes).
"""
from __future__ import annotations

import asyncio
import ctypes as C
import io
import os
import threading
from pathlib import Path
from typing import AsyncIterator

import numpy as np

from .base import Backend

LLMHandle = C.c_void_p
RKLLM_RUN_NORMAL, RKLLM_RUN_WAITING, RKLLM_RUN_FINISH, RKLLM_RUN_ERROR = 0, 1, 2, 3
RKLLM_INPUT_PROMPT, RKLLM_INPUT_TOKEN, RKLLM_INPUT_EMBED, RKLLM_INPUT_MULTIMODAL = 0, 1, 2, 3
RKLLM_INFER_GENERATE = 0


class RKLLMExtendParam(C.Structure):
    _fields_ = [("base_domain_id", C.c_int32), ("embed_flash", C.c_int8), ("enabled_cpus_num", C.c_int8),
                ("enabled_cpus_mask", C.c_uint32), ("n_batch", C.c_uint8), ("use_cross_attn", C.c_int8),
                ("reserved", C.c_uint8 * 104)]


class RKLLMParam(C.Structure):
    _fields_ = [("model_path", C.c_char_p), ("max_context_len", C.c_int32), ("max_new_tokens", C.c_int32),
                ("top_k", C.c_int32), ("n_keep", C.c_int32), ("top_p", C.c_float), ("temperature", C.c_float),
                ("repeat_penalty", C.c_float), ("frequency_penalty", C.c_float), ("presence_penalty", C.c_float),
                ("mirostat", C.c_int32), ("mirostat_tau", C.c_float), ("mirostat_eta", C.c_float),
                ("skip_special_token", C.c_bool), ("is_async", C.c_bool), ("img_start", C.c_char_p),
                ("img_end", C.c_char_p), ("img_content", C.c_char_p), ("extend_param", RKLLMExtendParam)]


class RKLLMEmbedInput(C.Structure):
    _fields_ = [("embed", C.POINTER(C.c_float)), ("n_tokens", C.c_size_t)]


class RKLLMTokenInput(C.Structure):
    _fields_ = [("input_ids", C.POINTER(C.c_int32)), ("n_tokens", C.c_size_t)]


class RKLLMMultiModelInput(C.Structure):
    _fields_ = [("prompt", C.c_char_p), ("image_embed", C.POINTER(C.c_float)), ("n_image_tokens", C.c_size_t),
                ("n_image", C.c_size_t), ("image_width", C.c_size_t), ("image_height", C.c_size_t)]


class _InputUnion(C.Union):
    _fields_ = [("prompt_input", C.c_char_p), ("embed_input", RKLLMEmbedInput),
                ("token_input", RKLLMTokenInput), ("multimodal_input", RKLLMMultiModelInput)]


class RKLLMInput(C.Structure):
    _anonymous_ = ("u",)
    _fields_ = [("role", C.c_char_p), ("enable_thinking", C.c_bool), ("input_type", C.c_int), ("u", _InputUnion)]


class RKLLMPromptCacheParam(C.Structure):
    _fields_ = [("save_prompt_cache", C.c_int), ("prompt_cache_path", C.c_char_p)]


class RKLLMInferParam(C.Structure):
    _fields_ = [("mode", C.c_int), ("lora_params", C.c_void_p),
                ("prompt_cache_params", C.POINTER(RKLLMPromptCacheParam)), ("keep_history", C.c_int)]


class RKLLMResult(C.Structure):
    # Only the leading fields are read; the rest of the struct is never touched.
    _fields_ = [("text", C.c_char_p), ("token_id", C.c_int32)]


CALLBACK = C.CFUNCTYPE(C.c_int, C.POINTER(RKLLMResult), C.c_void_p, C.c_int)


class VisionEncoder:
    """RKNN vision tower -> float32 [n_tokens, dim] embeddings."""

    def __init__(self, path: str, size: int) -> None:
        from rknnlite.api import RKNNLite  # type: ignore[import-not-found]

        self.size = size
        self.rk = RKNNLite()
        if self.rk.load_rknn(path) != 0 or self.rk.init_runtime(core_mask=RKNNLite.NPU_CORE_AUTO) != 0:
            raise RuntimeError(f"failed to load vision encoder {path}")

    def encode(self, jpeg: bytes) -> np.ndarray:
        from PIL import Image

        img = Image.open(io.BytesIO(jpeg)).convert("RGB")
        # letterbox to a square, as the Qwen2-VL / MiniCPM-V demo encoders expect
        side = max(img.size)
        canvas = Image.new("RGB", (side, side), (127, 127, 127))
        canvas.paste(img, ((side - img.width) // 2, (side - img.height) // 2))
        arr = np.asarray(canvas.resize((self.size, self.size)), dtype=np.uint8)[None]
        out = self.rk.inference(inputs=[arr], data_format="nhwc")[0]
        return np.ascontiguousarray(out.reshape(-1, out.shape[-1]).astype(np.float32))


class RKLLMBackend(Backend):
    name = "rkllm"

    def __init__(self, cfg: dict, kv_dir: Path) -> None:
        self.cfg = cfg
        self.kv_dir = kv_dir
        self.lib = C.CDLL(cfg["rkllm_lib"])
        self.lib.rkllm_createDefaultParam.restype = RKLLMParam
        self.lib.rkllm_init.argtypes = [C.POINTER(LLMHandle), C.POINTER(RKLLMParam), CALLBACK]
        self.lib.rkllm_run.argtypes = [LLMHandle, C.POINTER(RKLLMInput), C.POINTER(RKLLMInferParam), C.c_void_p]
        self.lib.rkllm_abort.argtypes = [LLMHandle]
        self.lib.rkllm_load_prompt_cache.argtypes = [LLMHandle, C.c_char_p]
        self.lib.rkllm_release_prompt_cache.argtypes = [LLMHandle]

        self._queue: asyncio.Queue | None = None
        self._loop: asyncio.AbstractEventLoop | None = None
        self._cb = CALLBACK(self._on_result)  # keep a reference: ctypes callbacks must outlive init
        p = self.lib.rkllm_createDefaultParam()
        p.model_path = cfg["rkllm_model"].encode()
        p.max_context_len = int(cfg["context_tokens"])
        p.max_new_tokens = int(cfg["max_new_tokens"])
        p.temperature = float(cfg["temperature"])
        p.top_k, p.top_p, p.repeat_penalty = 20, 0.8, 1.1
        p.skip_special_token = True
        p.is_async = False
        p.img_start, p.img_end, p.img_content = b"<|vision_start|>", b"<|vision_end|>", b"<|image_pad|>"
        p.extend_param.base_domain_id = 1
        p.extend_param.enabled_cpus_num = 4
        p.extend_param.enabled_cpus_mask = 0xF0  # big cores 4-7 (A76)
        p.extend_param.n_batch = 1
        self.handle = LLMHandle()
        if self.lib.rkllm_init(C.byref(self.handle), C.byref(p), self._cb) != 0:
            raise RuntimeError("rkllm_init failed (model path / runtime version?)")
        self.vision: VisionEncoder | None = None
        if os.path.exists(cfg["rkllm_vision"]):
            self.vision = VisionEncoder(cfg["rkllm_vision"], int(cfg["rkllm_vision_size"]))
        self.supports_images = self.vision is not None
        self._run_lock = threading.Lock()
        self._pending_cache: str | None = None

    def _on_result(self, result, _userdata, state) -> int:
        if self._loop and self._queue:
            if state == RKLLM_RUN_NORMAL and result and result.contents.text:
                txt = result.contents.text.decode("utf-8", errors="ignore")
                self._loop.call_soon_threadsafe(self._queue.put_nowait, txt)
            elif state in (RKLLM_RUN_FINISH, RKLLM_RUN_ERROR):
                self._loop.call_soon_threadsafe(self._queue.put_nowait, None if state == RKLLM_RUN_FINISH else RuntimeError("rkllm error"))
        return 0

    @staticmethod
    def _flatten(messages: list[dict]) -> str:
        # RKLLM applies the model's chat template to the *last* user turn; earlier turns are
        # folded into it so each call is stateless (keep_history=0) and fully reproducible.
        sys_ = "\n".join(m["content"] for m in messages if m["role"] == "system")
        turns = [f"{m['role'].upper()}: {m['content']}" for m in messages[:-1] if m["role"] != "system"]
        last = messages[-1]["content"]
        parts = [sys_] if sys_ else []
        if turns:
            parts.append("Conversation so far:\n" + "\n".join(turns))
        parts.append(last)
        return "\n\n".join(parts)

    def _run_blocking(self, messages: list[dict]) -> None:
        prompt = self._flatten(messages)
        imgs = messages[-1].get("images") or []
        inp = RKLLMInput(role=b"user", enable_thinking=False)
        keep = None
        if imgs and self.vision:
            emb = self.vision.encode(imgs[-1])
            keep = emb
            inp.input_type = RKLLM_INPUT_MULTIMODAL
            inp.multimodal_input = RKLLMMultiModelInput(
                prompt=("<image>" + prompt).encode(), image_embed=emb.ctypes.data_as(C.POINTER(C.c_float)),
                n_image_tokens=emb.shape[0], n_image=1, image_width=self.vision.size, image_height=self.vision.size)
        else:
            inp.input_type = RKLLM_INPUT_PROMPT
            inp.prompt_input = prompt.encode()
        cache = RKLLMPromptCacheParam(save_prompt_cache=0, prompt_cache_path=None)
        if self._pending_cache:
            cache = RKLLMPromptCacheParam(save_prompt_cache=1, prompt_cache_path=self._pending_cache.encode())
            self._pending_cache = None
        ip = RKLLMInferParam(mode=RKLLM_INFER_GENERATE, lora_params=None,
                             prompt_cache_params=C.pointer(cache), keep_history=0)
        with self._run_lock:
            self.lib.rkllm_run(self.handle, C.byref(inp), C.byref(ip), None)
        del keep

    async def stream_chat(self, messages, max_tokens, temperature) -> AsyncIterator[str]:
        self._loop = asyncio.get_running_loop()
        self._queue = asyncio.Queue()
        fut = self._loop.run_in_executor(None, self._run_blocking, messages)
        while True:
            item = await self._queue.get()
            if item is None:
                break
            if isinstance(item, Exception):
                raise item
            yield item
        await fut

    async def abort(self) -> None:
        self.lib.rkllm_abort(self.handle)

    async def health(self) -> dict:
        return {"ok": True, "status": "npu", "model": self.cfg["rkllm_model"], "vision": self.supports_images}

    def _cache_path(self, key: str) -> str:
        return str(self.kv_dir / f"rkllm-{key}.cache")

    async def save_state(self, key: str) -> bool:
        # RKLLM saves the prompt cache as a side effect of the *next* run.
        self._pending_cache = self._cache_path(key)
        return True

    async def restore_state(self, key: str) -> bool:
        p = self._cache_path(key)
        if not os.path.exists(p):
            return False
        return self.lib.rkllm_load_prompt_cache(self.handle, p.encode()) == 0

    async def drop_state(self) -> None:
        self.lib.rkllm_release_prompt_cache(self.handle)


if __name__ == "__main__":  # struct-size self test to compare against rkllm.h
    for s in (RKLLMParam, RKLLMExtendParam, RKLLMInput, RKLLMMultiModelInput, RKLLMInferParam):
        print(f"{s.__name__:24s} {C.sizeof(s)} bytes")
