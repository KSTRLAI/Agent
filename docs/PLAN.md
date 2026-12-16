# Violoop-style local AI device — system plan

## 1. What we are building

A small box (Orange Pi 5 Plus, RK3588, 8 GB RAM, 256 GB NVMe) that sits next to a
Windows PC. It **sees** the PC screen through its HDMI input, **thinks** with a
local vision-language model, **talks** through a 5" AMOLED touchscreen and a
notch on the Windows desktop, and **acts** on the PC as a USB keyboard and mouse.
It only acts after you approve.

```
                ┌──────────────────────── Orange Pi 5 Plus ─────────────────────────┐
 PC HDMI out ──►│ HDMI-RX ─► capture.py ─► change detector ─┐                        │
                │                                            ▼                        │
                │  whisper-server (STT) ◄── voice ◄──┐   violoopd (FastAPI :8765)     │
                │                                     │   ├── chat / plan / approve    │
                │  llama-server (VLM, Q4) ◄───────────┼───┤   ├── context manager       │
                │      ▲ KV-cache slots ⇄ NVMe        │   │   │   RAM window + SQLite   │
                │      │                              │   │   │   FTS history on NVMe   │
                │  (RKLLM on NPU: optional backend)   │   ├── updater (signed)         │
                │                                     │   └── events (WebSocket)       │
                │  cage + Chromium kiosk ─► AMOLED UI ┘          │                     │
                │                                                ▼                     │
 PC USB port ◄──┤ USB-C gadget: HID keyboard + HID abs-mouse + RNDIS net (10.55.0.1)   │
                └──────────────────────────────────────────────────────────────────────┘
                         ▲  HTTP / SSE / WebSocket over the USB network link
                ┌────────┴────────── Windows PC ───────────────┐
                │ VioloopNotch.exe — notch ⇄ expanded chat,      │
                │ mic capture → device STT, GitHub auto-update   │
                └───────────────────────────────────────────────┘
```

## 2. Repository layout (one monorepo; each top folder can be split out)

| Folder | What | Language |
|---|---|---|
| `os/` | Armbian-based image build, device-tree overlays, rootfs overlay (systemd units, gadget script, fan daemon, kiosk), NVMe installer | bash, dts |
| `device/` | `violoopd`: local API, model backends, capture, HID, context offloading, voice, updater, plus the AMOLED web UI in `device/ui/` | Python 3.11, HTML/CSS/JS |
| `windows/` | `VioloopNotch`: notch app, compact chat, mic, updater | C# / .NET 8 WPF |
| `tools/` | Signing keys, release signing, bundle packaging | bash, Python |
| `.github/workflows/` | CI, Windows release (`win-v*` tags), device bundle release (`device-v*` tags), OS image build (manual) | YAML |
| `docs/` | This plan, setup guides, update/signing guide, test plan | Markdown |

## 3. Key decisions

### OS
* **Armbian build framework**, board `orangepi5-plus`, `BRANCH=vendor` (Rockchip
  6.1 kernel). That kernel ships the HDMI-RX V4L2 driver (`rk_hdmirx`), the
  `rknpu` NPU driver and Mali/Panthor support. Debian 12 (bookworm) minimal
  userspace.
* **Boot:** first boot from microSD, then `violoop-install-nvme` copies the system to
  NVMe and writes the bootloader to SPI flash. From then on the device boots
  from NVMe without the card.
* **Device-tree overlays:** `violoop-hdmirx` (enables the HDMI-RX controller),
  `violoop-usbc-peripheral` (puts the USB-C controller in peripheral mode for gadget use).
* **Services (systemd):** `violoop-gadget` → `violoop-llm` (llama-server) →
  `violoop-stt` (whisper-server) → `violoopd` → `violoop-kiosk`, plus
  `violoop-fan`. Every service has `Restart=always`. `violoopd` uses `WatchdogSec`
  with sd_notify, a hardware watchdog (`RuntimeWatchdogSec`) covers kernel hangs, and
  `violoop-health.timer` probes the API and restarts what has hung.

### AI runtime
* **Default backend: llama.cpp `llama-server`** with a quantized VLM and its
  `mmproj` vision projector. Default model **Gemma-3-4B-it Q4_K_M** (≈2.5 GB +
  0.8 GB projector). Optional **Qwen2.5-VL-7B-Instruct Q4_K_M** (≈4.7 GB + 1.3 GB).
  It runs on the four A76 cores, with an optional Vulkan build for the Mali-G610.
  Proven, multimodal, and it has KV-cache slot save and restore.
* **NPU backend: RKLLM** (`librkllmrt.so` through ctypes). Use it with RKLLM-converted
  models (`.rkllm`, w8a8) and an RKNN vision encoder. It is selectable in config. The
  runtime falls back to llama.cpp if the NPU runtime is missing.
