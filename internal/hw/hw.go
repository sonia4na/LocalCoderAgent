// Package hw detects the hardware facts that drive model and engine selection.
package hw

import (
	"context"
	"fmt"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// GPUReserveMiB is llama.cpp's default free-memory target.
const GPUReserveMiB = 1024

// GPU describes one graphics device.
type GPU struct {
	Name         string
	Vendor       string // nvidia | amd | intel | apple | other
	Discrete     bool
	TotalMiB     int
	FreeMiB      int
	FreeMeasured bool // a measured zero is different from an unavailable reading
	Driver       string
	CUDAMajor    int // NVIDIA driver's supported CUDA version (0 if unknown)
	CUDAMinor    int
}

// Info is a snapshot of the machine.
type Info struct {
	OS, Arch    string
	CPUName     string
	Threads     int
	RAMTotalMiB int
	RAMFreeMiB  int
	GPUs        []GPU
}

// Probe gathers hardware facts. It never fails: anything undetectable is left zero.
func Probe(ctx context.Context) Info {
	in := Info{OS: runtime.GOOS, Arch: runtime.GOARCH, Threads: runtime.NumCPU()}
	in.CPUName = cpuName()
	in.RAMTotalMiB, in.RAMFreeMiB = memory()
	in.GPUs = append(in.GPUs, probeNvidia(ctx)...)
	in.GPUs = mergeGPUs(in.GPUs, otherGPUs(in.RAMTotalMiB))
	return in
}

// mergeGPUs adds adapters from the OS list that nvidia-smi did not already report.
func mergeGPUs(have, extra []GPU) []GPU {
	hasNVIDIA := false
	for _, g := range have {
		if g.Vendor == "nvidia" {
			hasNVIDIA = true
		}
	}
	for _, g := range extra {
		if g.Vendor == "nvidia" && hasNVIDIA {
			continue
		}
		have = append(have, g)
	}
	return have
}

// BestGPU returns the discrete GPU with the most free memory, or nil.
func (i Info) BestGPU() *GPU {
	var best *GPU
	for k := range i.GPUs {
		g := &i.GPUs[k]
		if !g.Discrete {
			continue
		}
		if best == nil || g.FreeMiB > best.FreeMiB {
			best = g
		}
	}
	return best
}

// HasNVIDIA reports whether an NVIDIA GPU was found.
func (i Info) HasNVIDIA() bool {
	for _, g := range i.GPUs {
		if g.Vendor == "nvidia" {
			return true
		}
	}
	return false
}

// EngineDevice is a device line printed by `llama-server --list-devices`.
type EngineDevice struct {
	ID       string // e.g. Vulkan1, CUDA0
	Name     string
	TotalMiB int
	FreeMiB  int
}

var deviceLine = regexp.MustCompile(`^\s*([A-Za-z]+\d+):\s*(.+?)\s*\((\d+) MiB,\s*(\d+) MiB free\)\s*$`)

// ParseEngineDevices parses `--list-devices` output.
func ParseEngineDevices(out string) []EngineDevice {
	var devs []EngineDevice
	for _, line := range strings.Split(out, "\n") {
		m := deviceLine.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		total, _ := strconv.Atoi(m[3])
		free, _ := strconv.Atoi(m[4])
		devs = append(devs, EngineDevice{ID: m[1], Name: m[2], TotalMiB: total, FreeMiB: free})
	}
	return devs
}

var (
	integratedName = regexp.MustCompile(`(?i)(radeon\(tm\) graphics|radeon graphics|\buhd\b|iris|intel\(r\) graphics|intel graphics|\bvega \d+\b|microsoft basic|llvmpipe|lavapipe)`)
	discreteAMD    = regexp.MustCompile(`(?i)(radeon (rx|pro|vii)|instinct|firepro)`)
)

// Classify guesses vendor and whether a device is a discrete GPU from its name.
func Classify(name string) (vendor string, discrete bool) {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "nvidia") || strings.Contains(n, "geforce") || strings.Contains(n, "quadro") || strings.Contains(n, "tesla"):
		return "nvidia", true
	case strings.Contains(n, "apple"):
		return "apple", false
	case discreteAMD.MatchString(name):
		return "amd", true
	case strings.Contains(n, "amd") || strings.Contains(n, "radeon"):
		return "amd", !integratedName.MatchString(name)
	case strings.Contains(n, "intel"):
		return "intel", strings.Contains(n, "arc")
	}
	if integratedName.MatchString(name) {
		return "other", false
	}
	return "other", true
}

// String renders a GPU for humans.
func (g GPU) String() string {
	kind := "integrated"
	if g.Discrete {
		kind = "discrete"
	}
	if g.TotalMiB == 0 {
		return fmt.Sprintf("%s (%s)", g.Name, kind)
	}
	return fmt.Sprintf("%s (%s, %.1f GiB, %.1f free)", g.Name, kind, float64(g.TotalMiB)/1024, float64(g.FreeMiB)/1024)
}
