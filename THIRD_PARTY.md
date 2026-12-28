# Third-party software

LocalCoderAgent (`lca`) is licensed under the GNU General Public License v3.0 (see `LICENSE`).
It uses, downloads or can bundle the following. Each keeps its own license.

## Linked into the `lca` binary

| Component | License | Notes |
|---|---|---|
| Go standard library and runtime | BSD-3-Clause | <https://go.dev/LICENSE> |
| [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys) v0.51.0 | BSD-3-Clause | Windows registry, file and console calls |

## Downloaded on first use (not part of the binary)

| Component | License | Source |
|---|---|---|
| [llama.cpp](https://github.com/ggml-org/llama.cpp) build `b13735` (`llama-server` and its libraries) | MIT | `github.com/ggml-org/llama.cpp/releases`, SHA-256 pinned in `lca` |
| NVIDIA CUDA runtime DLLs shipped inside the llama.cpp CUDA zips | NVIDIA CUDA EULA | redistributed by the llama.cpp project; only fetched when an NVIDIA GPU is detected |
| Qwen4-35B-A3B (GGUF by Unsloth) | Apache-2.0 | `huggingface.co/unsloth/Qwen4-35B-A3B-GGUF`, base model `Qwen/Qwen4-35B-A3B` |
| Qwen3.5-9B, 4B, 2B (GGUF by Unsloth) | Apache-2.0 | `huggingface.co/unsloth/Qwen3.5-{9B,4B,2B}-GGUF` |

Model files are never committed to this repository. When you import or pull another model, its license is the
one on its model card; check it before you redistribute a `lca bundle` that contains it.

## Redistributing a bundle

`lca bundle` copies the llama.cpp build and the chosen model into a folder or zip. If you pass that on, you
are redistributing those components, so keep their license terms with it: llama.cpp's MIT notice, the NVIDIA
CUDA notice for the CUDA variants, and the model's license.
