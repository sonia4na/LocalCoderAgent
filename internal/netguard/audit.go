package netguard

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

// CheckLocalTCP samples only this process and the engine it just started.
func CheckLocalTCP(ctx context.Context, enginePID int) error {
	if enginePID <= 0 {
		return errors.New("cannot audit a missing engine")
	}
	self, child := strconv.Itoa(os.Getpid()), strconv.Itoa(enginePID)
	rows, err := tcpRows(ctx, self, child)
	if err != nil {
		return fmt.Errorf("cannot sample TCP sockets: %w", err)
	}
	return checkRows(rows, self, child)
}

type socket struct{ pid, local, remote string }

func checkRows(rows []socket, self, child string) error {
	var clientSeen, engineSeen bool
	for _, r := range rows {
		if r.pid != self && r.pid != child {
			continue
		}
		for i, endpoint := range []string{r.local, r.remote} {
			if i == 1 && endpoint == "" {
				continue // listening socket
			}
			addr, err := netip.ParseAddrPort(endpoint)
			if err != nil {
				return fmt.Errorf("cannot verify TCP endpoint %q for PID %s", endpoint, r.pid)
			}
			if i == 1 && addr.Addr().IsUnspecified() && addr.Port() == 0 {
				continue // Windows netstat's placeholder for a listener
			}
			if !addr.Addr().IsLoopback() {
				return fmt.Errorf("non-loopback TCP socket for PID %s: %s", r.pid, endpoint)
			}
		}
		clientSeen = clientSeen || r.pid == self
		engineSeen = engineSeen || r.pid == child
	}
	if !clientSeen || !engineSeen {
		return errors.New("inconclusive TCP sample: could not observe both lca and its engine")
	}
	return nil
}

func parseNetstat(out string, self, child string) []socket {
	var rows []socket
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) >= 5 && f[0] == "TCP" {
			pid := f[len(f)-1]
			if pid == self || pid == child {
				rows = append(rows, socket{pid, f[1], f[2]})
			}
		}
	}
	return rows
}

func parseLsof(out string) []socket {
	var rows []socket
	var pid string
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "p") {
			pid = line[1:]
		} else if strings.HasPrefix(line, "n") {
			local, remote, _ := strings.Cut(line[1:], "->")
			rows = append(rows, socket{pid, local, remote})
		}
	}
	return rows
}
