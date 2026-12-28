//go:build darwin

package hw

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

var nvidiaFallbackPaths = []string{}

func sysctl(name string) string {
	out, err := exec.Command("sysctl", "-n", name).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func memory() (totalMiB, freeMiB int) {
	b, _ := strconv.ParseInt(sysctl("hw.memsize"), 10, 64)
	return int(b >> 20), int(b>>20) / 2
}

func cpuName() string { return sysctl("machdep.cpu.brand_string") }

// otherGPUs reports Apple's unified-memory GPU; Metal may use about 75% of RAM.
func otherGPUs(ramMiB int) []GPU {
	return []GPU{{Name: "Apple GPU (Metal)", Vendor: "apple", Discrete: true, TotalMiB: ramMiB * 3 / 4, FreeMiB: ramMiB * 3 / 8}}
}

// FreeDiskGiB returns free space on the volume holding path (walks up to an existing parent).
func FreeDiskGiB(path string) float64 {
	for p := path; p != ""; {
		var st syscall.Statfs_t
		if err := syscall.Statfs(p, &st); err == nil {
			return float64(st.Bavail) * float64(st.Bsize) / (1 << 30)
		}
		parent := parentDir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return 0
}
