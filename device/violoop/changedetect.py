"""Cheap 'did the screen meaningfully change?' detector.

Frames are reduced to a 64x36 grayscale thumbnail. A change is *meaningful* when
the mean absolute difference or the share of changed cells crosses a threshold
against the last *reported* frame, and the new picture has been stable for
`stable_frames` frames (so we report the page after it finishes loading, not
every frame of an animation or a blinking caret).
"""
from __future__ import annotations

from dataclasses import dataclass

import numpy as np

THUMB_W, THUMB_H = 64, 36


def thumbnail(rgb: np.ndarray) -> np.ndarray:
    """RGB uint8 HxWx3 -> float32 36x64 grayscale via block averaging (no OpenCV needed)."""
    h, w = rgb.shape[:2]
    gray = rgb[..., 0] * 0.299 + rgb[..., 1] * 0.587 + rgb[..., 2] * 0.114
    ys = (np.arange(THUMB_H + 1) * h) // THUMB_H
    xs = (np.arange(THUMB_W + 1) * w) // THUMB_W
    # Sum over blocks using cumulative sums: O(pixels), fast enough at 2 fps on an A55.
    c = np.cumsum(np.cumsum(gray, axis=0), axis=1)
    c = np.pad(c, ((1, 0), (1, 0)))
    s = c[ys[1:]][:, xs[1:]] - c[ys[:-1]][:, xs[1:]] - c[ys[1:]][:, xs[:-1]] + c[ys[:-1]][:, xs[:-1]]
    area = np.outer(np.diff(ys), np.diff(xs))
    return (s / area).astype(np.float32)


def diff_score(a: np.ndarray, b: np.ndarray, cell_delta: float = 18.0) -> tuple[float, float]:
    """Returns (mean_abs_diff, changed_cell_ratio)."""
    d = np.abs(a - b)
    return float(d.mean()), float((d > cell_delta).mean())


@dataclass
class ChangeDetector:
    diff_threshold: float = 6.0
    cell_threshold: float = 0.04
    stable_frames: int = 2
    stable_delta: float = 2.0

    def __post_init__(self) -> None:
        self._reported: np.ndarray | None = None
        self._prev: np.ndarray | None = None
        self._stable = 0
        self._pending = False

    def feed(self, rgb: np.ndarray) -> bool:
        """Feed a frame; returns True exactly once per meaningful change."""
        t = thumbnail(rgb)
        return self.feed_thumb(t)

    def feed_thumb(self, t: np.ndarray) -> bool:
        if self._reported is None:
            self._reported = self._prev = t
            return True  # first frame is always 'new'
        mad, cells = diff_score(t, self._reported)
        if mad >= self.diff_threshold or cells >= self.cell_threshold:
            self._pending = True
        prev_mad, _ = diff_score(t, self._prev) if self._prev is not None else (0.0, 0.0)
        self._stable = self._stable + 1 if prev_mad < self.stable_delta else 0
        self._prev = t
        if self._pending and self._stable >= self.stable_frames:
            self._pending = False
            self._reported = t
            return True
        return False
