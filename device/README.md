# violoopd: device runtime and touchscreen UI

Python 3.11 (Debian 12). FastAPI on port 8765. The UI in `ui/` is static HTML/CSS/JS with no
build step. Chromium shows it full-screen on the AMOLED.

| Module | Responsibility |
|---|---|
| `capture.py`, `changedetect.py` | HDMI-RX frames via GStreamer (`v4l2src`, MPLANE-safe) → 64×36 thumbnail diff with debounce → `screen.changed` |
| `llm/llamacpp.py` | Default backend: `llama-server` (OpenAI API, screenshots as data URLs), KV slot save/restore to NVMe |
| `llm/rkllm.py` | NPU backend: `librkllmrt.so` via ctypes (rknn-llm release-v1.2.3 structs) + RKNN vision encoder; prompt cache on NVMe |
| `context/store.py` | SQLite + FTS5 history on the NVMe: every message, searchable |
| `context/manager.py` | Hot window in RAM within a token budget, eviction to disk with a rolling digest, BM25 recall, KV offload on switch, idle and memory pressure |
| `actions.py` | Plan parsing and validation (0..1000 grid), approval gate, executor with STOP |
| `hid.py` | `/dev/hidg0` boot keyboard + `/dev/hidg1` absolute mouse reports |
| `voice.py` | whisper.cpp STT, streaming partials, optional USB mic |
| `updater.py` | GitHub Releases → verify ECDSA + SHA-256 → stage → `violoop-update-apply@` (rollback) |
| `diag.py` | Hardware checks used by the test plan |

## Develop

```bash
python3 -m venv .venv && .venv/bin/pip install -e ".[dev]"
```

```bash
.venv/bin/python -m pytest -q
```

```bash
VIOLOOP_MOCK=1 .venv/bin/python -m violoop.main
```

Open http://127.0.0.1:8765/ui/. Add `?screen=plan|chat|home|settings` to jump straight to a
screen. Set `VIOLOOP_MOCK=1 VIOLOOP_MODEL_BACKEND=llamacpp` to use a real `llama-server` on
your PC together with the mock screen and HID.

## API

Trusted without a token: `127.0.0.1` (device UI) and `10.55.0.0/24` (the USB-linked PC).
Any other client sends `Authorization: Bearer $(cat /var/lib/violoop/api-token)`.

| Method | Path | Purpose |
|---|---|---|
| GET | `/api/health`, `/api/status` | Liveness; model, screen, HID, PC-link, plan and update status |
| POST | `/api/chat` | `{text, conversation_id?, mode: chat\|act, include_screen, origin}` → SSE `meta`, `token`…, `done` (with `plan`) |
| GET | `/api/conversations`, `/api/conversations/{id}/messages` | History (served from the NVMe) |
| GET | `/api/history/search?q=` | Full-text search over all chats |
| GET/POST | `/api/plan`, `/api/plan/approve`, `/api/plan/stop` | Approval gate |
| GET | `/api/screen.jpg` | Latest PC frame |
| GET/POST | `/api/context/stats`, `/api/context/offload` | RAM vs NVMe usage; force KV offload |
| POST | `/api/voice/listen`, `/api/voice/stop` | Ask the PC app (or a USB mic) to listen |
| WS | `/ws/voice?origin=` | 16 kHz mono s16le PCM in → partial/final transcripts |
| WS | `/ws/events?client=` | Every state change, pushed live |
| GET/POST | `/api/update/status`, `/check`, `/install` | Device updates |
