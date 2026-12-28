package hw

import (
	"context"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var nvidiaCUDA = regexp.MustCompile(`CUDA (?:UMD )?Version:\s*(\d+)\.(\d+)`)

// ParseNvidiaSMI parses `nvidia-smi --query-gpu=name,memory.total,memory.free,driver_version --format=csv,noheader,nounits`.
func ParseNvidiaSMI(csv string) []GPU {
	var gpus []GPU
	for _, line := range strings.Split(csv, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) < 4 {
			continue
		}
		total, err1 := strconv.Atoi(strings.TrimSpace(f[1]))
		free, err2 := strconv.Atoi(strings.TrimSpace(f[2]))
		if err1 != nil || err2 != nil {
			continue
		}
		gpus = append(gpus, GPU{
			Name: strings.TrimSpace(f[0]), Vendor: "nvidia", Discrete: true,
			TotalMiB: total, FreeMiB: free, FreeMeasured: true, Driver: strings.TrimSpace(f[3]),
		})
	}
	return gpus
}

// ParseNvidiaCUDA extracts the CUDA version the driver supports from plain `nvidia-smi` output.
func ParseNvidiaCUDA(out string) (major, minor int) {
	m := nvidiaCUDA.FindStringSubmatch(out)
	if m == nil {
		return 0, 0
	}
	major, _ = strconv.Atoi(m[1])
	minor, _ = strconv.Atoi(m[2])
	return major, minor
}

func nvidiaSMIPath() string {
	if p, err := exec.LookPath("nvidia-smi"); err == nil {
		return p
	}
	for _, p := range nvidiaFallbackPaths {
		if fileExists(p) {
			return p
		}
	}
	return ""
}

func probeNvidia(ctx context.Context) []GPU {
	exe := nvidiaSMIPath()
	if exe == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, "--query-gpu=name,memory.total,memory.free,driver_version", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil
	}
	gpus := ParseNvidiaSMI(string(out))
	if plain, err := exec.CommandContext(ctx, exe).Output(); err == nil {
		maj, min := ParseNvidiaCUDA(string(plain))
		for i := range gpus {
			gpus[i].CUDAMajor, gpus[i].CUDAMinor = maj, min
		}
	}
	return gpus
}
