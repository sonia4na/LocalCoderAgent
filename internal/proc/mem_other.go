//go:build !windows

package proc

import (
	"os"
	"strconv"
	"strings"
)

// WorkingSetMiB is the resident memory of a process. It returns 0 when it cannot be read (it is only
// available on Linux).
func WorkingSetMiB(pid int) int {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			f := strings.Fields(rest)
			if len(f) > 0 {
				if kb, err := strconv.Atoi(f[0]); err == nil {
					return kb >> 10
				}
			}
		}
	}
	return 0
}
