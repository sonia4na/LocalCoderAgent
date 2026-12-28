package engine

import (
	"strconv"
)

// Caps are the model features that unlock optional engine flags.
type Caps struct {
	MoE    bool // mixture-of-experts: let the engine manage an expert cache
	Engram bool // large per-layer embedding table that should stay on disk/RAM, not VRAM
	MTP    bool // multi-token-prediction head usable for speculative decoding
}

// Options is everything needed to launch llama-server.
type Options struct {
	ModelPath    string
	Port         int
	APIKey       string
	Ctx          int    // 0 = engine decides
	Device       string // "" = engine default, "none" = CPU only, otherwise e.g. "Vulkan1"
	Threads      int    // 0 = engine decides
	Spec         string // none | mtp | ngram
	Caps         Caps
	CacheRAMMiB  int // host prompt cache; 0 = engine default
	FitTargetMiB int // free-memory headroom per device kept by --fit; 0 = engine default
	SlotSavePath string
	Minimal      bool // drop optional tuning flags (used when a launch with them failed)
	Extra        []string
}

// BuildArgs produces the llama-server command line.
func BuildArgs(o Options) []string {
	a := []string{
		"-m", o.ModelPath,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(o.Port),
		"--api-key", o.APIKey,
		"--no-webui",
		"--jinja",
		"-np", "1",
		"-fa", "on",
	}
	if o.Ctx > 0 {
		a = append(a, "-c", strconv.Itoa(o.Ctx))
	}
	if o.Device != "" {
		a = append(a, "-dev", o.Device)
	}
	if o.Threads > 0 {
		a = append(a, "-t", strconv.Itoa(o.Threads))
	}
	if o.FitTargetMiB > 0 {
		a = append(a, "--fit-target", strconv.Itoa(o.FitTargetMiB))
	}
	if !o.Minimal {
		if o.Caps.MoE {
			a = append(a, "--moe-cache-fit")
		}
		if o.Caps.Engram {
			// Lazy mmap handles per-layer embeddings. A tensor override disables llama.cpp's memory fitter.
			a = append(a, "--load-mode", "mmap", "--lazy-mode", "on")
		}
		switch {
		case o.Spec == "mtp" && o.Caps.MTP:
			a = append(a, "--spec-type", "draft-mtp", "--spec-draft-n-max", "2")
		case o.Spec == "ngram":
			a = append(a, "--spec-type", "ngram-mod")
		}
		if o.CacheRAMMiB > 0 {
			a = append(a, "--cache-ram", strconv.Itoa(o.CacheRAMMiB))
		}
		if o.SlotSavePath != "" {
			a = append(a, "--slot-save-path", o.SlotSavePath)
		}
	}
	return append(a, o.Extra...)
}
