"""violoopd HTTP / WebSocket API (port 8765), used by the AMOLED UI and the Windows notch.

Access: requests from 127.0.0.1 (device UI) and the USB link subnet 10.55.0.0/24
(the PC the device is cabled to) are trusted. Anything else (e.g. if you add
Ethernet/Wi-Fi) needs `Authorization: Bearer <token>` from /var/lib/violoop/api-token.
"""
from __future__ import annotations

import asyncio
import ipaddress
import json
import logging
import secrets
import time
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any

from fastapi import FastAPI, HTTPException, Request, WebSocket, WebSocketDisconnect
from fastapi.responses import JSONResponse, RedirectResponse, Response, StreamingResponse
from fastapi.staticfiles import StaticFiles
from pydantic import BaseModel, Field

from . import __version__
from .actions import Plan, PlanError, PlanExecutor, parse_plan, strip_plan_json, validate_step
from .capture import ScreenCapture
from .config import Config
from .context import ContextManager, HistoryStore
from .events import EventBus
from .hid import HidOutput
from .llm import make_backend
from .updater import Updater
from .voice import LocalMic, SpeechToText, VoiceSession

log = logging.getLogger("violoop.api")
TRUSTED_NETS = [ipaddress.ip_network(n) for n in ("127.0.0.0/8", "::1/128", "10.55.0.0/24")]

SUGGESTIONS = [
    {"title": "Explain this screen", "prompt": "What am I looking at? Summarize the important parts of my screen.", "mode": "chat", "icon": "eye"},
    {"title": "Find the error", "prompt": "Is there an error or warning on my screen? Explain it and how to fix it.", "mode": "chat", "icon": "alert"},
    {"title": "Draft a reply", "prompt": "Draft a short, friendly reply to the message on my screen.", "mode": "chat", "icon": "pen"},
    {"title": "Tidy my desktop", "prompt": "Minimize all windows except the one in front.", "mode": "act", "icon": "grid"},
    {"title": "Open Notepad", "prompt": "Open Notepad.", "mode": "act", "icon": "spark"},
]


class ChatIn(BaseModel):
    text: str = Field(min_length=1, max_length=8000)
    conversation_id: str | None = None
    mode: str = Field(default="chat", pattern="^(chat|act)$")
    include_screen: bool = True
    origin: str = "api"


class PlanIn(BaseModel):
    title: str = "Manual plan"
    steps: list[dict[str, Any]]


class ApproveIn(BaseModel):
    plan_id: str


class ListenIn(BaseModel):
    origin: str = "orb"


class Services:
    """Everything the API needs; created once per process (or per test)."""

    def __init__(self, cfg: Config) -> None:
        self.cfg = cfg
        self.bus = EventBus()
        self.started = time.time()
        d = cfg.data_dir
        self.token_file = d / "api-token"
        if not self.token_file.exists():
            self.token_file.write_text(secrets.token_urlsafe(24))
            self.token_file.chmod(0o600)
        self.token = self.token_file.read_text().strip()
        self.store = HistoryStore(d / "history.db")
        self.backend = make_backend(cfg["model"], d / "kv")
        self.ctx = ContextManager(cfg["context"], cfg["model"], self.store, self.backend, d)
        self.capture = ScreenCapture(cfg["capture"], d, self.bus)
        self.hid = HidOutput(cfg["hid"])
        self.executor = PlanExecutor(self.hid, self.bus, cfg["hid"]["step_delay_ms"])
        self.stt = SpeechToText(cfg["voice"])
        self.local_mic = LocalMic(self.stt, self.bus, cfg["voice"])
        self.updater = Updater(cfg["update"], d, self.bus)
        self.notch_clients = 0
        self.tasks: list[asyncio.Task] = []

    async def status(self) -> dict:
        h = await self.backend.health()
        return {
            "version": __version__,
            "uptime_s": int(time.time() - self.started),
            "model": {"backend": self.backend.name, **h},
            "stt": await self.stt.health(),
            "screen": {"signal": self.capture.signal, "changes": self.capture.change_count,
                       "last_frame_age_s": round(time.time() - self.capture.latest()[1], 1) if self.capture.latest()[0] is not None else None},
            "hid": {"available": self.hid.available(), "mock": self.hid.mock},
            "pc_app_connected": self.notch_clients > 0,
            "busy": self.ctx.lock.locked(),
            "plan": self.executor.plan.to_dict() if self.executor.plan else None,
            "voice_source": self.cfg["voice"]["source"],
            "update": self.updater.state,
            "mock": self.cfg.mock,
        }


