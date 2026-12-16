"""USB HID gadget output: keyboard (/dev/hidg0) and absolute mouse (/dev/hidg1).

The report formats here MUST match the report descriptors written by
os/overlay/usr/local/sbin/violoop-gadget:

  keyboard  8 bytes: [modifiers, reserved, key1..key6]      (standard boot keyboard)
  mouse     6 bytes: [buttons, x_lo, x_hi, y_lo, y_hi, wheel]
            x, y absolute 0..32767 over the whole PC screen, wheel int8
"""
from __future__ import annotations

import struct
import threading
import time
from typing import Iterable

MOD = {"ctrl": 0x01, "shift": 0x02, "alt": 0x04, "win": 0x08, "gui": 0x08, "cmd": 0x08,
       "meta": 0x08, "super": 0x08, "rctrl": 0x10, "rshift": 0x20, "ralt": 0x40, "altgr": 0x40}

KEYS: dict[str, int] = {chr(ord("a") + i): 0x04 + i for i in range(26)}
KEYS.update({str(i): 0x1E + i - 1 for i in range(1, 10)})
KEYS.update({
    "0": 0x27, "enter": 0x28, "return": 0x28, "esc": 0x29, "escape": 0x29,
    "backspace": 0x2A, "tab": 0x2B, "space": 0x2C, "-": 0x2D, "=": 0x2E, "[": 0x2F,
    "]": 0x30, "\\": 0x31, ";": 0x33, "'": 0x34, "`": 0x35, ",": 0x36, ".": 0x37,
    "/": 0x38, "capslock": 0x39, "printscreen": 0x46, "scrolllock": 0x47, "pause": 0x48,
    "insert": 0x49, "home": 0x4A, "pageup": 0x4B, "delete": 0x4C, "del": 0x4C, "end": 0x4D,
    "pagedown": 0x4E, "right": 0x4F, "left": 0x50, "down": 0x51, "up": 0x52,
    "menu": 0x65,
})
KEYS.update({f"f{i}": 0x3A + i - 1 for i in range(1, 13)})

SHIFTED = {
    "!": "1", "@": "2", "#": "3", "$": "4", "%": "5", "^": "6", "&": "7", "*": "8",
    "(": "9", ")": "0", "_": "-", "+": "=", "{": "[", "}": "]", "|": "\\", ":": ";",
    '"': "'", "~": "`", "<": ",", ">": ".", "?": "/",
}

BTN = {"left": 0x01, "right": 0x02, "middle": 0x04}
ABS_MAX = 32767


def char_to_report(ch: str) -> tuple[int, int] | None:
    """Map one character to (modifier, usage) for a US layout. None if not typeable."""
    if ch == "\n":
        return 0, KEYS["enter"]
    if ch == "\t":
        return 0, KEYS["tab"]
    if ch == " ":
        return 0, KEYS["space"]
    if "a" <= ch <= "z" or ch in KEYS:
        return 0, KEYS[ch]
    if "A" <= ch <= "Z":
        return MOD["shift"], KEYS[ch.lower()]
    if ch in SHIFTED:
        return MOD["shift"], KEYS[SHIFTED[ch]]
    return None


def parse_combo(combo: str) -> tuple[int, list[int]]:
    """'ctrl+shift+esc' -> (mods, [usages]). Raises ValueError for unknown keys."""
    mods, keys = 0, []
    for part in combo.lower().replace(" ", "").split("+"):
        if not part:
            continue
        if part in MOD:
            mods |= MOD[part]
        elif part in KEYS:
            keys.append(KEYS[part])
        else:
            raise ValueError(f"unknown key '{part}'")
    if len(keys) > 6:
        raise ValueError("at most 6 non-modifier keys")
    return mods, keys


def keyboard_report(mods: int, keys: Iterable[int] = ()) -> bytes:
    k = list(keys)[:6]
    return bytes([mods & 0xFF, 0] + k + [0] * (6 - len(k)))


def mouse_report(buttons: int, x: int, y: int, wheel: int = 0) -> bytes:
    x = max(0, min(ABS_MAX, int(x)))
    y = max(0, min(ABS_MAX, int(y)))
    wheel = max(-127, min(127, int(wheel)))
    return struct.pack("<BHHb", buttons & 0x07, x, y, wheel)


