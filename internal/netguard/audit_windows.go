package netguard

import (
	"context"
	"os/exec"
	"path/filepath"

	"github.com/sonia4na/LocalCoderAgent/internal/proc"
	"golang.org/x/sys/windows"
)

func tcpRows(ctx context.Context, self, child string) ([]socket, error) {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "netstat.exe"), "-ano")
	proc.Configure(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseNetstat(string(out), self, child), nil
}
