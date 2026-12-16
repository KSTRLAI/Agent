# Windows app: VioloopNotch

A small black notch at the top centre of the screen. Click it and the notch itself grows
down and outward into a rounded panel with a compact chat. It is the same element, with
spring physics like the Dynamic Island, and no separate window opens. Click anywhere else
or press **Esc** to collapse it. **Ctrl+Alt+Space** toggles it from anywhere.

## Install

1. Download `VioloopNotch-<version>-win-x64.exe` from the repo's
   [Releases](../../releases) (tags `win-v*`). It is a single self-contained file (.NET 8
   included, ~75 MB) for Windows 10 1809+ / Windows 11, x64.
2. Run it. On first run it copies itself to `%LOCALAPPDATA%\Programs\Violoop\` (no admin
   needed, so it can update itself) and adds itself to *Start with Windows*. Pass
   `--portable` to keep it where it is.
3. The notch appears at the top of your main display. A tray icon offers Open, Check for
   updates, Start with Windows, Settings and Quit.

Windows SmartScreen may warn on first run because the exe has no Authenticode certificate.
Click *More info → Run anyway*. Its integrity is still protected for updates: every update
is verified against the project's ECDSA signature before it is installed.

## Use

| In the expanded notch | |
|---|---|
| **CHAT / ACT** | Chat answers questions. Act asks the model for a step-by-step plan to do it on the PC |
| Screen icon | Attach the current PC screen (seen through HDMI) to the question |
| Mic | Speak instead of typing. Stops on its own after a short silence |
| Plan card | Steps are stacked with the active one outlined in cyan. **APPROVE** runs them, **STOP** halts them at once |
| **+ NEW CHAT** | Start a fresh conversation (old ones stay on the device and on the PC) |

When you tap the orb on the device, the notch shows a small live waveform: the PC microphone
is listening for the device. The device has no microphone of its own, so the PC app
streams 16 kHz audio to it over the USB link, and the device transcribes it locally with
whisper.cpp.

## Settings

`%LOCALAPPDATA%\Violoop\settings.json` (tray → Settings file…):

| Key | Default | |
|---|---|---|
| `DeviceUrl` | `http://10.55.0.1:8765` | Device address over the USB link |
| `DeviceToken` | — | Only needed if you reach the device over another network (see device API) |
| `StartWithWindows` | `true` | |
| `IncludePrereleases` | `false` | Also offer `win-vX.Y.Z-beta` releases |
| `IncludeScreen` | `true` | Default for the screen toggle |
| `UpdateCheckHours` | `6` | |

Chat history is in `%LOCALAPPDATA%\Violoop\history.json`. Every save is atomic and keeps
`history.json.bak`. A corrupted file is set aside, not deleted, and the backup is loaded.
The device keeps the full history too, on its NVMe.

## Updates

On startup and every 6 hours the app asks GitHub for the newest `win-v*` release. When one is
newer, it does the following:

1. It downloads the exe in the background. The download resumes if interrupted, and
   offline is fine: it retries later.
2. It verifies `SHA256SUMS.sig` with the public key built into the app, then the exe's SHA-256.
3. It shows **"VIOLOOP x.y.z IS AVAILABLE"** inside the notch, with **NOTES** (the release notes) and
   **RESTART & INSTALL**. Nothing installs without that click.
4. It saves history and settings, then starts the verified new exe, which replaces the old one in place.
   The previous exe is kept as `VioloopNotch.exe.bak`. If replacing fails, the old version is put
   back and started, and the notch says so.

Release process: see [UPDATES.md](UPDATES.md).

## Build from source

You need Windows with the .NET 8 SDK (Linux and macOS can build but not run it):

```powershell
dotnet test windows/tests/VioloopNotch.Tests
```

```powershell
dotnet publish windows/src/VioloopNotch -c Release -p:Version=1.0.0 -o out
```

For a working updater in a local build, put the public key at
`windows/src/VioloopNotch/Assets/update-pubkey.pem` first. Without it, the app runs normally
but refuses to install updates.

| Project | |
|---|---|
| `src/VioloopNotch.Core` | Cross-platform: device client (HTTP/SSE/WebSocket), updater, verifier, history, self-update. Unit tested |
| `src/VioloopNotch` | WPF notch window, spring morph, tray, NAudio mic capture |
| `tests/VioloopNotch.Tests` | xUnit tests for Core |
