# Test plan

There are three levels of testing:

- **A. Automated:** runs in CI and on any Linux or Windows machine.
- **B. Mock-mode:** runs on a PC with no hardware.
- **C. On-device:** runs on the Orange Pi with the PC attached.

Before you start a C test, make sure the device has booted and `systemctl is-active violoopd` prints `active`. Run all `violoop-diag` commands on the device over SSH.

## A. Automated

| What | Command | Expect |
|---|---|---|
| Device runtime | `cd device && pip install -e .[dev] && pytest -q` | All pass. They cover change detection, HID report bytes, plan parsing, history/FTS, eviction and digest, recall, KV switch, stable prefix, API chat/act/approve/stop, voice WS, and updater verify/tamper/traversal. |
| Shell scripts | `shellcheck -S warning os/overlay/usr/local/*bin/* os/build.sh tools/*.sh` | Clean |
| Windows core | `dotnet test windows/tests/VioloopNotch.Tests` | All pass. They cover SemVer ordering, signature verify, the SSE parser, history atomic write and `.bak` recovery, and release picking. |
| Windows app | `dotnet build windows/Violoop.sln -c Release` (on Windows) | 0 errors |
| Release signing round-trip | `tools/package-device.sh 0.0.1 out --no-wheels && tools/sign-release.sh out key.pem` | "signature OK" |

## B. Mock mode (no hardware)

```bash
cd device && VIOLOOP_MOCK=1 python -m violoop.main
```

Open `http://127.0.0.1:8080/ui/` in a browser sized to 960×544. Add `?screen=home|chat|plan|settings` to jump straight to a screen.

1. **Orb, idle:** the orb glows and breathes, and the hint reads "Tap the orb or say something".
2. **Orb, listening:** tap the orb. It morphs, and the waveform and "Listening" label appear. The mock transcript curves around the orb.
3. **Orb, answer:** the orb settles. The answer card shows the question in small text above the answer. "Continue in chat" opens Chat with the same conversation.
4. **Chat:** send "hello". Tokens stream in. Toggle Act, then send "open notepad". A 5-step plan appears on the Plan screen with click markers drawn on the screenshot.
5. **Approval:** press APPROVE and watch the steps tick through (HID reports are logged to the console). Run it again and press STOP mid-way. Execution should halt before the next step.
6. **Settings:** the RAM vs NVMe bars and the KV and history counters fill in. Press OFFLOAD NOW and check that the KV offload count goes up.

## C. On the device

### C1. Screen capture (HDMI-in)
1. Connect the PC's HDMI output to the board's HDMI-IN. Use mirror or extend at 1920×1080 or lower.
2. Run `violoop-diag capture /tmp/f.jpg`. It should print `OK: frame <W>x<H>` at the PC's resolution. Copy the file off the device and check that it shows the PC screen.
3. Leave the PC idle for 10 s, then open a window. In `journalctl -u violoopd -f` you should see exactly one `screen.changed` event after the screen settles. A blinking cursor should not produce any events.
4. Unplug the HDMI cable. The status chip should show `NO SIGNAL`, and the daemon must not crash. Plug it back in and the chip returns to `SCREEN LIVE` within a few seconds.

### C2. Model
1. Run `violoop-diag llm "What is 2+2?"`. It should stream an answer and print the first-token time and chunks/s. Each chunk is roughly one token; expect about 4 or more per second with a 4B model on llama.cpp.
2. In Chat, ask "What's on my screen?" The answer should describe the live PC screen.
3. Run `free -m` during generation. The model, daemon and kiosk together should leave more than 1 GB available.
4. If you use the NPU backend, set `VIOLOOP_MODEL_BACKEND=rkllm` and repeat steps 1 and 2. Also confirm that `cat /sys/kernel/debug/rknpu/load` shows load.

### C3. Context offloading
1. Hold one long conversation (more than 30 turns) until `/api/context/stats` shows `evicted_messages > 0` and a non-empty summary. Then ask about something from turn 1. The answer should use recall.
2. Switch between conversation A and B using the history list. In `/api/context/stats`, `kv.saves` and `kv.restores` should go up, and `/var/lib/violoop/kv/` should hold a file per conversation. After the switch back, the first token should arrive faster than a cold start.
3. Run `curl -X POST 10.55.0.1:8080/api/context/offload`. The KV is written to NVMe, and RAM use drops slightly.
4. Simulate memory pressure: `stress-ng --vm 1 --vm-bytes 6G -t 30s`. The journal should log an offload, and the OOM killer must not hit violoopd or llama-server.
5. Reboot. Every conversation should be present, and `/api/history/search?q=<word>` should find old messages.

