//go:build !windows

package netguard

import (
	"context"
	"os/exec"
)

func tcpRows(ctx context.Context, self, child string) ([]socket, error) {
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-p", self+","+child, "-iTCP", "-Fpn").Output()
	if err != nil {
		return nil, err
	}
	return parseLsof(string(out)), nil
}
