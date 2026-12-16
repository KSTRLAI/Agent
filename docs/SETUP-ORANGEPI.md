# Orange Pi 5 Plus: build, flash and set up

## 0. Hardware

| Part | Connect to |
|---|---|
| Samsung 256 GB NVMe (M.2 2280) | M.2 **M-key** slot on the underside |
| 32 GB microSD | Card slot (first boot only) |
| PC HDMI **output** | Board **HDMI IN** (the port labelled IN, next to the two HDMI outs) |
| Waveshare 5" AMOLED (960×544) | Board **HDMI OUT 1** (the one nearest the USB-C data port) + its touch USB to any USB-A port |
| PC USB port | Board **full-function USB-C** (data, next to HDMI). Not the DCIN power port |
| 5 V 4 A USB-C supply | Board **DCIN USB-C** |
| Fan | 2-pin PWM fan header |

> If the PC is set to "Duplicate" displays, the device sees exactly what you see. With
> "Extend", it sees the monitor fed by that HDMI cable. Set that output to 1920×1080 or
> lower: HDMI-RX handles up to 4K30, but 1080p keeps capture light.

## 1. Signing key (once per project)

```bash
tools/gen-signing-key.sh ~/violoop-keys
```

Add the contents of `release-signing.key.pem` as the GitHub Actions secret
`RELEASE_SIGNING_KEY`. For a local image build, copy the public half into place:

```bash
cp ~/violoop-keys/release-signing.pub.pem os/userpatches/overlay/update-pubkey.pem
```

## 2. Get an image

**Option A: GitHub Actions (recommended).** Go to Actions → *OS image (Orange Pi 5 Plus)* →
Run workflow and enter a version. After 1–2 h, download `violoop-os-<ver>-orangepi5plus.img.xz`
from the run's artifacts, or from the `os-v<ver>` release if you ticked *release*.

**Option B: local build** on Ubuntu 22.04/24.04 (x86_64 or arm64) with about 50 GB free and sudo:

```bash
sudo apt-get install -y git curl rsync python3-pip shellcheck
```

```bash
os/build.sh --version 0.1.0
```

Add `--native <dir>` with binaries from `device/packaging/native-build.sh` (built on an arm64
Debian 12 machine) to skip the ~15 min on-device compile at first boot. Add `--with-models`
to bake in Gemma-3-4B and whisper-base so the device never needs internet.

The output is `os/output/violoop-os-<ver>-orangepi5plus.img.xz` plus a `.sha256` file.

What the build does: it clones Armbian (`v26.5.1`, board `orangepi5-plus`, `BRANCH=vendor`
Rockchip 6.1 kernel, Debian bookworm minimal) and runs `os/userpatches/customize-image.sh` in
the image. That script installs GStreamer, cage, Chromium and Python. It unpacks the runtime
bundle into `/opt/violoop/releases/<ver>`, copies `os/overlay/` into `/`, compiles the
device-tree overlays (`violoop-hdmirx`, `violoop-usbc-peripheral`), sets the AMOLED mode
`video=HDMI-A-1:960x544@60`, and enables every service.

## 3. Flash the microSD

Use balenaEtcher or Raspberry Pi Imager ("Use custom"), or from Linux:

```bash
xzcat violoop-os-0.1.0-orangepi5plus.img.xz | sudo dd of=/dev/sdX bs=4M conv=fsync status=progress
```

## 4. First boot (from microSD)

1. Insert the card and power on. The AMOLED shows the orb after about 60–90 s.
2. Log in: connect a keyboard, or SSH over Ethernet (`ssh root@<ip>`, password `1234`).
   Armbian forces you to set a new root password and create a user.
3. **Move the system to the NVMe** (copies the system and writes U-Boot to SPI flash):

```bash
sudo violoop-install-nvme
```

4. `poweroff`, **remove the microSD**, power on. The board now boots from the NVMe.
   Check with `findmnt /`, which should show `/dev/nvme0n1p1`.

## 5. Models

