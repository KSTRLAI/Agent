"""Configuration: defaults, overridden by /etc/violoop/violoop.toml, overridden by env.

Set VIOLOOP_MOCK=1 to run on any Linux/macOS machine without the device hardware
(fake screen, HID writes recorded in memory, echo model, fake STT).
"""
from __future__ import annotations

import copy
import os
import tomllib
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

DEFAULTS: dict[str, Any] = {
    "server": {"host": "0.0.0.0", "port": 8765, "ui_dir": ""},
    "paths": {
        "data_dir": "/var/lib/violoop",  # on the NVMe root filesystem
    },
    "model": {
        # "llamacpp" (default, CPU/Vulkan), "rkllm" (NPU), "mock"
        "backend": "llamacpp",
        "llamacpp_url": "http://127.0.0.1:8080",
        "context_tokens": 8192,
        "max_new_tokens": 768,
        "temperature": 0.4,
        "image_tokens": 256,  # cost of one screenshot in the context budget
        "rkllm_lib": "/usr/lib/librkllmrt.so",
        "rkllm_model": "/var/lib/violoop/models/model.rkllm",
        "rkllm_vision": "/var/lib/violoop/models/vision.rknn",
        "rkllm_vision_size": 448,
        "rkllm_image_tokens": 256,
    },
    "context": {
        "window_tokens": 6144,  # hot window kept in RAM / KV
        "max_images_in_window": 2,
        "recall_hits": 4,
        "recall_max_chars": 1200,
        "ram_conversations": 4,  # conversations whose window stays cached in RAM
        "kv_idle_offload_s": 300,
        "min_mem_available_mb": 700,
    },
    "capture": {
        "backend": "gstreamer",  # "gstreamer" or "mock"
        "device": "/dev/video0",
        "width": 1280,
        "height": 720,
        "fps": 2,
        "diff_threshold": 6.0,  # mean abs diff (0..255) on the 64x36 thumbnail
        "cell_threshold": 0.04,  # ratio of changed cells
        "stable_frames": 2,
        "keep_frames": 200,  # screenshots kept on NVMe
    },
    "hid": {
        "backend": "gadget",  # "gadget" or "mock"
        "keyboard": "/dev/hidg0",
        "mouse": "/dev/hidg1",
        "type_delay_ms": 12,
        "step_delay_ms": 350,
    },
    "voice": {
        "backend": "whisper",  # "whisper" or "mock"
        "whisper_url": "http://127.0.0.1:8090",
        "language": "en",
        "partial_interval_s": 0.9,
        "max_seconds": 30,
        "source": "pc",  # "pc" = Windows app streams mic; "local" = USB mic on device
        "local_device": "default",
    },
    "update": {
        "repo": "kstrlai/agent",
        "tag_prefix": "device-v",
        "check_interval_h": 6,
        "public_key": "/etc/violoop/update-pubkey.pem",
        "releases_dir": "/opt/violoop/releases",
        "current_link": "/opt/violoop/current",
        "apply_unit": "violoop-update-apply@{version}.service",
        "auto_download": True,
    },
}


def _merge(base: dict, over: dict) -> dict:
    out = copy.deepcopy(base)
    for k, v in over.items():
        if isinstance(v, dict) and isinstance(out.get(k), dict):
            out[k] = _merge(out[k], v)
        else:
            out[k] = v
    return out


@dataclass
class Config:
    raw: dict[str, Any] = field(default_factory=lambda: copy.deepcopy(DEFAULTS))
    mock: bool = False

    def __getitem__(self, section: str) -> dict[str, Any]:
        return self.raw[section]

    @property
    def data_dir(self) -> Path:
        return Path(self.raw["paths"]["data_dir"])


def load_config(path: str | None = None) -> Config:
    raw = copy.deepcopy(DEFAULTS)
    path = path or os.environ.get("VIOLOOP_CONFIG", "/etc/violoop/violoop.toml")
    p = Path(path)
    if p.is_file():
        with p.open("rb") as f:
            raw = _merge(raw, tomllib.load(f))

    mock = os.environ.get("VIOLOOP_MOCK", "") not in ("", "0", "false")
    if mock:
        raw["model"]["backend"] = os.environ.get("VIOLOOP_MODEL_BACKEND", "mock")
        raw["capture"]["backend"] = "mock"
        raw["hid"]["backend"] = "mock"
        raw["voice"]["backend"] = "mock"
        raw["paths"]["data_dir"] = os.environ.get(
            "VIOLOOP_DATA_DIR", str(Path.home() / ".violoop-dev")
        )
    if "VIOLOOP_DATA_DIR" in os.environ:
        raw["paths"]["data_dir"] = os.environ["VIOLOOP_DATA_DIR"]
    if "VIOLOOP_PORT" in os.environ:
        raw["server"]["port"] = int(os.environ["VIOLOOP_PORT"])
    if not raw["server"]["ui_dir"]:
        raw["server"]["ui_dir"] = str(Path(__file__).resolve().parent.parent / "ui")
    cfg = Config(raw=raw, mock=mock)
    cfg.data_dir.mkdir(parents=True, exist_ok=True)
    return cfg
