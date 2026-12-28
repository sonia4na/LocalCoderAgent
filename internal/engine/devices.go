package engine

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/hw"
	"github.com/sonia4na/LocalCoderAgent/internal/proc"
)

// ListDevices asks the installed engine which compute devices it can use.
func ListDevices(ctx context.Context, exe string) ([]hw.EngineDevice, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--list-devices")
	proc.Configure(cmd)
	out, err := cmd.CombinedOutput()
	devs := hw.ParseEngineDevices(string(out))
	if len(devs) == 0 && err != nil {
		return nil, err
	}
	return devs, nil
}

// Smoke checks that an installed variant actually runs here. GPU variants must expose at least one
// device of their own backend; a CUDA build that cannot load its driver would otherwise silently fall back to the CPU.
func Smoke(ctx context.Context, exe string, v Variant) error {
	if v.Backend == "cpu" {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, "--version")
		proc.Configure(cmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	devs, err := ListDevices(ctx, exe)
	if err != nil {
		return err
	}
	for _, d := range devs {
		if strings.HasPrefix(strings.ToLower(d.ID), v.Backend) {
			return nil
		}
	}
	return fmt.Errorf("no %s device is available", v.Backend)
}

// Device is the selected llama.cpp device and its required memory headroom.
type Device struct {
	ID, Name     string
	FitTargetMiB int
	LowVRAM      bool
}

func (d Device) String() string {
	if d.ID == "none" {
		return "CPU"
	}
	return d.ID
}

// PickDevice chooses the discrete GPU with the most available memory, or "none" for CPU-only.
func PickDevice(devs []hw.EngineDevice, info hw.Info, backend string) Device {
	best := Device{ID: "none"}
	bestFree := -1
	for _, d := range devs {
		if _, discrete := hw.Classify(d.Name); !discrete {
			continue
		}
		if strings.HasPrefix(strings.ToLower(d.ID), "cpu") {
			continue
		}
		// Windows may report a per-process budget well above the physical VRAM still free.
		free, measured := d.FreeMiB, false
		for _, g := range info.GPUs {
			if g.Name == d.Name && g.FreeMeasured {
				free, measured = min(free, g.FreeMiB), true
			}
		}
		if measured && free <= hw.GPUReserveMiB && backend == "auto" {
			if best.ID == "none" {
				best.LowVRAM = true
			}
			continue
		}
		if free > bestFree {
			bestFree = free
			best = Device{ID: d.ID, Name: d.Name}
			if free < d.FreeMiB {
				best.FitTargetMiB = hw.GPUReserveMiB + d.FreeMiB - free
			}
		}
	}
	return best
}
