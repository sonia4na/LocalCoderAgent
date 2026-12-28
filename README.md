# LocalCoderAgent

A coding agent that runs entirely on your own computer: no cloud, no API keys, no telemetry.
One small executable (`lca`) that manages a [llama.cpp](https://github.com/ggml-org/llama.cpp) engine and a
Qwen model chosen for your hardware, then lets you chat with an agent that can read, search, edit and run code in your project.

> **Status: under construction.** The sections below describe what the project is being built to do.

## Build

Requires only PowerShell and an internet connection the first time (a portable Go toolchain is fetched automatically):

```powershell
.\scripts\build.ps1
.\dist\lca.exe version
```

## License

GPL-3.0, see [LICENSE](LICENSE).
