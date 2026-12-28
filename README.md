# LocalCoderAgent

[Website](https://sonia4na.github.io/LocalCoderAgent/) &middot; [Downloads](https://github.com/sonia4na/LocalCoderAgent/releases/latest) &middot; [Editor setup](#connect-vs-code-or-opencode)

A coding agent that runs entirely on your own computer: no cloud account, no paid API key, no telemetry.
One small executable (`lca`) that manages a [llama.cpp](https://github.com/ggml-org/llama.cpp) engine and a
Qwen model chosen for your hardware, then lets you chat with an agent that can read, search, edit and run code in your project.

It is built for Windows first (Linux and macOS binaries build too, but are less tested).

## Get started

1. **[Download for Windows x64](https://github.com/sonia4na/LocalCoderAgent/releases/latest/download/lca-windows-x64.zip)**
   and extract the ZIP. The [latest release](https://github.com/sonia4na/LocalCoderAgent/releases/latest)
   also includes Windows ARM64, Linux and macOS binaries and `SHA256SUMS`. Models are downloaded separately.

2. **Open PowerShell in the extracted folder** and install for your user, without admin rights:

   ```powershell
   .\lca.exe install
   ```

   This adds `%LOCALAPPDATA%\Programs\LocalCoderAgent` to your user PATH. Alternatively, the
   [PowerShell installer](scripts/install.ps1) downloads the right Windows binary, checks it against
   `SHA256SUMS` and installs it. To build from source instead, see [Build and test](#build-and-test).

3. **Open a new terminal.** Type `lca` in a project for the terminal agent, or
   [`lca setup`](#connect-vs-code-or-opencode) to use a local model in your editor.

On **Linux or Apple Silicon**, download the matching binary, rename it to `lca`, then run
`chmod +x lca` and `./lca install`. Add `~/.local/bin` to PATH if prompted. The Intel Mac CLI
build does not have a managed inference engine.

The first run looks at your computer (RAM, GPU, free disk), recommends a model, tells you how big the download is,
and asks before fetching anything. It then downloads the pinned llama.cpp engine and the model once, checks their
SHA-256 sums, and starts. After that it works with no internet at all.
On slow links the default setup downloads a smaller starter first, then continues the larger download while
you chat. Enter `full` at the setup prompt to download just the recommended model, or `n` to cancel.
`lca -y` accepts the default downloads but does not change PATH.

Windows may show a SmartScreen "unknown publisher" warning for a downloaded `lca.exe` (it is not code-signed):
choose *More info → Run anyway*. The engine (`llama-server`) only listens on `127.0.0.1`, so Windows Firewall
should not prompt; if it does, you can deny network access.

## Using it

```text
lca                          interactive session in the current folder
lca "fix the failing test"   interactive, with a first request
lca -c                       continue the last conversation in this folder
lca -p "explain main.go"     run once, print the answer, exit (works in scripts)
type log.txt | lca -p "why did this fail?"
```

In a session:

| Input | What it does |
|---|---|
| plain text | ask for anything: explain, find, change, run, test |
| `@path` | attach a file to your message (Tab completes) |
| `!command` | run a command yourself; the model sees the output with your next message |
| Alt+Enter, or `\` at the end of a line | new line inside a message |
| Up / Down | earlier messages |
| Ctrl+C | stop the current reply (changes already made are kept) |
| Ctrl+D or `/exit` | leave |

| Slash command | What it does |
|---|---|
| `/help` | list the commands |
| `/model [id]` | show installed models, or switch with e.g. `/model starter` (the conversation carries over) |
| `/effort [off\|low\|high\|xhigh]` | how long the model thinks before answering |
| `/mode [ask\|edit\|yolo]` | what the agent may do without asking |
| `/undo` | revert the files the agent changed in its last turn (never overwrites edits you made afterwards) |
| `/diff` | show what the agent changed in its last turn |
| `/compact`, `/clear`, `/tokens` | shrink, reset or inspect the context window |
| `/think` | show or hide the model's reasoning |
| `/todo` | the agent's checklist for multi-step tasks |
| `/init` | have the agent write an `AGENTS.md` for the project |
| `/save [file]`, `/resume [n]` | export a conversation, or continue an earlier one from this folder |

The agent has tools to read, list, find and grep files, edit and write files, run commands, and keep a checklist.
Edits replace a text that must match one place in the file, so a stale or ambiguous edit is rejected instead of corrupting it.

## Connect VS Code or OpenCode

```powershell
lca setup
```

1. Choose which model to keep loaded, select either or both editors, and choose whether to start now.
   With no models installed, setup offers the 4B starter. Review the downloads, local URL, editor files
   and startup choice. **Nothing is applied until you answer `y` to the final preview.**
2. **VS Code:** reload the window. Run **Chat: Manage Language Models** from the Command Palette.
   Open the **LocalCoderAgent** group menu and choose **Update API Key**. Run `lca serve key` in your
   terminal and paste its output into that prompt once, **not** into chat or a settings file. Pick an
   **LCA** model in Chat. For the Copilot harness you may need `chat.agentHost.byokModels.enabled`;
   the Local harness doesn't require that setting. See [VS Code model providers](https://code.visualstudio.com/docs/agent-customization/model-providers).
3. **OpenCode:** restart OpenCode and select **LocalCoderAgent** in `/models`. Its configuration
   references LCA's private key file, so there's no key to paste.
4. Try `Reply with just OK`. If you chose not to start now, run `lca serve start` first.

Setup updates the default VS Code profile's `chatLanguageModels.json` and/or the global
`~/.config/opencode/opencode.json` (prefers an existing `.jsonc`). It leaves other providers and
default model choices alone. For other profiles use `--vscode-config FILE` or `--opencode-config FILE`.
Before replacing an existing file, LCA prints the path to a `.lca-backup-*` copy. To undo, close the
editor and copy the backup over the original, or remove the new LCA group. Run setup again after
adding models or changing ports to refresh the selected editors.

**Optional Windows startup:** the installed copy using the default data folder offers to start the
provider at sign-in. This is off by default. Run `lca setup` again and answer `n` to turn it off.
`lca serve stop` frees memory now without changing the next sign-in.

## Share a model with other apps

```powershell
lca serve starter            # foreground; Ctrl+C stops it
lca serve start starter      # instead, run in the background
lca serve status             # address, warm model and installed model IDs
lca serve key                # show the private local API key only when needed
lca serve stop               # stop the server and release the model
```

Omit `starter` to use your configured model. `lca setup starter --engine cpu --port 8081` is a good
choice if the GPU and default port are busy. Setup saves the provider model, engine, context and port
separately from standalone chat settings. Explicit flags override saved choices; project settings
never configure the provider.
The provider uses installed files only. It keeps **one model warm** until you switch or stop it, with
no idle timeout. Requests wait their turn, including model changes. Ordinary `lca` chats in the same
data home share the running server; closing a chat does not unload it. Stop the server to change its
engine or context settings.

In an OpenAI-compatible client set the base URL to `http://127.0.0.1:8080/v1` (change with `--port`),
use the key from `lca serve key`, and select a model ID from `lca serve status`, e.g. `qwen3.5-4b`.
Use `GET /v1/models` and `POST /v1/chat/completions` with `Authorization: Bearer <key>`. Text, streaming
and tool calls are supported. The `model` field selects an installed model; `local` uses the current one.
The client, not the server, executes and approves tools. The server listens only on this computer and
does not expose the agent's workspace, shell or undo history. Keep the key private and out of source control.
This is a Chat Completions provider, not the Responses API, embeddings, image input or inline autocomplete.
Other apps can still use their own network connections and permissions.

## Project instructions

Put project rules in `AGENTS.md` (or `.lca/rules.md`) in the project root; they are loaded into every session.
`/init` drafts an `AGENTS.md` for you.

## Safety

The agent only touches the folder you start it in (plus any `--add-dir` you pass). Paths that leave it, including
through `..`, symlinks or junctions, are refused or ask you first. Windows special names (`NUL`, `CON`, `file:stream`)
are rejected. Files inside `.git` are never edited directly.

| Mode | Reading | Editing files | Running commands |
|---|---|---|---|
| `ask` (default) | free | asks (you can answer "always for this session") | asks, except a short list of read-only ones such as `git status`, `ls`, `cat` |
| `edit` | free | free | asks |
| `yolo` | free | free | free |

Some commands always ask, even in `yolo`: `git push`, `git reset --hard`, `git clean`, `git rebase` and branch
deletion, recursive deletes, writes to system folders, raw disk writes and recursive `chmod`/`chown`. In `yolo`,
anything outside the workspace is refused rather than asked.

Print mode (`-p`) cannot ask, so in `ask` mode it declines changes. Use `lca -p --mode edit "…"` or `--yolo` to let
it write. `/undo` works on whatever it changed; commands it ran are not undone.

## Models

`lca models` shows what is available, what is installed and what is recommended for your computer.

| Model | Size | For |
|---|---|---|
| `qwen4-35b-a3b` (default when it fits) | ~34 GiB download (4-bit; smaller 3-bit variants too) | needs about 23 GiB of memory (RAM plus GPU) plus room for the context; mixture-of-experts, so only ~3B parameters work per token |
| `qwen3.5-9b` | ~5.6 GiB | 16 GB RAM or a 6-8 GB GPU |
| `qwen3.5-4b` (the "starter") | ~2.7 GiB | small machines, quick tests |
| `qwen3.5-2b` | ~1.2 GiB | very small machines |

```powershell
lca pull [model]             # download (resumable; verified)
lca use <model|auto>         # choose; auto = what is best for this computer
lca import C:\path\model.gguf    # add a GGUF you already have (a file, or a folder of shards)
lca --model hf:owner/repo:Q4_K_M    # run any GGUF from Hugging Face (downloads it first)
lca rm <model>               # delete a downloaded model
```

Aliases: `flagship` / `qwen4`, `starter` / `small`. The context window is sized automatically from the memory
that is free (`--ctx N` overrides). `lca engine status` shows which engine builds are installed and which one is
preferred; `lca doctor` shows the device that will be used. `--engine cuda|vulkan|cpu` forces one.
Chat reuses installed engines before offering a download. Use `lca engine install --engine cuda` to add CUDA.
Common flags work on either side of a command: `lca --offline models` and `lca models --offline` are equivalent.

### Measure speed on your machine

`lca bench [model]` uses only installed files. It measures load time, prompt processing, time to first token,
follow-up cache reuse, new code and rewrite speed, and memory where available. Results go to `logs\bench.jsonl`.
For a short run, use `lca bench starter --runs 1 --decode 128`. `--prompt 8192` tests a longer prompt.

`lca bench [model] --tune` compares normal decoding with n-gram speculation and, on supported models, MTP.
It loads one model at a time, with a 15-second break between runs. This can keep the GPU busy; Ctrl+C stops it.
It saves a local choice for this model, engine, hardware and context size. Speculation must beat the baseline by
at least 5% for equal amounts of writing and rewriting. Use `--spec none|ngram|mtp` instead to measure just one
mode without changing the saved choice.

`lca eval [model] --effort off` runs six short coding exercises with the actual agent in temporary folders.
It checks Go syntax and expected source changes, JSON values, a read-only diagnosis, a check/fix/recheck
cycle and byte-for-byte undo. It never executes generated code or shell commands. These are narrow regression
checks, not a general quality score: a different but valid implementation can fail a source comparison.

## Offline, portable and bundled

- `--offline` (or `lca config set offline true`) prevents lca from downloading anything. Inference uses loopback.
  Shell commands still run with your account's normal permissions and network access, so review approvals.
- `lca doctor --audit [--model starter]` runs a short offline inference with installed files and checks four TCP
  snapshots for lca and its engine. It fails on a non-local endpoint or an inconclusive sample. It uses Windows
  `netstat` or `lsof` on Linux/macOS. Sampling cannot rule out short connections between checks or detect UDP.
- **Portable:** create an empty file `lca.portable` next to `lca.exe` and all data lives in a `data\` folder beside it.
- **Bundle for another computer:**

  ```powershell
  lca bundle [model] --zip      # or --out D:\folder
  ```

  produces a folder (or zip) with `lca.exe`, installed engines, the model, `README.txt`, `LICENSE` and
  `THIRD_PARTY.md`. Check redistribution terms before sharing. Unpack it anywhere on a
  computer with no internet and run `lca.exe`; it starts in portable, offline mode. A bundle with the default
  model is large (tens of GiB); `lca bundle qwen3.5-4b` is about 3.7 GiB.

## Settings

`lca config list | get <key> | set <key> <value>`. Order of precedence: flags, then `LCA_<KEY>` environment
variables, then a project `.lca\config.json`, then your user config, then defaults.

| Key | Meaning | Default |
|---|---|---|
| `model` | model id, `auto`, `hf:…` or a `.gguf` path | `auto` |
| `engine` | `auto`, `cuda`, `vulkan`, `cpu` | `auto` |
| `ctx` | context tokens (`0` = automatic) | `0` |
| `effort` | `off`, `low`, `high`, `xhigh` | `high` |
| `spec` | speculative decoding: `auto` uses local tuning, `none` disables it, `ngram` or `mtp` forces a mode where supported | `auto` |
| `mode` | `ask`, `edit`, `yolo` | `ask` |
| `max_tool_calls` | cap on tool calls per request | `60` |
| `offline` | refuse network access | `false` |
| `models_dir` | keep models somewhere else (also `LCA_MODELS_DIR`) | inside the data folder |
| `no_color` | plain output | `false` |

Where things live (Windows): data in `%LOCALAPPDATA%\LocalCoderAgent` (`engine\`, `models\`, `sessions\`,
`logs\`, `cache\`, `provider\`) and settings in `%APPDATA%\LocalCoderAgent\config.json`. `LCA_HOME` or
`--home` moves the LCA data and settings, not editor profiles.

## Troubleshooting

- `lca doctor` prints your hardware, where data is stored, the engine and device it will use, the recommended and
  installed models, and your settings.
- **Editor cannot connect:** run `lca serve status`. Check that the URL matches, that you're using a local
  session on the same computer, and that the provider has started. For a 401 in VS Code, repeat **Update API Key**.
  If a model loaded with less context than expected, rerun `lca setup` while it's warm to refresh its limits.
  Startup details are in `logs\provider.log`.
- **The engine exited:** your next interactive request reloads the model with the conversation intact. A turn
  that stopped partway through is never replayed automatically. Check `/diff` before retrying.
- **Sharing a GPU:** `lca doctor` shows the selected device. If `nvidia-smi` reports less free memory than
  the engine, lca increases the engine's memory margin by the difference. In automatic mode it skips an
  NVIDIA GPU with 1 GiB or less available. This checks memory, not how busy the GPU is. To leave it free
  for another app, use `lca --engine cpu --model starter --effort off`.
- **Loading is stuck:** Ctrl+C cancels startup. If the engine still isn't ready after five minutes, lca
  stops it and shows the log path. Try a smaller model or context (`--model starter --ctx 8192`).
- **Antivirus quarantines `llama-server.exe`:** it is an unsigned open-source binary; add the `engine\` folder of
  the data folder to your exclusions.
- **A download was interrupted:** run the same command again; it resumes and re-verifies.
- **Logs:** `--verbose` prints details; engine logs are in the `logs\` folder.

## Uninstall

```powershell
lca serve stop           # if the shared provider is running
lca uninstall            # removes lca and its PATH entry; keeps downloaded models and settings
lca uninstall --purge    # also deletes the engine, models, sessions and settings (shows sizes, asks first)
```

Uninstall removes the matching LCA sign-in entry. Editor settings and backups are left in place.
After a purge the local key is gone; remove unused editor groups or rerun setup and update VS Code's key.

## Build and test

On Windows the build script downloads a portable Go toolchain if needed. After building,
run `.\dist\lca.exe install` to install the local build.

```powershell
powershell -ExecutionPolicy Bypass -File .\scripts\build.ps1    # vet, test, build dist\lca.exe (-Cross: other platforms, -Zip: release zip)
go test ./...                        # if Go 1.26+ is installed
```

CI runs vet, tests and a build on Windows and Linux for every push.

## License

GPL-3.0, see [LICENSE](LICENSE). Third-party components and model licenses are listed in
[THIRD_PARTY.md](THIRD_PARTY.md).
