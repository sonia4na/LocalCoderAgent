package proc

import (
	"context"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func sleeper() *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command("powershell", "-NoProfile", "-Command", "Start-Sleep 60")
	}
	return exec.Command("sleep", "60")
}

func TestKillTerminatesChild(t *testing.T) {
	cmd := sleeper()
	Configure(cmd)
	if err := cmd.Start(); err != nil {
		t.Skip("cannot start helper process:", err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	Kill(cmd)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("child still running after Kill")
	}
}
