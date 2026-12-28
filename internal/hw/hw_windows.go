//go:build windows

package hw

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var nvidiaFallbackPaths = []string{
	`C:\Windows\System32\nvidia-smi.exe`,
	`C:\Program Files\NVIDIA Corporation\NVSMI\nvidia-smi.exe`,
}

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func memory() (totalMiB, freeMiB int) {
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")
	var m memoryStatusEx
	m.Length = uint32(unsafe.Sizeof(m))
	if r, _, _ := proc.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0, 0
	}
	return int(m.TotalPhys >> 20), int(m.AvailPhys >> 20)
}

func cpuName() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DESCRIPTION\System\CentralProcessor\0`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	s, _, err := k.GetStringValue("ProcessorNameString")
	if err != nil {
		return ""
	}
	return trimSpaces(s)
}

// otherGPUs lists display adapters from the registry (names and dedicated memory). Win32_VideoController
// is avoided because it reports 4 GB for any larger card.
func otherGPUs(ramMiB int) []GPU {
	const classKey = `SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}`
	root, err := registry.OpenKey(registry.LOCAL_MACHINE, classKey, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil
	}
	defer root.Close()
	names, _ := root.ReadSubKeyNames(-1)
	var gpus []GPU
	for _, n := range names {
		if len(n) != 4 {
			continue
		}
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, classKey+`\`+n, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		desc, _, derr := k.GetStringValue("DriverDesc")
		var memBytes uint64
		if v, _, err := k.GetIntegerValue("HardwareInformation.qwMemorySize"); err == nil {
			memBytes = v
		} else if b, _, err := k.GetBinaryValue("HardwareInformation.qwMemorySize"); err == nil && len(b) >= 8 {
			for i := 7; i >= 0; i-- {
				memBytes = memBytes<<8 | uint64(b[i])
			}
		}
		k.Close()
		if derr != nil || desc == "" {
			continue
		}
		vendor, discrete := Classify(desc)
		gpus = append(gpus, GPU{Name: desc, Vendor: vendor, Discrete: discrete, TotalMiB: int(memBytes >> 20)})
	}
	return gpus
}

// FreeDiskGiB returns free space on the volume holding path (walks up to an existing parent).
func FreeDiskGiB(path string) float64 {
	for p := path; p != ""; {
		if _, err := os.Stat(p); err == nil {
			u, err := windows.UTF16PtrFromString(p)
			if err != nil {
				return 0
			}
			var free, total, totalFree uint64
			if err := windows.GetDiskFreeSpaceEx(u, &free, &total, &totalFree); err != nil {
				return 0
			}
			return float64(free) / (1 << 30)
		}
		parent := parentDir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return 0
}
