//go:build linux

package hw

import (
	"bufio"
	"os"
	"path/filepath"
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

// otherGPUs reads PCI vendor ids and (for amdgpu) VRAM size from sysfs.
func otherGPUs(int) []GPU {
	cards, _ := filepath.Glob("/sys/class/drm/card[0-9]/device")
	var gpus []GPU
	for _, c := range cards {
		v, err := os.ReadFile(filepath.Join(c, "vendor"))
		if err != nil {
			continue
		}
		g := GPU{}
		switch strings.TrimSpace(string(v)) {
		case "0x10de":
			g.Vendor, g.Name, g.Discrete = "nvidia", "NVIDIA GPU", true
		case "0x1002":
			g.Vendor, g.Name = "amd", "AMD GPU"
			if b, err := os.ReadFile(filepath.Join(c, "mem_info_vram_total")); err == nil {
				n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
				g.TotalMiB = int(n >> 20)
				g.Discrete = g.TotalMiB >= 2048
			}
		case "0x8086":
			g.Vendor, g.Name = "intel", "Intel GPU"
		default:
			continue
		}
		gpus = append(gpus, g)
	}
	return gpus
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