`violoop-firstboot` downloads the default model on first boot when the board has
internet (Ethernet or `nmtui` for Wi-Fi). To manage models by hand:

```bash
sudo violoop-models list
```

```bash
sudo violoop-models get gemma3-4b
```

```bash
sudo violoop-models use gemma3-4b
```

| Name | Size | RAM in use | Notes |
|---|---|---|---|
| `gemma3-4b` (default) | 2.5 + 0.85 GB | ~3.8 GB | Fast on the A76 cores; good screen reading |
| `qwen25vl-7b` | 4.7 + 0.85 GB | ~6.0 GB | Better UI grounding for Act mode; slower; leaves ~1.5 GB |
| `whisper-base` / `whisper-small` | 60 / 190 MB | 0.2 / 0.5 GB | Speech-to-text |

Every file is checked against the SHA-256 in `/usr/share/violoop/models/catalog.tsv`.
Offline install: copy the files into `/var/lib/violoop/models/`, then run `violoop-models use …`.

**NPU (optional):** put an RKLLM model (`model.rkllm`, converted with rkllm-toolkit
release-v1.2.3 for rk3588) and its vision encoder (`vision.rknn`) in
`/var/lib/violoop/models/`. Install `librkllmrt.so` to `/usr/lib/` and
`rknn-toolkit-lite2` into the venv. Then set `backend = "rkllm"` in
`/etc/violoop/violoop.toml` and run `sudo systemctl restart violoopd violoop-llm`. If the NPU
runtime fails to load, violoopd falls back to llama.cpp automatically.

## 6. Connect to the PC

1. Plug the board's data USB-C into the PC. Windows sees **Violoop AI Device**: a keyboard,
   a mouse, and a network adapter ("Remote NDIS"), all with built-in drivers. The PC gets
   `10.55.0.2`, and the device is `10.55.0.1`. No route or DNS is pushed, so your internet
   connection is unaffected.
2. Plug the PC's HDMI output into HDMI IN.
3. Install the Windows app ([SETUP-WINDOWS.md](SETUP-WINDOWS.md)).

## Services

| Unit | What | Logs |
|---|---|---|
| `violoop-gadget` | USB HID + RNDIS gadget (`/usr/local/sbin/violoop-gadget`) | `journalctl -u violoop-gadget` |
| `violoop-llm` | llama-server on cores 4–7, KV slots in `/var/lib/violoop/kv` | `journalctl -u violoop-llm -f` |
| `violoop-stt` | whisper-server on cores 1–3 | |
| `violoopd` | API, capture, context, HID, updates (`Type=notify`, `WatchdogSec=30`) | `journalctl -u violoopd -f` |
| `violoop-kiosk` | cage + Chromium on the AMOLED | |
| `violoop-fan` | Fan curve on the pwm-fan hwmon | |
| `violoop-health.timer` | Restarts hung services and re-binds a lost gadget | |
| `violoop-firstboot` | Swapfile, models, native-build fallback | |

All services use `Restart=always`. The RK3588 hardware watchdog reboots the board if systemd
itself hangs (`/etc/systemd/system.conf.d/violoop-watchdog.conf`).

## Troubleshooting

| Symptom | Check |
|---|---|
| "NO HDMI SIGNAL" | `v4l2-ctl -d /dev/video0 --query-dv-timings`; is the PC output enabled? `dmesg \| grep -i hdmirx` |
| PC doesn't see the device | `cat /sys/kernel/config/usb_gadget/violoop/UDC` should not be empty; `ls /sys/class/udc`; are you in the DCIN port by mistake? |
| AMOLED blank or wrong size | `cat /sys/class/drm/card*-HDMI-A-*/status`; move the panel to the other HDMI OUT or change `extraargs video=HDMI-A-2:…` in `/boot/armbianEnv.txt` |
| Touch offset | Unplug other screens; cage maps touch to its single output |
| Model offline | `journalctl -u violoop-llm`; `sudo violoop-models list` |
| Out of memory | Settings → Context & Storage; use `gemma3-4b`; lower `LLM_CTX` in `/etc/violoop/llm.env` |
