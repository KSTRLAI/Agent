# Updraft

An assistant that works on your computer while the model runs on another one. You talk or type to a small bar at the top of the screen. It writes code, runs commands, and uses the mouse and keyboard in your apps, while you watch.

Inspired by ChatGPT Skydive and the open-source Freefall. It is not affiliated with either and shares no code with them.

```
your PC (client/)                          host PC (host/)
bar, overlay, approvals      encrypted     agent loop, conversation
files, shell, mouse, screen  <-------->    Ollama or any OpenAI-compatible server
```

![Updraft asking before it runs a command](docs/approve.png)

![Updraft pointing out where to click](docs/point.png)

## Set up the host

The host needs [Node.js 20+](https://nodejs.org) and a model server. With [Ollama](https://ollama.com), pick a model that has both **vision** and **tools**, and raise its context size, because the default is too small for screenshots:

```bash
ollama pull qwen3-vl:8b
```

```bash
OLLAMA_CONTEXT_LENGTH=32768 ollama serve
```

Then, in this repository:

```bash
cd host && npm install && npm start
```

It prints an `updraft://` link. If a firewall is on, allow TCP port 4820.

Use `npm start -- --model <name> --url <server>` for another model or server (vLLM, llama.cpp, LM Studio), and `npm start -- --help` for the rest. Models that give click positions in pixels need `--coords pixels`.

## Set up your computer

```bash
cd client && npm install && npm start
```

Paste the link into the bar. That's all.

- **macOS:** allow Screen Recording and Accessibility when asked, then restart Updraft.
- **Linux:** needs an X11 session, x64. Wayland blocks programs from controlling the mouse.
- **Windows:** x64. It can't control windows that run as administrator.

## Using it

| | |
|---|---|
| Show or hide the bar | Ctrl+Shift+Space (Ctrl+Space on macOS) |
| Change direction mid-task | Type or talk while it works |
| Take the mouse back | Just move it. Updraft waits until you stop |
| Stop | Esc twice, or the orange button |
| See diffs and output | Click the parachute, then a step |

### Voice

Point the host at any OpenAI-style transcription endpoint, such as whisper.cpp or Speaches, and a microphone appears in the bar:

```bash
npm start -- --voiceUrl http://127.0.0.1:8080/v1/audio/transcriptions
```

## Safety

This program lets a model operate your computer, so the limits are enforced on your computer, not on the host.

- Nothing happens unless you started a task.
- By default, files in the workspace folder (`~/Updraft`) can be edited freely. Commands, files elsewhere, and the mouse and keyboard ask first. You can make this stricter or looser in settings.
- Clicks made by the model pass through the bar, so it can't press its own Allow button.
- The connection is encrypted, and both sides must hold the key in the link. Treat the link like a password. `npm start -- --new-key` on the host replaces it.

What this does not protect against:

- **An approved command can do anything you can.** "Workspace" limits the file tools, not the shell. Read commands before allowing them, and be careful with "Allow for this task".
- **Pausing before sending, buying or deleting on screen depends on the model** asking first. Small models may not.
- **Text on a web page or in a file can try to mislead the model.** Don't leave it unattended with approvals off.
- **The host sees what the model sees**: screenshots, file contents and command output. Only connect to one you trust. The host does not save them.
- **It isn't built to face the internet.** Use it on your own network or a VPN such as Tailscale, and don't forward the port.

## Development

```bash
(cd host && npm test) && (cd client && npm test)
```

| | |
|---|---|
| `host/src/session.js` | The agent loop, one per connected computer |
| `host/src/tools.js` | What the model can do, and its instructions |
| `client/src/policy.js` | What needs approval |
| `client/src/executor.js` | Carries out each action |
| `client/src/hands.js` | Mouse, keyboard, and giving way to you |
| `client/ui/` | The bar and the overlay |
