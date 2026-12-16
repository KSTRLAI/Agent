# Violoop: a private AI device for your PC

An Orange Pi 5 Plus that **watches your PC screen** through HDMI, **thinks** with a local
vision-language model, and **acts** on the PC as a USB keyboard and mouse, but only
after you approve each plan. You talk to it on its 5" AMOLED touchscreen (orb home,
chat, plan approval) or from a **notch at the top of your Windows screen** that morphs
into a compact chat. Nothing leaves your desk.

```
 PC HDMI out ──► Orange Pi HDMI IN ──► capture + change detection ──► local VLM (llama.cpp / RKLLM NPU)
 PC USB port ◄── Orange Pi USB-C    ◄── HID keyboard + absolute mouse ◄── approved plan
             ◄─► RNDIS link 10.55.0.1 ◄─► Windows notch app (chat, mic, plan approval)
```

## Repository map

| Path | Part | Docs |
|---|---|---|
| [`docs/PLAN.md`](docs/PLAN.md) | Architecture and design decisions | — |
| [`os/`](os) | **1. Custom OS:** Armbian/Debian 12 image for the Orange Pi 5 Plus, boots from NVMe | [`docs/SETUP-ORANGEPI.md`](docs/SETUP-ORANGEPI.md) |
| [`device/`](device) | **2. Local AI runtime** `violoopd` + **3. Device UI** (`device/ui`) | [`device/README.md`](device/README.md) |
| [`windows/`](windows) | **4. Windows app** `VioloopNotch.exe` | [`docs/SETUP-WINDOWS.md`](docs/SETUP-WINDOWS.md) |
| [`tools/`](tools), [`.github/workflows/`](.github/workflows) | Packaging, signing, CI, releases | [`docs/UPDATES.md`](docs/UPDATES.md) |
| [`docs/TEST-PLAN.md`](docs/TEST-PLAN.md) | Test plan for every part | — |

The parts live in one repository so that a single tag-driven release process can serve
them all. The device updater reads `device-v*` releases and the Windows app reads `win-v*`
releases from this repo. Each top-level folder stands alone, so you can split them into
separate repos later. If you do, change `update.repo` in `/etc/violoop/violoop.toml` and the
`UpdateRepo` build property.

## Quick start

**Try the device software on any Linux or macOS machine (no hardware needed):**

```bash
cd device && python3 -m venv .venv && .venv/bin/pip install -e ".[dev]"
```

```bash
VIOLOOP_MOCK=1 .venv/bin/python -m violoop.main
```

Then open http://127.0.0.1:8765/ui/. Mock mode simulates the screen, model, keyboard
and mouse, and voice.

**Real device:** set up the signing key → build or flash the image → move it to NVMe → download a
model → plug in the HDMI and USB-C cables. See [`docs/SETUP-ORANGEPI.md`](docs/SETUP-ORANGEPI.md).

**Windows:** run `VioloopNotch-<ver>-win-x64.exe` from Releases. See [`docs/SETUP-WINDOWS.md`](docs/SETUP-WINDOWS.md).

## Releases

| Tag | Builds | Workflow |
|---|---|---|
| `win-v1.2.0` | Signed `VioloopNotch-1.2.0-win-x64.exe` | `windows-release.yml` |
| `device-v1.2.0` | Signed runtime bundle `violoop-device-1.2.0.tar.gz` (devices update themselves) | `device-release.yml` |
| manual | Flashable `violoop-os-<ver>-orangepi5plus.img.xz` | `os-image.yml` |

Every release has `SHA256SUMS` + `SHA256SUMS.sig` (ECDSA P-256). Setup is in [`docs/UPDATES.md`](docs/UPDATES.md).

## Design

The design reference is the Violoop device screen: black background with a faint dot grid,
a soft cyan glow along the top, a small pill label, italic uppercase condensed headings
(Barlow Condensed, OFL), stacked rounded cards with the active one outlined in cyan,
and angled cyan buttons. The tokens live in `device/ui/app.css` (`:root`) and
`windows/src/VioloopNotch/Theme.xaml`. Keep the two in sync.
