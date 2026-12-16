"""Hardware diagnostics used by docs/TEST-PLAN.md. Run on the device:

  sudo -u violoop /opt/violoop/current/venv/bin/python -m violoop.diag <command>

  capture [out.jpg]      grab one HDMI-RX frame, report size and change detection
  hid-type "text"        type text on the PC through the USB keyboard
  hid-key ctrl+esc       press a key combination
  hid-move X Y           move the PC mouse to X,Y on a 0..1000 grid
  hid-box                trace a rectangle with the mouse (checks absolute mapping)
  llm "question"         one round-trip to the model (no screenshot)
  stt file.wav           transcribe a 16 kHz mono wav with whisper-server
"""
from __future__ import annotations

import asyncio
import sys
import time
from pathlib import Path

from .config import load_config


def main() -> None:
    if len(sys.argv) < 2:
        print(__doc__)
        raise SystemExit(2)
    cmd, args = sys.argv[1], sys.argv[2:]
    cfg = load_config()

    if cmd == "capture":
        from .capture import ScreenCapture
        from .events import EventBus

        cap = ScreenCapture(cfg["capture"], cfg.data_dir, EventBus())
        cap.start()
        t0 = time.time()
        while cap.latest()[0] is None and time.time() - t0 < 15:
            time.sleep(0.2)
        frame, _ = cap.latest()
        cap.stop()
        if frame is None:
            print("FAIL: no frame within 15 s (HDMI cable? `v4l2-ctl -d /dev/video0 --query-dv-timings`)")
            raise SystemExit(1)
        out = Path(args[0] if args else "/tmp/violoop-capture.jpg")
        out.write_bytes(cap.latest_jpeg() or b"")
        print(f"OK: frame {frame.shape[1]}x{frame.shape[0]}, saved {out}, changes={cap.change_count}")
        return

    from .hid import HidOutput

    hid = HidOutput(cfg["hid"])
    if cmd == "hid-type":
        skipped = hid.type_text(" ".join(args) or "Hello from Violoop")
        print("OK" + (f" (skipped {skipped})" if skipped else ""))
    elif cmd == "hid-key":
        hid.key_combo(args[0])
        print("OK")
    elif cmd == "hid-move":
        hid.move_norm(float(args[0]) / 1000, float(args[1]) / 1000)
        print("OK")
    elif cmd == "hid-box":
        for x, y in [(100, 100), (900, 100), (900, 900), (100, 900), (100, 100), (500, 500)]:
            hid.move_norm(x / 1000, y / 1000)
            time.sleep(0.6)
        print("OK: pointer should have visited the four corners (10% inset) and ended in the centre")
    elif cmd == "llm":
        from .llm import make_backend

        async def run() -> None:
            b = make_backend(cfg["model"], cfg.data_dir / "kv")
            t0 = time.time()
            first = None
            n = 0
            async for d in b.stream_chat([{"role": "user", "content": " ".join(args) or "Say hello in five words."}], 64, 0.2):
                first = first or time.time()
                n += 1
                print(d, end="", flush=True)
            dt = time.time() - (first or t0)
            print(f"\nOK: first token {((first or t0) - t0):.2f}s, ~{n / max(dt, 1e-3):.1f} chunks/s")
            await b.close()

        asyncio.run(run())
    elif cmd == "stt":
        from .voice import SpeechToText

        import wave

        with wave.open(args[0]) as w:
            pcm = w.readframes(w.getnframes())
        print(asyncio.run(SpeechToText(cfg["voice"]).transcribe(pcm)))
    else:
        print(__doc__)
        raise SystemExit(2)


if __name__ == "__main__":
    main()
