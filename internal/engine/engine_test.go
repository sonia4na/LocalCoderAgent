package engine

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/hw"
)

// TestMain doubles as a fake llama-server when LCA_FAKE_ENGINE is set.
func TestMain(m *testing.M) {
	if mode := os.Getenv("LCA_FAKE_ENGINE"); mode != "" {
		os.Exit(fakeEngine(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeEngine(mode string, args []string) int {
	port, ctx := 0, 0
	minimal := true
	for i := 0; i < len(args)-1; i++ {
		switch args[i] {
		case "--port":
			port, _ = strconv.Atoi(args[i+1])
		case "-c":
			ctx, _ = strconv.Atoi(args[i+1])
		}
	}
	for _, a := range args {
		if a == "--moe-cache-fit" {
			minimal = false
		}
	}
	switch mode {
	case "oom-big-ctx":
		if ctx > 40000 {
			fmt.Fprintln(os.Stderr, "ggml_vulkan: Device memory allocation failed: ErrorOutOfDeviceMemory")
			return 1
		}
	case "badflag-unless-minimal":
		if !minimal {
			fmt.Fprintln(os.Stderr, "error: invalid argument: --moe-cache-fit")
			return 1
		}
	case "crash":
		fmt.Fprintln(os.Stderr, "something unexpected")
		return 3
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"status":"ok"}`)) })
	_ = http.ListenAndServe("127.0.0.1:"+strconv.Itoa(port), mux)
	return 0
}

func TestBuildArgsFlagshipAndMinimal(t *testing.T) {
	o := Options{
		ModelPath: "m.gguf", Port: 8123, APIKey: "k", Ctx: 131072, Device: "Vulkan1", Spec: "mtp",
		Caps: Caps{MoE: true, Engram: true, MTP: true}, CacheRAMMiB: 4096, FitTargetMiB: 5106,
	}
	got := " " + strings.Join(BuildArgs(o), " ") + " "
	for _, want := range []string{
		" -m m.gguf ", " --host 127.0.0.1 ", " --port 8123 ", " --api-key k ", " --no-webui ", " --jinja ", " -np 1 ",
		" -c 131072 ", " -dev Vulkan1 ", " --moe-cache-fit ", " --lazy-mode on ", " --load-mode mmap ",
		" --spec-type draft-mtp ", " --cache-ram 4096 ", " --fit-target 5106 ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("args missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, " -ot ") {
		t.Fatal("tensor overrides disable the memory fitter")
	}
	o.Minimal = true
	min := strings.Join(BuildArgs(o), " ")
	for _, bad := range []string{"--moe-cache-fit", "--spec-type", "--lazy-mode", "--cache-ram"} {
		if strings.Contains(min, bad) {
			t.Errorf("minimal args still contain %s", bad)
		}
	}
	if !strings.Contains(min, "-dev Vulkan1") || !strings.Contains(min, "-c 131072") || !strings.Contains(min, "--fit-target 5106") {
		t.Errorf("minimal args lost essentials: %s", min)
	}
}

func TestMTPOnlyWhenModelSupportsIt(t *testing.T) {
	o := Options{ModelPath: "m", Port: 1, APIKey: "k", Spec: "mtp", Caps: Caps{}}
	if strings.Contains(strings.Join(BuildArgs(o), " "), "draft-mtp") {
		t.Fatal("mtp requested for a model without an MTP head")
	}
}

func gpu(vendor string, maj, min int) hw.GPU {
	return hw.GPU{Name: vendor, Vendor: vendor, Discrete: true, FreeMiB: 4000, CUDAMajor: maj, CUDAMinor: min}
}

func ids(vs []Variant) string {
	var s []string
	for _, v := range vs {
		s = append(s, v.ID)
	}
	return strings.Join(s, ",")
}

func TestCandidates(t *testing.T) {
	cases := []struct {
		name string
		info hw.Info
		goos string
		want string
		pick string
	}{
		{"nvidia new driver", hw.Info{GPUs: []hw.GPU{gpu("nvidia", 13, 3)}}, "windows", "auto", "cuda-13.5,cuda-12.4,vulkan,cpu"},
		{"nvidia 12.6 driver", hw.Info{GPUs: []hw.GPU{gpu("nvidia", 12, 6)}}, "windows", "auto", "cuda-12.4,vulkan,cpu"},
		{"nvidia old driver", hw.Info{GPUs: []hw.GPU{gpu("nvidia", 11, 8)}}, "windows", "auto", "vulkan,cpu"},
		{"amd discrete", hw.Info{GPUs: []hw.GPU{gpu("amd", 0, 0)}}, "windows", "auto", "vulkan,cpu"},
		{"no gpu", hw.Info{}, "windows", "auto", "cpu"},
		{"forced vulkan", hw.Info{GPUs: []hw.GPU{gpu("nvidia", 13, 3)}}, "windows", "vulkan", "vulkan"},
		{"linux cuda 13", hw.Info{GPUs: []hw.GPU{gpu("nvidia", 13, 0)}}, "linux", "auto", "cuda-13.5,cuda-12.8,vulkan,cpu"},
		{"mac", hw.Info{}, "darwin", "auto", "metal"},
	}
	for _, tc := range cases {
		arch := "amd64"
		if tc.goos == "darwin" {
			arch = "arm64"
		}
		got, err := candidatesFor(tc.goos, arch, tc.info, tc.want)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if ids(got) != tc.pick {
			t.Errorf("%s: got %s want %s", tc.name, ids(got), tc.pick)
		}
	}
}

func TestEveryVariantHasDigestAndSize(t *testing.T) {
	for tg, vs := range table {
		for id, v := range vs {
			if v.ID != id || len(v.Archives) == 0 {
				t.Errorf("%v/%s malformed", tg, id)
			}
			for _, a := range v.Archives {
				if len(a.SHA256) != 64 || a.Size <= 0 || !strings.Contains(a.Name, "b13735") && !strings.HasPrefix(a.Name, "cudart") {
					t.Errorf("%v/%s archive %s malformed", tg, id, a.Name)
				}
			}
		}
	}
}

func TestPickDevice(t *testing.T) {
	devs := hw.ParseEngineDevices("  Vulkan0: AMD Radeon(TM) Graphics (32570 MiB, 30941 MiB free)\n  Vulkan1: NVIDIA GeForce RTX 3070 (8017 MiB, 7249 MiB free)\n")
	if dev := PickDevice(devs, hw.Info{}, "auto"); dev.ID != "Vulkan1" || dev.FitTargetMiB != 0 {
		t.Fatalf("picked %#v", dev)
	}
	igpu := hw.ParseEngineDevices("  Vulkan0: AMD Radeon(TM) Graphics (32570 MiB, 30941 MiB free)\n")
	if dev := PickDevice(igpu, hw.Info{}, "auto"); dev.ID != "none" || dev.LowVRAM {
		t.Fatalf("iGPU-only should give CPU, got %#v", dev)
	}
}

func TestSharedGPUHeadroom(t *testing.T) {
	devs := []hw.EngineDevice{{ID: "CUDA0", Name: "NVIDIA GeForce", FreeMiB: 7113}}
	info := hw.Info{GPUs: hw.ParseNvidiaSMI("NVIDIA GeForce, 8192, 3031, 610.88")}
	dev := PickDevice(devs, info, "auto")
	if dev.ID != "CUDA0" || devs[0].FreeMiB-dev.FitTargetMiB != 3031-1024 {
		t.Fatalf("wrong budget for shared GPU: %#v", dev)
	}
	info.GPUs[0].FreeMiB = 1024
	if dev := PickDevice(devs, info, "auto"); dev.ID != "none" || !dev.LowVRAM {
		t.Fatalf("expected automatic CPU fallback, got %#v", dev)
	}
	if dev := PickDevice(devs, info, "cuda"); dev.ID != "CUDA0" {
		t.Fatalf("explicit backend ignored: %#v", dev)
	}
	devs = append(devs, hw.EngineDevice{ID: "CUDA1", Name: "NVIDIA Quadro", FreeMiB: 4096})
	if dev := PickDevice(devs, info, "auto"); dev.ID != "CUDA1" || dev.LowVRAM || dev.FitTargetMiB != 0 {
		t.Fatalf("second GPU should remain available: %#v", dev)
	}
}

func TestClassify(t *testing.T) {
	cases := map[string]FailKind{
		"ggml_backend_cuda_buffer_type_alloc_buffer: allocating 20000 MiB on device 0: cudaMalloc failed: out of memory": FailOOM,
		"llama_model_load: error loading model: unknown model architecture: 'qwen9'":                                     FailArch,
		"error: invalid argument: --foo":   FailBadFlag,
		"couldn't bind HTTP server socket": FailPort,
		"all good":                         FailUnknown,
	}
	for in, want := range cases {
		if got, _ := Classify(in); got != want {
			t.Errorf("%q => %v want %v", in, got, want)
		}
	}
}

func zipOf(t *testing.T, files map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.zip")
	f, _ := os.Create(p)
	zw := zip.NewWriter(f)
	for n, c := range files {
		w, _ := zw.Create(n)
		w.Write([]byte(c))
	}
	zw.Close()
	f.Close()
	return p
}

func TestExtractZipStripsWrapperAndBlocksTraversal(t *testing.T) {
	dest := t.TempDir()
	if err := Extract(zipOf(t, map[string]string{"wrap/llama-server.exe": "x", "wrap/sub/a.dll": "y"}), dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "llama-server.exe")); err != nil {
		t.Fatalf("wrapper not stripped: %v", err)
	}
	flat := t.TempDir()
	if err := Extract(zipOf(t, map[string]string{"llama-server.exe": "x", "a.dll": "y"}), flat); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(flat, "a.dll")); err != nil {
		t.Fatal(err)
	}
	evil := t.TempDir()
	_ = Extract(zipOf(t, map[string]string{"../../evil.txt": "x", "ok.txt": "y"}), filepath.Join(evil, "d"))
	if _, err := os.Stat(filepath.Join(evil, "evil.txt")); err == nil {
		t.Fatal("path traversal succeeded")
	}
}

func TestExtractTarGz(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	f, _ := os.Create(p)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for n, c := range map[string]string{"llama-b1/llama-server": "bin", "llama-b1/libx.so": "lib"} {
		tw.WriteHeader(&tar.Header{Name: n, Mode: 0o755, Size: int64(len(c)), Typeflag: tar.TypeReg})
		tw.Write([]byte(c))
	}
	tw.Close()
	gz.Close()
	f.Close()
	dest := t.TempDir()
	if err := Extract(p, dest); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "llama-server")); err != nil || string(b) != "bin" {
		t.Fatalf("tar extract failed: %v %q", err, b)
	}
}

func fakeExe(t *testing.T, mode string) string {
	t.Setenv("LCA_FAKE_ENGINE", mode)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestStartWaitsForHealthAndStops(t *testing.T) {
	exe := fakeExe(t, "ok")
	s, err := Start(context.Background(), exe, Options{ModelPath: "m"}, filepath.Join(t.TempDir(), "e.log"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Healthy(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	select {
	case <-s.Exited():
	case <-time.After(5 * time.Second):
		t.Fatal("engine still running after Stop")
	}
}

func TestReadinessTimeoutAndCancellation(t *testing.T) {
	s := &Server{LogPath: "engine.log", exited: make(chan struct{})}
	err := s.waitReady(t.Context(), 10*time.Millisecond, nil)
	if se, ok := err.(*StartError); !ok || se.Kind != FailTimeout || se.LogPath != s.LogPath {
		t.Fatalf("stalled engine: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.waitReady(ctx, time.Minute, nil); err != context.Canceled {
		t.Fatalf("user cancellation: %v", err)
	}
}

func TestStartReportsOOM(t *testing.T) {
	exe := fakeExe(t, "oom-big-ctx")
	_, err := Start(context.Background(), exe, Options{ModelPath: "m", Ctx: 131072}, filepath.Join(t.TempDir(), "e.log"), nil)
	se, ok := err.(*StartError)
	if !ok || se.Kind != FailOOM {
		t.Fatalf("err = %#v", err)
	}
}

func TestFallbackHalvesContextOnOOM(t *testing.T) {
	exe := fakeExe(t, "oom-big-ctx")
	var notes []string
	s, used, err := StartWithFallback(context.Background(), exe, Options{ModelPath: "m", Ctx: 131072}, filepath.Join(t.TempDir(), "e.log"), nil,
		func(m string) { notes = append(notes, m) })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if used.Ctx != 32768 || len(notes) != 2 {
		t.Fatalf("ctx=%d notes=%v", used.Ctx, notes)
	}
}

func TestFallbackDropsOptionalFlags(t *testing.T) {
	exe := fakeExe(t, "badflag-unless-minimal")
	s, used, err := StartWithFallback(context.Background(), exe, Options{ModelPath: "m", Ctx: 65536, Caps: Caps{MoE: true}}, filepath.Join(t.TempDir(), "e.log"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if !used.Minimal {
		t.Fatal("expected minimal flags")
	}
}

func TestUnknownCrashIsNotRetried(t *testing.T) {
	exe := fakeExe(t, "crash")
	_, _, err := StartWithFallback(context.Background(), exe, Options{ModelPath: "m"}, filepath.Join(t.TempDir(), "e.log"), nil, nil)
	if err == nil {
		t.Fatal("expected error")
	}
}