### C4. USB keyboard and mouse (HID)
1. Connect the board's USB-C (OTG) port to the PC. Windows should show "Violoop" with a keyboard, a mouse and an RNDIS network adapter, and `ping 10.55.0.1` should work from the PC.
2. Focus Notepad on the PC and run `violoop-diag hid-type "Hello, World! 123 @#"`. The text must appear exactly as typed, assuming a US layout.
3. Run `violoop-diag hid-key ctrl+a`, then `violoop-diag hid-key backspace`. The text should be cleared.
4. Run `violoop-diag hid-box`. The pointer should trace the screen corners at 10% inset. If it lands off target, check the PC display scaling and multi-monitor setup.
5. Run a plan end to end: in Act mode, ask "open Notepad and type hi". Check that nothing happens before you press APPROVE. Then press STOP during the typing step. Typing must stop, and no key should stay stuck down (try typing on the real keyboard afterwards).

### C5. Device UI and touch
1. Tap every rail icon on the AMOLED. Each tap should land within about 3 mm of the target.
2. Open the on-screen keyboard in Chat and type a message. The keyboard must not cover the input box.
3. Kill the kiosk with `sudo pkill chromium`. It should restart within 5 s.

### C6. Orb homepage and voice
1. Plug in a USB mic (or use the Windows app mic). Tap the orb and say "What time is it in Tokyo?"
2. The partial transcript curves around the orb while you speak. Stopping speaking ends listening after about 1 s of silence.
3. The answer card shows. "Continue in chat" opens the same conversation in Chat.
4. Unplug the network (the device is offline anyway). Voice must still work, because whisper runs locally.

### C7. Windows notch
1. Run `VioloopNotch.exe`. On first run it copies itself to `%LOCALAPPDATA%\Programs\Violoop` and adds itself to startup.
2. A black notch appears at the top center, and the dot turns cyan once it connects to 10.55.0.1.
3. Click the notch. It expands in place into the rounded panel, with no new window or taskbar entry.
4. Each of these collapses it: Esc, clicking outside, and Ctrl+Alt+Space (which also expands it).
5. Clicks on the desktop around the collapsed notch must reach the windows behind it.
6. Send a message from the notch. Tokens stream in. The same conversation appears on the device.
7. Click the mic, speak, and stop. The transcript should arrive, then the answer.
8. Unplug the USB cable. The notch shows "offline" and doesn't crash, and it reconnects when you plug it back in.
9. In Act mode the plan appears in the notch. APPROVE and STOP work from the notch too.

### C8. Updates

**Device**
1. Push the tag `device-v<next>` and let CI publish the release. The device ignores pre-releases and drafts, so test on a throwaway fork, or delete the release afterwards.
2. In Settings → Updates, press CHECK. The new version and its release notes should show.
3. Press INSTALL. The device downloads and verifies the update, then applies it. The UI comes back on the new version (shown in Settings).
4. **Tamper test:** download the bundle by hand, change one byte, and run `sudo violoop-update verify <dir> <ver>`. It must fail. Also confirm that a bundle with a bad `SHA256SUMS.sig` is refused in the UI.
5. **Rollback test:** publish a release whose `install.sh` ends with `exit 1`, or whose violoopd fails to start. After INSTALL, `journalctl -u violoop-update-apply@*` should show a rollback, the device should be on the old version, and `/opt/violoop/current` should point to the previous release.
6. **Offline:** disconnect the network and press CHECK. You should get a friendly "offline" message and the UI should keep working.

**Windows**
1. Push the tag `win-v<next>` and let CI publish the release.
2. Start an older version. A banner should appear within a few seconds of startup (the timer also re-checks). Release notes should be visible.
3. Press Update. The download should show progress and then verify. Install only runs after you confirm. The app restarts on the new version, and your earlier chat history is still there.
4. Kill the network halfway through the download, then retry. The download resumes and the running app is never touched.
5. Replace the downloaded exe with a different file. The update must refuse because of a checksum or signature mismatch.
6. Make the swap fail: mark `VioloopNotch.exe` read-only, or keep a handle on it open. The old exe must stay in place, or be restored from `VioloopNotch.exe.bak`, and the old version restarts with an "update failed" notice. After a successful update, `.bak` stays as a manual rollback copy.
