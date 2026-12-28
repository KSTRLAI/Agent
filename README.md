# Corral

Run large language models on your own machine, chat with them, and point coding
agents such as Claude Code at them.

Corral is one Go binary: a model store, a scheduler over
[llama.cpp](https://github.com/ggml-org/llama.cpp), a web UI, a command line,
and Ollama-, OpenAI- and Anthropic-compatible APIs. It is an independent project
modelled on [Ollama](https://ollama.com), with its own code. The two can run side
by side: Corral listens on port 11435, Ollama on 11434.

## Start

Needs Go 1.24 or newer.

```bash
go build -o corral .
```

```bash
./corral run hf.co/Qwen/Qwen3-0.6B-GGUF:Q8_0
```

The first run downloads the inference engine (a pinned, checksum-verified
llama.cpp build for your GPU or CPU), then the model. `./corral ui` opens the web
UI at <http://localhost:11435>.

## Claude Code on a local model

```bash
./corral launch claude --model hf.co/unsloth/Qwen3-Coder-30B-A3B-Instruct-GGUF:Q4_K_M
```

This starts the real Claude Code CLI with every model tier pointed at your model.
It sets environment variables for that run only: your Claude login and settings
are not changed, and your Claude credentials are not sent to the local server.

- Claude Code's own instructions take around 20,000 tokens, so Corral loads the
  model with 65,536 tokens of context if memory allows. `--ctx` changes that.
- `--lite` keeps only the Bash, Read, Edit and Write tools and a short prompt.
  Use it on a CPU or with small models; replies start many times sooner (on a 4-core CPU
  with a 0.6B model, a file-reading task took 70 seconds with it, and a one-word
  reply took over 8 minutes without).
- Arguments after `--` go to Claude Code: `corral launch claude --lite -- -p "explain this repo"`.
- `--print-env` prints the variables instead, for an IDE or a script.
- The Apps page has a button that tests the connection end to end.

Small models can hold a conversation but make poor agents. For real work, use a
model of 20B parameters or more that supports tools.

The same command starts `codex`, `opencode`, `qwen`, `copilot` and `aider`.

## Tokens per second

- **Web UI:** a live counter while a reply streams, then the measured speed under
  each reply. The sidebar shows current speed across every app using the server,
  and the Activity page charts it with per-request details.
- **Terminal:** a live line below the reply and a summary after it. `--verbose`
  prints full timings.
- **`corral bench MODEL`** measures prompt and generation speed.
- **`/metrics`** exports counters for Prometheus.

Final figures come from the engine's own timings. The live number covers about
the last second.

## Commands

| Command | |
| --- | --- |
| `run MODEL [PROMPT]` | Chat, or answer one prompt. Accepts piped input, image paths, `--think`, `--format json` or a schema |
| `launch TOOL` | Start a coding agent on a local model |
| `ui` | Open the web UI |
| `pull`, `list`, `show`, `cp`, `rm` | Manage models |
| `create NAME -f Modelfile` | Build a model from a GGUF file or another model, optionally quantized with `-q` |
| `ps`, `stop MODEL` | See and unload models in memory |
| `bench MODEL` | Measure speed |
| `serve` | Run the server in the foreground; `serve -h` lists environment variables |
| `engine` | Show or install the inference engine |

Models come from Hugging Face (`hf.co/OWNER/REPO:QUANT`) or the Ollama library
(`qwen3:8b`). To reuse models Ollama has already downloaded, set
`CORRAL_MODELS=~/.ollama/models`.

## APIs

Base URL `http://localhost:11435`.

| | Endpoints |
| --- | --- |
| Ollama | `/api/chat`, `generate`, `embed`, `tags`, `show`, `ps`, `pull`, `create`, `copy`, `delete` |
| OpenAI | `/v1/chat/completions`, `completions`, `responses`, `embeddings`, `models` |
| Anthropic | `/v1/messages` and `/v1/messages/count_tokens`, with streaming, tools, thinking and images |

An app that asks for a `claude-*` model gets the stand-in chosen in Settings.

## Security

The server answers only this machine unless you turn on "Allow other machines" or
set `CORRAL_HOST`. Set `CORRAL_API_KEY` to require a key from other machines. The
web UI stays local unless `CORRAL_UI_REMOTE=1`. Websites cannot call the server
unless listed in `CORRAL_ORIGINS`. Web search is off until you choose a provider.

## Not included

- Ollama's cloud models, accounts and `push`
- Importing Safetensors, and GGUF models split into several files
- A native desktop window; the UI runs in the browser
- Prebuilt engines for AMD ROCm and Intel Macs: use `scripts/build-engine.sh`

## Layout

| | |
| --- | --- |
| `internal/server` | HTTP APIs, chat core, web UI backend |
| `internal/sched` | Loads, shares and evicts models |
| `internal/engine` | Installs and supervises llama.cpp |
| `internal/store`, `registry`, `gguf` | Model files, downloads, metadata |
| `internal/activity` | Live and total request measurements |
| `internal/launch` | Coding agent connectors |
| `internal/cli` | Command line |
| `web/static` | Web UI: plain JavaScript, no build step |

`go test ./...` needs no model; the tests use a stand-in engine.
