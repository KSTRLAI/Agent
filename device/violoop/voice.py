"""Local speech-to-text with whisper.cpp (`whisper-server`, started by violoop-stt.service).

Audio arrives as 16 kHz mono signed 16-bit PCM, normally streamed by the Windows
app over /ws/voice (the device has no mic of its own), or from a USB mic via
arecord when voice.source = "local". While audio streams in, the growing buffer
is re-transcribed every ~0.9 s to produce *partial* text (the orb shows it
curving around itself); on end-of-speech a final pass gives the question.
"""
from __future__ import annotations

import asyncio
import io
import logging
import struct
import uuid
import wave

import httpx

from .events import EventBus

log = logging.getLogger("violoop.voice")
RATE = 16000


def pcm_to_wav(pcm: bytes, rate: int = RATE) -> bytes:
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(rate)
        w.writeframes(pcm)
    return buf.getvalue()


def rms_level(pcm: bytes) -> float:
    """0..1 loudness of the last chunk, drives the waveform in the UIs."""
    n = len(pcm) // 2
    if n == 0:
        return 0.0
    samples = struct.unpack(f"<{n}h", pcm[: n * 2])
    mean_sq = sum(s * s for s in samples[:: max(1, n // 400)]) / max(1, len(samples[:: max(1, n // 400)]))
    return min(1.0, (mean_sq ** 0.5) / 8000)


class SpeechToText:
    def __init__(self, cfg: dict) -> None:
        self.cfg = cfg
        self.mock = cfg["backend"] == "mock"
        self.client = httpx.AsyncClient(timeout=60)

    async def transcribe(self, pcm: bytes) -> str:
        if self.mock:
            secs = len(pcm) / (RATE * 2)
            words = "what is on my screen right now and can you summarize it".split()
            return " ".join(words[: max(1, min(len(words), int(secs * 2.5)))])
        files = {"file": ("audio.wav", pcm_to_wav(pcm), "audio/wav")}
        data = {"response_format": "json", "temperature": "0.0", "language": self.cfg["language"]}
        r = await self.client.post(f"{self.cfg['whisper_url']}/inference", files=files, data=data)
        r.raise_for_status()
        return " ".join(r.json().get("text", "").split())

    async def health(self) -> dict:
        if self.mock:
            return {"ok": True, "status": "mock"}
        try:
            r = await self.client.get(self.cfg["whisper_url"], timeout=3)
            return {"ok": r.status_code < 500}
        except httpx.HTTPError:
            return {"ok": False}


class VoiceSession:
    """One utterance. Feed PCM chunks; partials and the final text go out on the bus."""

    def __init__(self, stt: SpeechToText, bus: EventBus, origin: str, cfg: dict) -> None:
        self.id = uuid.uuid4().hex[:8]
        self.stt, self.bus, self.origin, self.cfg = stt, bus, origin, cfg
        self.pcm = bytearray()
        self._last_partial_len = 0
        self._partial_task: asyncio.Task | None = None
        self.final: str | None = None
        self.max_bytes = int(cfg["max_seconds"]) * RATE * 2
        bus.publish("voice.start", session=self.id, origin=origin)

    async def feed(self, chunk: bytes) -> None:
        if len(self.pcm) >= self.max_bytes:
            return
        self.pcm.extend(chunk[: self.max_bytes - len(self.pcm)])
        self.bus.publish("voice.level", session=self.id, origin=self.origin, level=rms_level(chunk))
        interval_bytes = int(float(self.cfg["partial_interval_s"]) * RATE * 2)
        if len(self.pcm) - self._last_partial_len >= interval_bytes and (
            self._partial_task is None or self._partial_task.done()
        ):
            self._last_partial_len = len(self.pcm)
            self._partial_task = asyncio.create_task(self._partial(bytes(self.pcm)))

    async def _partial(self, pcm: bytes) -> None:
        try:
            text = await self.stt.transcribe(pcm)
            if text and self.final is None:
                self.bus.publish("voice.partial", session=self.id, origin=self.origin, text=text)
        except Exception as e:  # noqa: BLE001
            log.warning("partial transcription failed: %s", e)

    async def finish(self) -> str:
        if self._partial_task and not self._partial_task.done():
            self._partial_task.cancel()
        text = ""
        if len(self.pcm) > RATE * 2 * 0.3:  # ignore < 0.3 s taps
            try:
                text = await self.stt.transcribe(bytes(self.pcm))
            except Exception as e:  # noqa: BLE001
                self.bus.publish("voice.error", session=self.id, origin=self.origin, error=str(e))
        self.final = text
        self.bus.publish("voice.final", session=self.id, origin=self.origin, text=text)
        return text

    def cancel(self) -> None:
        self.final = ""
        self.bus.publish("voice.final", session=self.id, origin=self.origin, text="", cancelled=True)


class LocalMic:
    """Optional USB microphone on the device (voice.source = "local")."""

    def __init__(self, stt: SpeechToText, bus: EventBus, cfg: dict) -> None:
        self.stt, self.bus, self.cfg = stt, bus, cfg
        self._proc: asyncio.subprocess.Process | None = None
        self._task: asyncio.Task | None = None

    @property
    def active(self) -> bool:
        return self._task is not None and not self._task.done()

    async def start(self, origin: str = "orb", silence_s: float = 1.2) -> None:
        if self.active:
            return
        self._proc = await asyncio.create_subprocess_exec(
            "arecord", "-q", "-D", self.cfg["local_device"], "-f", "S16_LE", "-r", str(RATE), "-c", "1", "-t", "raw",
            stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.DEVNULL)
        self._task = asyncio.create_task(self._pump(origin, silence_s))

    async def _pump(self, origin: str, silence_s: float) -> None:
        sess = VoiceSession(self.stt, self.bus, origin, self.cfg)
        quiet = 0.0
        heard = False
        assert self._proc and self._proc.stdout
        chunk_bytes = RATE // 10 * 2  # 100 ms
        while True:
            chunk = await self._proc.stdout.read(chunk_bytes)
            if not chunk:
                break
            await sess.feed(chunk)
            lvl = rms_level(chunk)
            heard |= lvl > 0.05
            quiet = quiet + 0.1 if lvl < 0.03 else 0.0
            if (heard and quiet >= silence_s) or len(sess.pcm) >= sess.max_bytes:
                break
        await self.stop_proc()
        await sess.finish()

    async def stop_proc(self) -> None:
        if self._proc and self._proc.returncode is None:
            self._proc.terminate()
            await self._proc.wait()
