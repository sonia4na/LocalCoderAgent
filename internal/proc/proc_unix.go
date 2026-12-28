//go:build !windows

// Package proc supervises child processes so the engine can never outlive lca.
package proc

import (
	"os/exec"
	"syscall"
)

// Configure puts the child in its own process group so it can be killed as a unit.
func Configure(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	configureParentDeath(cmd.SysProcAttr)
}

// Background starts an independent provider, not a parent-bound inference engine.
func Background(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// ContainSelf is a no-op on Unix: children are killed explicitly on exit and via Pdeathsig on Linux.
func ContainSelf() error { return nil }

// Kill terminates a process group.
func Kill(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}
