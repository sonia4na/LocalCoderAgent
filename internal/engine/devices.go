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

// PickDevice chooses the `-dev` value: the discrete GPU with the most free memory, or "none" for CPU-only.
// Integrated GPUs are skipped because they share system RAM and are usually slower than the CPU path.
func PickDevice(devs []hw.EngineDevice) (id string, dev hw.EngineDevice) {
	best := -1
	for i, d := range devs {
		if _, discrete := hw.Classify(d.Name); !discrete {
			continue
		}
		if strings.HasPrefix(strings.ToLower(d.ID), "cpu") {
			continue
		}
		if best < 0 || d.FreeMiB > devs[best].FreeMiB {
			best = i
		}
	}
	if best < 0 {
		return "none", hw.EngineDevice{}
	}
	return devs[best].ID, devs[best]
}
