package hw

import "testing"

func TestParseNvidiaSMI(t *testing.T) {
	g := ParseNvidiaSMI("NVIDIA GeForce RTX 3070, 8192, 3345, 610.88\n")
	if len(g) != 1 || g[0].Name != "NVIDIA GeForce RTX 3070" || g[0].TotalMiB != 8192 || g[0].FreeMiB != 3345 || !g[0].Discrete {
		t.Fatalf("got %+v", g)
	}
	if got := ParseNvidiaSMI("garbage\n\nfoo,bar,baz,qux"); len(got) != 0 {
		t.Fatalf("garbage parsed: %+v", got)
	}
}

func TestParseNvidiaCUDA(t *testing.T) {
	for _, tc := range []struct {
		in         string
		maj, minor int
	}{
		{"| NVIDIA-SMI 610.88  KMD Version: 610.88   CUDA UMD Version: 13.3 |", 13, 3},
		{"| NVIDIA-SMI 535.54   Driver Version: 535.54   CUDA Version: 12.2 |", 12, 2},
		{"nothing here", 0, 0},
	} {
		maj, min := ParseNvidiaCUDA(tc.in)
		if maj != tc.maj || min != tc.minor {
			t.Errorf("%q => %d.%d", tc.in, maj, min)
		}
	}
}

func TestParseEngineDevices(t *testing.T) {
	out := "Available devices:\n  Vulkan0: AMD Radeon(TM) Graphics (32570 MiB, 30941 MiB free)\r\n  Vulkan1: NVIDIA GeForce RTX 3070 (8017 MiB, 7249 MiB free)\n"
	d := ParseEngineDevices(out)
	if len(d) != 2 || d[1].ID != "Vulkan1" || d[1].Name != "NVIDIA GeForce RTX 3070" || d[1].FreeMiB != 7249 {
		t.Fatalf("got %+v", d)
	}
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		name     string
		vendor   string
		discrete bool
	}{
		{"NVIDIA GeForce RTX 3070", "nvidia", true},
		{"AMD Radeon(TM) Graphics", "amd", false},
		{"AMD Radeon RX 7900 XTX", "amd", true},
		{"Intel(R) UHD Graphics 770", "intel", false},
		{"Intel(R) Arc(TM) A770 Graphics", "intel", true},
		{"Apple M3 Max", "apple", false},
		{"llvmpipe (LLVM 17.0.6, 256 bits)", "other", false},
	} {
		v, d := Classify(tc.name)
		if v != tc.vendor || d != tc.discrete {
			t.Errorf("%s => %s,%v want %s,%v", tc.name, v, d, tc.vendor, tc.discrete)
		}
	}
}

func TestBestGPUPicksMostFreeDiscrete(t *testing.T) {
	i := Info{GPUs: []GPU{
		{Name: "igpu", Discrete: false, FreeMiB: 30000},
		{Name: "a", Discrete: true, FreeMiB: 2000},
		{Name: "b", Discrete: true, FreeMiB: 6000},
	}}
	if g := i.BestGPU(); g == nil || g.Name != "b" {
		t.Fatalf("got %+v", g)
	}
}

func TestFreeDiskGiBWalksUp(t *testing.T) {
	if FreeDiskGiB(t.TempDir()+"/does/not/exist/yet") <= 0 {
		t.Fatal("expected positive free space for a path under an existing dir")
	}
}
