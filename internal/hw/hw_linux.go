//go:build linux

package hw

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"syscall"
)

var nvidiaFallbackPaths = []string{"/usr/bin/nvidia-smi", "/usr/local/nvidia/bin/nvidia-smi"}

func memory() (totalMiB, freeMiB int) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		kb, _ := strconv.Atoi(fields[1])
		switch fields[0] {
		case "MemTotal:":
			totalMiB = kb / 1024
		case "MemAvailable:":
			freeMiB = kb / 1024
		}
	}
	return totalMiB, freeMiB
}

func cpuName() string {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), ":"); ok && strings.TrimSpace(k) == "model name" {
			return trimSpaces(v)
		}
	}
	return ""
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