class HidOutput:
    """Thread-safe writer. backend='mock' records reports in `self.log` instead."""

    def __init__(self, cfg: dict) -> None:
        self.cfg = cfg
        self.mock = cfg["backend"] == "mock"
        self.log: list[tuple[str, bytes]] = []
        self._lock = threading.Lock()
        self._x = self._y = ABS_MAX // 2
        self._buttons = 0
        self.type_delay = cfg["type_delay_ms"] / 1000

    # ---- raw -------------------------------------------------------------
    def _write(self, which: str, report: bytes) -> None:
        if self.mock:
            self.log.append((which, report))
            return
        path = self.cfg["keyboard"] if which == "kbd" else self.cfg["mouse"]
        # Open per write: survives the host re-enumerating the gadget (PC reboot, cable).
        with open(path, "wb", buffering=0) as f:
            f.write(report)

    def available(self) -> bool:
        if self.mock:
            return True
        try:
            with open(self.cfg["keyboard"], "wb", buffering=0), open(self.cfg["mouse"], "wb", buffering=0):
                return True
        except OSError:
            return False

    # ---- keyboard --------------------------------------------------------
    def key_combo(self, combo: str, hold_s: float = 0.03) -> None:
        mods, keys = parse_combo(combo)
        with self._lock:
            self._write("kbd", keyboard_report(mods, keys))
            time.sleep(hold_s)
            self._write("kbd", keyboard_report(0))

    def type_text(self, text: str) -> list[str]:
        """Types text; returns the characters that could not be typed (non-US-ASCII)."""
        skipped: list[str] = []
        with self._lock:
            for ch in text:
                r = char_to_report(ch)
                if r is None:
                    skipped.append(ch)
                    continue
                mods, usage = r
                # press + release per character, so repeated letters ("ll") register twice
                self._write("kbd", keyboard_report(mods, [usage]))
                self._write("kbd", keyboard_report(0))
                if self.type_delay:
                    time.sleep(self.type_delay)
        return skipped

    # ---- mouse -----------------------------------------------------------
    def move_norm(self, nx: float, ny: float) -> None:
        """Move to a normalized screen position (0..1, 0..1)."""
        with self._lock:
            self._x, self._y = int(nx * ABS_MAX), int(ny * ABS_MAX)
            self._write("mouse", mouse_report(self._buttons, self._x, self._y))

    def click(self, button: str = "left", count: int = 1) -> None:
        b = BTN[button]
        with self._lock:
            for _ in range(count):
                self._write("mouse", mouse_report(b, self._x, self._y))
                time.sleep(0.04)
                self._write("mouse", mouse_report(0, self._x, self._y))
                time.sleep(0.06)

    def drag_norm(self, x1: float, y1: float, x2: float, y2: float, steps: int = 12) -> None:
        self.move_norm(x1, y1)
        with self._lock:
            self._write("mouse", mouse_report(BTN["left"], self._x, self._y))
            for i in range(1, steps + 1):
                t = i / steps
                self._x = int((x1 + (x2 - x1) * t) * ABS_MAX)
                self._y = int((y1 + (y2 - y1) * t) * ABS_MAX)
                self._write("mouse", mouse_report(BTN["left"], self._x, self._y))
                time.sleep(0.015)
            self._write("mouse", mouse_report(0, self._x, self._y))

    def scroll(self, clicks: int) -> None:
        """Positive = up (wheel away from user)."""
        with self._lock:
            step = 1 if clicks > 0 else -1
            for _ in range(abs(int(clicks))):
                self._write("mouse", mouse_report(0, self._x, self._y, step))
                self._write("mouse", mouse_report(0, self._x, self._y, 0))
                time.sleep(0.02)

    def release_all(self) -> None:
        """Safety: called on STOP so no key or button stays pressed."""
        with self._lock:
            try:
                self._write("kbd", keyboard_report(0))
                self._write("mouse", mouse_report(0, self._x, self._y))
            except OSError:
                pass
