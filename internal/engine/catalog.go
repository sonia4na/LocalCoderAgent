// Package engine installs and runs the pinned llama.cpp server.
package engine

import (
	"fmt"
	"runtime"
	"sort"

	"github.com/sonia4na/LocalCoderAgent/internal/hw"
)

// Build is the pinned llama.cpp release. It is only changed together with a tested lca release.
const Build = "b13735"

const releaseBase = "https://github.com/ggml-org/llama.cpp/releases/download/" + Build + "/"

// Archive is one downloadable file of a variant.
type Archive struct {
	Name   string
	Size   int64
	SHA256 string
}

// URL returns the download location.
func (a Archive) URL() string { return releaseBase + a.Name }

// Variant is a ready-to-run engine flavour (backend).
type Variant struct {
	ID       string    // cuda-13.5 | cuda-12.4 | cuda-12.8 | vulkan | metal | cpu
	Backend  string    // cuda | vulkan | metal | cpu
	Archives []Archive // main archive first, optional CUDA runtime second
}

// DownloadSize is the total bytes to fetch.
func (v Variant) DownloadSize() int64 {
	var n int64
	for _, a := range v.Archives {
		n += a.Size
	}
	return n
}

// Dir is the install directory for this variant under the engine root.
func Dir(engineRoot string, v Variant) string {
	return joinPath(engineRoot, Build, v.ID)
}

type target struct{ os, arch string }

// table lists every shipped variant per platform, in no particular preference order.
var table = map[target]map[string]Variant{
	{"windows", "amd64"}: {
		"cuda-13.5": {ID: "cuda-13.5", Backend: "cuda", Archives: []Archive{
			{"llama-b13735-bin-win-cuda-13.5-x64.zip", 230395258, "c281053887c23a52b7b9e6e637b545e6d866de7eebd1f3d1c8ab54eaa9da48ad"},
			{"cudart-llama-bin-win-cuda-13.5-x64.zip", 426314199, "c2bf4cc202bfbaaa7a0b75f5082457c3811326947bb216059b72839d844e9cba"},
		}},
		"cuda-12.4": {ID: "cuda-12.4", Backend: "cuda", Archives: []Archive{
			{"llama-b13735-bin-win-cuda-12.4-x64.zip", 394057499, "9d54a204222e6483fbf7f3f534f7f68225c7af28720ff88848892b3257e12f47"},
			{"cudart-llama-bin-win-cuda-12.4-x64.zip", 391443627, "8c79a9b226de4b3cacfd1f83d24f962d0773be79f1e7b75c6af4ded7e32ae1d6"},
		}},
		"vulkan": {ID: "vulkan", Backend: "vulkan", Archives: []Archive{
			{"llama-b13735-bin-win-vulkan-x64.zip", 31199813, "846bee5b71f06f9b371939bba1d1abcda13944891eb5d7abe24ca66ba386514e"},
		}},
		"cpu": {ID: "cpu", Backend: "cpu", Archives: []Archive{
			{"llama-b13735-bin-win-cpu-x64.zip", 27794999, "00c6c040dd4937e81dd1a0c9960a2e7c26d6b72eb80c0c69d4c42e1f679c21fc"},
		}},
	},
	{"windows", "arm64"}: {
		"vulkan": {ID: "vulkan", Backend: "vulkan", Archives: []Archive{
			{"llama-b13735-bin-win-vulkan-arm64.zip", 20386225, "d1bcd57587aee779f5307e2bf416f0ddea81d765d3773f4d33ec421268ae63d7"},
		}},
		"cpu": {ID: "cpu", Backend: "cpu", Archives: []Archive{
			{"llama-b13735-bin-win-cpu-arm64.zip", 15614961, "a524589a0ca44e1f4c99a08d9c0070dced51bdf915c4e1d02c38f9050bfedfe7"},
		}},
	},
	{"linux", "amd64"}: {
		"cuda-13.5": {ID: "cuda-13.5", Backend: "cuda", Archives: []Archive{
			{"llama-b13735-bin-ubuntu-cuda-13.5-x64.tar.gz", 228217095, "363de49a49488d70c3f85a66e8470a04b0f91b7d43219ff5fcb6229be1135c78"},
			{"cudart-llama-b13735-bin-ubuntu-cuda-13.5-x64.tar.gz", 444080176, "bcf3837970664a8be5c53f4e11f418fe8081005e821924a817512d0e248b76ff"},
		}},
		"cuda-12.8": {ID: "cuda-12.8", Backend: "cuda", Archives: []Archive{
			{"llama-b13735-bin-ubuntu-cuda-12.8-x64.tar.gz", 245202547, "bd4ce2622f04f70830666ab950cafa612f95a48563fa98e449fd491fb0dee8f3"},
			{"cudart-llama-b13735-bin-ubuntu-cuda-12.8-x64.tar.gz", 594379778, "a1c0c77693bef84a9fba2ca7accec1a8998381a1a02622f18657be0bca5dc351"},
		}},
		"vulkan": {ID: "vulkan", Backend: "vulkan", Archives: []Archive{
			{"llama-b13735-bin-ubuntu-vulkan-x64.tar.gz", 29542191, "348fb8c0149be6f08a0e48d27cea763629a4440f384faddc5a9a401aba7e3a7b"},
		}},
		"cpu": {ID: "cpu", Backend: "cpu", Archives: []Archive{
			{"llama-b13735-bin-ubuntu-x64.tar.gz", 24846639, "225f8bc8050b5a897390e2d686dff5c61603c1f830351d2c2563855ad09f9dd5"},
		}},
	},
	{"linux", "arm64"}: {
		"vulkan": {ID: "vulkan", Backend: "vulkan", Archives: []Archive{
			{"llama-b13735-bin-ubuntu-vulkan-arm64.tar.gz", 24973017, "bafedd1c9b601eeb13e6a980c9c416034451dcdc9beb8ee3a5ea02cd929c529f"},
		}},
		"cpu": {ID: "cpu", Backend: "cpu", Archives: []Archive{
			{"llama-b13735-bin-ubuntu-arm64.tar.gz", 20276449, "1dc76c337e1f57d57fcd62eb429d339a52b83dc3e7acdbc32569e47b4e468261"},
		}},
	},
	{"darwin", "arm64"}: {
		"metal": {ID: "metal", Backend: "metal", Archives: []Archive{
			{"llama-b13735-bin-macos-arm64.tar.gz", 17927272, "2a8e235b089ba4153fda75624be15b431543e180b1824c9f8c4ea7cc7567d578"},
		}},
	},
}

