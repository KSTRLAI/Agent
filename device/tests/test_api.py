import json
import os
import struct
import time

import pytest
from fastapi.testclient import TestClient


@pytest.fixture()
def client(tmp_path, monkeypatch):
    monkeypatch.setenv("VIOLOOP_MOCK", "1")
    monkeypatch.setenv("VIOLOOP_DATA_DIR", str(tmp_path))
    monkeypatch.setenv("VIOLOOP_CONFIG", str(tmp_path / "none.toml"))
    from violoop.api import create_app
    from violoop.config import load_config

    cfg = load_config()
    cfg.raw["hid"]["step_delay_ms"] = 0
    cfg.raw["hid"]["type_delay_ms"] = 0
    app = create_app(cfg)
    with TestClient(app) as c:
        c.svc = app.state.svc
        time.sleep(0.3)  # let the mock capture produce a frame
        yield c


def sse_events(resp):
    return [json.loads(line[5:]) for line in resp.text.splitlines() if line.startswith("data:")]


def test_status_and_screen(client):
    s = client.get("/api/status").json()
    assert s["model"]["backend"] == "mock" and s["screen"]["signal"] is True
    r = client.get("/api/screen.jpg")
    assert r.status_code == 200 and r.content[:2] == b"\xff\xd8"


def test_chat_streams_and_persists(client):
    r = client.post("/api/chat", json={"text": "hello device"})
    ev = sse_events(r)
    assert ev[0]["type"] == "meta" and ev[0]["with_screen"] is True
    assert any(e["type"] == "token" for e in ev)
    done = ev[-1]
    assert done["type"] == "done" and "hello device" in done["text"]
    msgs = client.get(f"/api/conversations/{done['conversation_id']}/messages").json()
    assert [m["role"] for m in msgs] == ["user", "assistant"] and msgs[0]["has_image"]


def test_act_mode_requires_approval_then_runs(client):
    r = client.post("/api/chat", json={"text": "open notepad", "mode": "act"})
    done = sse_events(r)[-1]
    plan = done["plan"]
    assert plan and plan["status"] == "pending" and len(plan["steps"]) == 5
    assert client.svc.hid.log == []  # nothing sent before approval
    assert client.post("/api/plan/approve", json={"plan_id": plan["id"]}).status_code == 200
    client.svc.executor.wait(10)
    p = client.get("/api/plan").json()
    assert p["status"] == "done" and all(s["status"] == "done" for s in p["steps"])
    assert len(client.svc.hid.log) > 10
    assert client.svc.hid.log[-1][1] in (bytes(8), bytes(6)) or client.svc.hid.log[-1][0] == "mouse"


def test_stop_rejects_pending_plan(client):
    p = client.post("/api/plan", json={"steps": [{"action": "key", "keys": "win"}]}).json()
    client.post("/api/plan/stop")
    assert client.get("/api/plan").json()["status"] == "rejected"
    assert client.post("/api/plan/approve", json={"plan_id": p["id"]}).status_code == 409


def test_stop_aborts_running_plan(client):
    p = client.post("/api/plan", json={"steps": [{"action": "wait", "seconds": 5}, {"action": "key", "keys": "enter"}]}).json()
    client.post("/api/plan/approve", json={"plan_id": p["id"]})
    time.sleep(0.2)
    t0 = time.time()
    client.post("/api/plan/stop")
    client.svc.executor.wait(5)
    plan = client.get("/api/plan").json()
    assert time.time() - t0 < 2
    assert plan["status"] == "stopped" and plan["steps"][1]["status"] == "skipped"


def test_voice_ws_partial_and_final(client):
    pcm = struct.pack("<h", 3000) * 16000 * 2  # 2 s of 'speech'
    with client.websocket_connect("/ws/events") as ev, client.websocket_connect("/ws/voice?origin=orb") as ws:
        assert ev.receive_json()["type"] == "hello"
        for i in range(0, len(pcm), 3200):
            ws.send_bytes(pcm[i : i + 3200])
        ws.send_text(json.dumps({"type": "end"}))
        final = ws.receive_json()
        assert final["type"] == "final" and final["text"].startswith("what is on my screen")
        types = set()
        for _ in range(200):
            e = ev.receive_json()
            types.add(e["type"])
            if e["type"] == "voice.final":
                assert e["origin"] == "orb"
                break
        assert {"voice.start", "voice.level", "voice.final"} <= types


def test_context_stats_and_search(client):
    client.post("/api/chat", json={"text": "remember the blue whale project deadline"})
    s = client.get("/api/context/stats").json()
    assert s["ram"]["total"] > 0 and s["nvme"]["messages"] == 2
    assert client.get("/api/history/search", params={"q": "whale deadline"}).json()


def test_untrusted_clients_need_token(client):
    from violoop.api import _trusted

    assert _trusted("10.55.0.2") and _trusted("127.0.0.1") and not _trusted("192.168.1.20")