def _trusted(host: str | None) -> bool:
    if not host:
        return False
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        return host == "testclient"
    return any(ip in n for n in TRUSTED_NETS)


def create_app(cfg: Config) -> FastAPI:
    svc = Services(cfg)

    async def _maintenance_loop() -> None:
        while True:
            await asyncio.sleep(15)
            try:
                await svc.ctx.maintenance()
            except Exception as e:  # noqa: BLE001
                log.warning("maintenance: %s", e)

    @asynccontextmanager
    async def lifespan(app: FastAPI):
        svc.bus.bind_loop(asyncio.get_running_loop())
        svc.capture.start()
        svc.tasks.append(asyncio.create_task(_maintenance_loop()))
        if not cfg.mock:
            svc.tasks.append(asyncio.create_task(svc.updater.loop()))
        from .watchdog import watchdog_loop
        svc.tasks.append(asyncio.create_task(watchdog_loop(svc)))
        yield
        for t in svc.tasks:
            t.cancel()
        svc.capture.stop()
        if svc.ctx.active and svc.ctx.active_dirty:
            await svc.ctx.offload_active("shutdown")
        await svc.backend.close()

    app = FastAPI(title="violoopd", version=__version__, lifespan=lifespan)
    app.state.svc = svc

    @app.middleware("http")
    async def auth(request: Request, call_next):
        if request.url.path.startswith("/api/") and request.url.path != "/api/health":
            if not _trusted(request.client.host if request.client else None):
                if request.headers.get("authorization", "") != f"Bearer {svc.token}":
                    return JSONResponse({"detail": "unauthorized"}, status_code=401)
        return await call_next(request)

    def ws_allowed(ws: WebSocket) -> bool:
        return _trusted(ws.client.host if ws.client else None) or ws.query_params.get("token") == svc.token

    # ---------------------------------------------------------------- basics
    @app.get("/")
    async def root():
        return RedirectResponse("/ui/")

    @app.get("/api/health")
    async def health():
        return {"ok": True, "version": __version__}

    @app.get("/api/status")
    async def status():
        return await svc.status()

    @app.get("/api/suggestions")
    async def suggestions():
        return SUGGESTIONS

    @app.get("/api/screen.jpg")
    async def screen(max_side: int = 1280):
        data = svc.capture.latest_jpeg(max_side=min(max_side, 1920))
        if data is None:
            raise HTTPException(503, "no HDMI signal")
        return Response(data, media_type="image/jpeg", headers={"Cache-Control": "no-store"})

    # --------------------------------------------------------- conversations
    @app.get("/api/conversations")
    async def conversations():
        return svc.store.list_conversations()

    @app.post("/api/conversations")
    async def new_conversation():
        cid = svc.store.create_conversation()
        return svc.store.conversation(cid)

    @app.get("/api/conversations/{cid}/messages")
    async def messages(cid: str):
        if not svc.store.conversation(cid):
            raise HTTPException(404)
        return [{"id": m["id"], "role": m["role"], "content": strip_plan_json(m["content"]) if m["role"] == "assistant" else m["content"],
                 "created": m["created"], "has_image": bool(m["image_path"]), "in_window": bool(m["in_window"])}
                for m in svc.store.messages(cid)]

    @app.delete("/api/conversations/{cid}")
    async def delete_conversation(cid: str):
        if svc.ctx.active == cid:
            await svc.backend.drop_state()
            svc.ctx.active = None
        svc.ctx._ram.pop(cid, None)
        (svc.ctx.kv_dir / f"{cid}.bin").unlink(missing_ok=True)
        svc.store.delete_conversation(cid)
        return {"ok": True}

    @app.get("/api/history/search")
    async def search(q: str, limit: int = 10):
        return svc.store.search(q, limit=min(limit, 50))

    @app.get("/api/context/stats")
    async def context_stats():
        return svc.ctx.stats()

    @app.post("/api/context/offload")
    async def context_offload():
        async with svc.ctx.lock:
            ok = await svc.ctx.offload_active("manual")
        return {"ok": ok, **svc.ctx.stats()}

    # ------------------------------------------------------------------ chat
    @app.post("/api/chat")
    async def chat(body: ChatIn):
        cid = body.conversation_id
        if not cid or not svc.store.conversation(cid):
            cid = svc.store.create_conversation(title=" ".join(body.text.split())[:40] or "New chat", conv_id=cid)
        act = body.mode == "act"

        async def gen():
            def sse(obj: dict) -> str:
                return f"data: {json.dumps(obj)}\n\n"

            if svc.ctx.lock.locked():
                yield sse({"type": "status", "text": "Waiting for the model…"})
            async with svc.ctx.lock:
                full = ""
                try:
                    await svc.ctx.activate(cid)
                    image = image_path = None
                    if body.include_screen and svc.backend.supports_images and svc.capture.signal:
                        image = svc.capture.latest_jpeg(max_side=896)
                        if image:
                            p = svc.capture.frames_dir / f"{int(time.time() * 1000)}-chat.jpg"
                            p.write_bytes(image)
                            image_path = str(p)
                    msgs, hits = svc.ctx.build(cid, body.text, image, act)
                    user_id = svc.ctx.record(cid, "user", body.text, image_path)
                    svc.bus.publish("chat.user", conversation_id=cid, text=body.text, origin=body.origin, id=user_id)
                    yield sse({"type": "meta", "conversation_id": cid, "with_screen": image is not None,
                               "recalled": [{"title": h["title"], "snippet": h["content"][:160]} for h in hits]})
                    async for delta in svc.backend.stream_chat(msgs, int(cfg["model"]["max_new_tokens"]),
                                                               float(cfg["model"]["temperature"])):
                        full += delta
                        svc.bus.publish("chat.delta", conversation_id=cid, text=delta)
                        yield sse({"type": "token", "text": delta})
                    plan_dict = None
                    plan_error = None
                    if act:
                        try:
                            plan = parse_plan(full)
                            if plan:
                                plan.conversation_id = cid
                                plan_dict = svc.executor.propose(plan).to_dict()
                        except PlanError as e:
                            plan_error = str(e)
                    mid = svc.ctx.record(cid, "assistant", full.strip())
                    svc.ctx.active_dirty = True
                    svc.ctx.last_activity = time.time()
                    shown = strip_plan_json(full) if act else full.strip()
                    svc.bus.publish("chat.done", conversation_id=cid, text=shown, origin=body.origin, id=mid,
                                    plan=plan_dict)
                    yield sse({"type": "done", "conversation_id": cid, "message_id": mid, "text": shown,
                               "plan": plan_dict, "plan_error": plan_error})
                except Exception as e:  # noqa: BLE001 - report model errors to the UI
                    log.exception("chat failed")
                    if full:
                        svc.ctx.record(cid, "assistant", full.strip() + " [interrupted]")
                    svc.bus.publish("chat.error", conversation_id=cid, error=str(e))
                    yield sse({"type": "error", "error": str(e)})

        return StreamingResponse(gen(), media_type="text/event-stream",
                                 headers={"Cache-Control": "no-cache", "X-Accel-Buffering": "no"})

    # ----------------------------------------------------------------- plans
    @app.get("/api/plan")
    async def get_plan():
        p = svc.executor.plan
        return p.to_dict() if p else None

    @app.post("/api/plan")
    async def create_plan(body: PlanIn):
        try:
            plan = Plan(title=body.title, steps=[validate_step(s) for s in body.steps])
            return svc.executor.propose(plan).to_dict()
        except (PlanError, ValueError) as e:
            raise HTTPException(400, str(e)) from e

    @app.post("/api/plan/approve")
    async def approve(body: ApproveIn):
        try:
            return svc.executor.approve(body.plan_id).to_dict()
        except PlanError as e:
            raise HTTPException(409, str(e)) from e

    @app.post("/api/plan/stop")
    async def stop():
        p = await asyncio.to_thread(svc.executor.stop)
        return p.to_dict() if p else None

    # ----------------------------------------------------------------- voice
    @app.post("/api/voice/listen")
    async def voice_listen(body: ListenIn):
        if cfg["voice"]["source"] == "local":
            await svc.local_mic.start(body.origin)
            return {"source": "local", "listening": True}
        svc.bus.publish("voice.listen_request", origin=body.origin)
        return {"source": "pc", "pc_connected": svc.notch_clients > 0, "listening": svc.notch_clients > 0}

    @app.post("/api/voice/stop")
    async def voice_stop(body: ListenIn):
        svc.bus.publish("voice.stop_request", origin=body.origin)
        await svc.local_mic.stop_proc()
        return {"ok": True}

    @app.websocket("/ws/voice")
    async def ws_voice(ws: WebSocket):
        """Binary frames: 16 kHz mono s16le PCM. Text frames: {"type":"end"} | {"type":"cancel"}."""
        if not ws_allowed(ws):
            await ws.close(code=4401)
            return
        await ws.accept()
        sess = VoiceSession(svc.stt, svc.bus, ws.query_params.get("origin", "notch"), cfg["voice"])
        try:
            while True:
                msg = await ws.receive()
                if msg["type"] == "websocket.disconnect":
                    sess.cancel()
                    return
                if msg.get("bytes"):
                    await sess.feed(msg["bytes"])
                elif msg.get("text"):
                    cmd = json.loads(msg["text"]).get("type")
                    if cmd == "end":
                        text = await sess.finish()
                        await ws.send_json({"type": "final", "text": text})
                        await ws.close()
                        return
                    if cmd == "cancel":
                        sess.cancel()
                        await ws.close()
                        return
        except WebSocketDisconnect:
            if sess.final is None:
                sess.cancel()

    # ---------------------------------------------------------------- events
    @app.websocket("/ws/events")
    async def ws_events(ws: WebSocket):
        if not ws_allowed(ws):
            await ws.close(code=4401)
            return
        await ws.accept()
        is_notch = ws.query_params.get("client") == "notch"
        if is_notch:
            svc.notch_clients += 1
            svc.bus.publish("pc.connected", connected=True)
        q = svc.bus.subscribe()
        try:
            await ws.send_json({"type": "hello", "status": await svc.status()})
            while True:
                evt = await q.get()
                await ws.send_json(evt)
        except (WebSocketDisconnect, RuntimeError):
            pass
        finally:
            svc.bus.unsubscribe(q)
            if is_notch:
                svc.notch_clients -= 1
                svc.bus.publish("pc.connected", connected=svc.notch_clients > 0)

    # --------------------------------------------------------------- updates
    @app.get("/api/update/status")
    async def update_status():
        return svc.updater.state

    @app.post("/api/update/check")
    async def update_check():
        rel = await svc.updater.check()
        return {"available": rel["version"] if rel else None, **svc.updater.state}

    @app.post("/api/update/install")
    async def update_install():
        rel = await svc.updater.check()
        if not rel:
            return svc.updater.state
        try:
            await svc.updater.download_and_stage(rel)
            svc.updater.apply(rel["version"])
        except Exception as e:  # noqa: BLE001
            svc.updater._set(state="error", error=str(e))
            raise HTTPException(500, str(e)) from e
        return svc.updater.state

    ui_dir = Path(cfg["server"]["ui_dir"])
    if ui_dir.is_dir():
        app.mount("/ui", StaticFiles(directory=ui_dir, html=True), name="ui")
    return app
