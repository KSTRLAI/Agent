"""PC screen capture from the RK3588 HDMI-RX input.

The rk_hdmirx driver exposes a *multiplanar* V4L2 device, which OpenCV and the
ffmpeg v4l2 demuxer handle poorly, so we read raw RGB frames from a GStreamer
pipeline (v4l2src supports MPLANE). The pipeline stretches the picture to a fixed
size (add-borders=false), so a normalized coordinate in the frame is the same
normalized coordinate on the PC screen, which is what the absolute HID mouse uses.

No signal / resolution change => gst exits; we report `screen.signal` and retry.
"""
from __future__ import annotations

import io
import subprocess
import threading
import time
from collections import deque
from pathlib import Path

import numpy as np
from PIL import Image, ImageDraw

from .changedetect import ChangeDetector
from .events import EventBus


class ScreenCapture:
    def __init__(self, cfg: dict, data_dir: Path, bus: EventBus) -> None:
        self.cfg = cfg
        self.bus = bus
        self.w, self.h = int(cfg["width"]), int(cfg["height"])
        self.frames_dir = data_dir / "frames"
        self.frames_dir.mkdir(parents=True, exist_ok=True)
        self.detector = ChangeDetector(
            diff_threshold=cfg["diff_threshold"],
            cell_threshold=cfg["cell_threshold"],
            stable_frames=cfg["stable_frames"],
        )
        self._lock = threading.Lock()
        self._latest: np.ndarray | None = None
        self._latest_ts = 0.0
        self.change_count = 0
        self.signal = False
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None
        self._proc: subprocess.Popen | None = None
        self._saved: deque[Path] = deque(sorted(self.frames_dir.glob("*.jpg")))

    # ---- lifecycle -------------------------------------------------------
    def start(self) -> None:
        target = self._run_mock if self.cfg["backend"] == "mock" else self._run_gst
        self._thread = threading.Thread(target=target, name="capture", daemon=True)
        self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        if self._proc and self._proc.poll() is None:
            self._proc.terminate()

    # ---- frame access ----------------------------------------------------
    def latest(self) -> tuple[np.ndarray | None, float]:
        with self._lock:
            return self._latest, self._latest_ts

    def latest_jpeg(self, max_side: int | None = None, quality: int = 85) -> bytes | None:
        frame, _ = self.latest()
        if frame is None:
            return None
        img = Image.fromarray(frame)
        if max_side and max(img.size) > max_side:
            img.thumbnail((max_side, max_side))
        buf = io.BytesIO()
        img.save(buf, "JPEG", quality=quality)
        return buf.getvalue()

    def snapshot_to_disk(self, max_side: int = 1280) -> Path | None:
        """Persist the current frame on NVMe (used for chat history); prunes old ones."""
        data = self.latest_jpeg(max_side)
        if data is None:
            return None
        p = self.frames_dir / f"{int(time.time() * 1000)}.jpg"
        p.write_bytes(data)
        self._saved.append(p)
        while len(self._saved) > int(self.cfg["keep_frames"]):
            old = self._saved.popleft()
            old.unlink(missing_ok=True)
        return p

    # ---- internals -------------------------------------------------------
    def _set_signal(self, ok: bool) -> None:
        if ok != self.signal:
            self.signal = ok
            self.bus.publish_threadsafe("screen.signal", ok=ok)

    def _ingest(self, frame: np.ndarray) -> None:
        with self._lock:
            self._latest, self._latest_ts = frame, time.time()
        if self.detector.feed(frame):
            self.change_count += 1
            self.bus.publish_threadsafe("screen.changed", count=self.change_count)

    def _pipeline(self) -> list[str]:
        fps = int(self.cfg["fps"])
        return [
            "gst-launch-1.0", "-q",
            "v4l2src", f"device={self.cfg['device']}", "io-mode=mmap", "!",
            "videorate", "drop-only=true", "!", f"video/x-raw,framerate={fps}/1", "!",
            "videoconvert", "!",
            "videoscale", "add-borders=false", "!",
            f"video/x-raw,format=RGB,width={self.w},height={self.h}", "!",
            "fdsink", "fd=1", "sync=false",
        ]

    def _run_gst(self) -> None:
        frame_bytes = self.w * self.h * 3
        backoff = 1.0
        while not self._stop.is_set():
            try:
                self._proc = subprocess.Popen(
                    self._pipeline(), stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                    bufsize=frame_bytes,
                )
            except FileNotFoundError:
                self._set_signal(False)
                time.sleep(10)
                continue
            assert self._proc.stdout
            got_any = False
            while not self._stop.is_set():
                buf = self._proc.stdout.read(frame_bytes)
                if len(buf) < frame_bytes:
                    break
                got_any = True
                backoff = 1.0
                self._set_signal(True)
                self._ingest(np.frombuffer(buf, np.uint8).reshape(self.h, self.w, 3))
            if self._proc.poll() is None:
                self._proc.terminate()
            self._set_signal(False)
            if not got_any:
                backoff = min(backoff * 2, 15.0)
            self._stop.wait(backoff)

    def _run_mock(self) -> None:
        """Synthetic 'desktop' that changes every ~6 s, for development and tests."""
        self._set_signal(True)
        scene = 0
        last = 0.0
        while not self._stop.is_set():
            if time.time() - last > 6:
                scene += 1
                last = time.time()
            img = Image.new("RGB", (self.w, self.h), (24, 28, 36))
            d = ImageDraw.Draw(img)
            d.rectangle([0, self.h - 48, self.w, self.h], fill=(16, 18, 22))  # taskbar
            d.rectangle([80, 60, self.w - 80, self.h - 100], fill=(240, 240, 240))
            d.rectangle([80, 60, self.w - 80, 100], fill=(30, 110, 200))
            d.text((100, 72), f"Mock Window #{scene}", fill=(255, 255, 255))
            for i in range(6):
                d.text((110, 130 + i * 40), f"Line {i + 1} of document {scene}", fill=(20, 20, 20))
            d.rectangle([self.w - 260, self.h - 170, self.w - 110, self.h - 125], fill=(30, 110, 200))
            d.text((self.w - 230, self.h - 155), "Submit", fill=(255, 255, 255))
            self._ingest(np.asarray(img))
            self._stop.wait(1.0 / max(1, int(self.cfg["fps"])))