* **Memory budget (8 GB):** model mmap ~3.3 GB (4B) / ~6 GB (7B) · KV q8_0 for 8 k ctx
  ~0.5 GB · whisper base ~0.2 GB · Chromium kiosk ~0.35 GB · violoopd ~0.15 GB ·
  OS ~0.4 GB. zram (2 GB, lz4) + 4 GB NVMe swapfile as a last resort. A memory
  guard evicts KV slots to NVMe when `MemAvailable` drops below a threshold.

### Context offloading
* **Hot (RAM):** the active conversation window, sized to a token budget (default
  6 k of the 8 k context), plus the live llama.cpp KV slot.
* **Warm (NVMe):** every message is written to SQLite (`/var/lib/violoop/history.db`)
  with an **FTS5** index. Messages that fall out of the window are rolled up into
  summaries and stay searchable.
* **Cold (NVMe):** KV cache per conversation, saved with llama.cpp
  `POST /slots/0?action=save` into `/var/lib/violoop/kv/`. It is saved when you switch
  conversations, after idle time or under memory pressure, and restored when you resume.
* **Recall:** each turn runs a BM25 search of older history (other conversations
  and evicted parts of this one). The top hits go into the prompt as a short
  "Relevant earlier context" block, so older parts come back only when needed.

### Screen + actions
* V4L2 capture from `/dev/video0` (HDMI-RX) at a low rate (2 fps idle). A cheap
  change detector downsamples frames to 64×36 grayscale and checks two things: the
  mean absolute difference and the changed-cell ratio, with a stability debounce.
  Meaningful changes emit `screen.changed` events and update the "latest frame" the
  model sees.
* The model answers with a JSON **plan**: steps of `click / double_click /
  right_click / move / drag / scroll / type / key / wait`. Plans are **always
  queued for approval** and shown as step cards. STOP aborts, even in the middle of a run.
* HID: `/dev/hidg0` boot keyboard (8-byte reports) and `/dev/hidg1` **absolute**
  mouse (0..32767), so model pixel coordinates map straight onto the PC screen.

### Voice
* The device has no microphone, so **the Windows app records the PC mic** (16 kHz mono
  PCM) and streams it over a WebSocket (`/ws/voice`) to the device. The device runs
  **whisper.cpp** locally and broadcasts partial and final transcripts to all UIs.
  The orb shows the words curving around it as they arrive.
* Tapping the orb on the device asks the connected PC app to start listening. A
  USB mic plugged into the device also works (`voice.source = local`).

### UIs
* **Device UI** is a static web app (no build step) served by violoopd and shown
  full-screen by `cage` + Chromium on the 960×544 AMOLED. Screens: Orb home
  (idle / listening / answer), Home with suggestions, Chat, Plan/Approval,
  Settings / Context & Storage.
* **Windows notch** is a single transparent, top-most, click-through layered WPF
  window. Collapsed, only the black notch pixels are hit-testable. Clicking it
  animates the *same* element out and down into a rounded panel; clicking outside
  or pressing Esc collapses it.
* Shared design tokens: black `#000`, dot grid `rgba(255,255,255,.07)` 18 px,
  cyan `#22D3EE` / glow `#0891B2`, card `#0B0F12` with radius 18, italic uppercase
  headings (Barlow Condensed / Segoe UI Black italic), angled buttons
  (`clip-path` / skew).

### Updates
* **Signing:** one ECDSA P-256 key pair. The private key lives only in the GitHub
  secret `RELEASE_SIGNING_KEY`. The public key is baked into the device image and
  the Windows app. Every release publishes `SHA256SUMS` + `SHA256SUMS.sig`.
* **Windows:** `win-vX.Y.Z` tag → Actions builds a self-contained single-file
  `VioloopNotch-X.Y.Z-win-x64.exe`, signs the checksums and publishes a Release.
  The app checks at startup and every 6 h, shows the notes inside the notch, then
  downloads, verifies the signature and the hash, and asks before installing. It swaps
  in place and keeps a `.bak` copy for rollback. History lives in
  `%LOCALAPPDATA%\Violoop`, which updates never touch.
* **Device:** `device-vX.Y.Z` tag → signed `violoop-device-X.Y.Z.tar.gz`. The device
  installs it to `/opt/violoop/releases/X.Y.Z`, runs its migrations, switches
  the `current` symlink atomically, restarts and health-checks. If the check fails it
  rolls back to the previous symlink. OS packages ride in the bundle as a
  `apt` package list; on a btrfs root a snapshot is taken first.

## 4. Build order
1. `device/` runtime with mock hardware, plus tests (runs on any Linux box).
2. `device/ui/` screens, checked in a browser at 960×544.
3. `os/` image build and overlays.
4. `windows/` notch app and updater.
5. Workflows, signing tools, docs, test plan.