// Lookup returns a variant for this platform by id.
func Lookup(id string) (Variant, bool) { return LookupFor(runtime.GOOS, runtime.GOARCH, id) }

// LookupFor returns a variant for an explicit platform.
func LookupFor(goos, goarch, id string) (Variant, bool) {
	v, ok := table[target{goos, goarch}][id]
	return v, ok
}

// Variants lists the variant ids available on the given platform.
func Variants(goos, goarch string) []string {
	var ids []string
	for id := range table[target{goos, goarch}] {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Candidates returns the variants to try for this machine, best first. want is "auto" or a backend name
// ("cuda", "vulkan", "cpu").
func Candidates(info hw.Info, want string) ([]Variant, error) {
	return candidatesFor(info.OS, info.Arch, info, want)
}

func candidatesFor(goos, goarch string, info hw.Info, want string) ([]Variant, error) {
	t := table[target{goos, goarch}]
	if len(t) == 0 {
		return nil, fmt.Errorf("no prebuilt engine for %s/%s", goos, goarch)
	}
	var order []string
	switch want {
	case "", "auto":
		order = autoOrder(goos, goarch, info)
	case "cuda":
		order = cudaOrder(goos, info, true)
	case "vulkan":
		order = []string{"vulkan"}
	case "cpu":
		order = []string{"cpu"}
	default:
		return nil, fmt.Errorf("unknown engine %q", want)
	}
	var out []Variant
	for _, id := range order {
		if v, ok := t[id]; ok {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("engine %q is not available for %s/%s", want, goos, goarch)
	}
	return out, nil
}

func autoOrder(goos, goarch string, info hw.Info) []string {
	if goos == "darwin" {
		return []string{"metal"}
	}
	var order []string
	if info.HasNVIDIA() {
		order = append(order, cudaOrder(goos, info, false)...)
	}
	// Vulkan covers AMD/Intel discrete GPUs and is the fallback when CUDA fails.
	if info.BestGPU() != nil {
		order = append(order, "vulkan")
	}
	return append(order, "cpu")
}

// cudaOrder picks CUDA builds the installed driver can run. With force, the newest build is returned
// even when the driver version is unknown.
func cudaOrder(goos string, info hw.Info, force bool) []string {
	maj, min := 0, 0
	for _, g := range info.GPUs {
		if g.Vendor == "nvidia" && (g.CUDAMajor > maj || (g.CUDAMajor == maj && g.CUDAMinor > min)) {
			maj, min = g.CUDAMajor, g.CUDAMinor
		}
	}
	older := "cuda-12.4"
	olderMajor, olderMinor := 12, 4
	if goos == "linux" {
		older = "cuda-12.8"
		olderMinor = 8
	}
	switch {
	case maj >= 13:
		return []string{"cuda-13.5", older}
	case maj > olderMajor || (maj == olderMajor && min >= olderMinor):
		return []string{older}
	case force:
		return []string{"cuda-13.5", older}
	}
	return nil
}
