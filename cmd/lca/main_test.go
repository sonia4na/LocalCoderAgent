package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/config"
	"github.com/sonia4na/LocalCoderAgent/internal/engine"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
)

func TestSetupConsent(t *testing.T) {
	for _, tc := range []struct {
		input string
		full  bool
		want  string
	}{
		{"", true, "no"},
		{"typo\nn\n", true, "no"},
		{"\r\n", true, "yes"},
		{"full\n", true, "full"},
		{"full\nno\n", false, "no"},
	} {
		if got := confirmChoice(strings.NewReader(tc.input), io.Discard, "Start?", true, tc.full); got != tc.want {
			t.Errorf("input %q: got %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestCommonFlagsBeforeCommand(t *testing.T) {
	cmds := map[string]func([]string) error{"doctor": cmdDoctor, "bench": cmdBench}
	got := commandFirst([]string{"--home", "space here", "--offline", "bench", "starter", "--runs", "1"}, cmds)
	want := []string{"bench", "--home", "space here", "--offline", "starter", "--runs", "1"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for _, args := range [][]string{
		{"--offline", "-p", "doctor"}, {"--offline", "--", "bench"}, {"--model", "doctor", "hello"},
		{"--offline", "explain", "bench"}, {"--offline", "doctor this file"},
	} {
		if got := commandFirst(args, cmds); !slices.Equal(got, args) {
			t.Errorf("%q was dispatched as %q", args, got)
		}
	}
}

func TestNearCommand(t *testing.T) {
	cmds := map[string]func([]string) error{"models": nil, "pull": nil, "doctor": nil, "engine": nil, "config": nil}
	for word, want := range map[string]string{
		"modles": "models", "pul": "pull", "doctr": "doctor", "engin": "engine",
		"refactor": "", "explain": "", "fix": "", "--help": "", "two words": "",
	} {
		if got := nearCommand(word, cmds); got != want {
			t.Errorf("nearCommand(%q) = %q, want %q", word, got, want)
		}
	}
}

func TestDecodeText(t *testing.T) {
	u16 := []byte{0xff, 0xfe}
	for _, c := range utf16.Encode([]rune("héllo")) {
		u16 = append(u16, byte(c), byte(c>>8))
	}
	for name, in := range map[string][]byte{
		"utf16": u16,
		"bom":   append([]byte{0xef, 0xbb, 0xbf}, "héllo"...),
		"plain": []byte("héllo"),
	} {
		if got := decodeText(in); got != "héllo" {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

func testModel() catalog.Model {
	return catalog.Model{ID: "fam:q", Family: "fam", Name: "Fam", Quant: "q", Files: []catalog.File{{Path: "x/a.gguf", Size: 1000}}}
}

func TestBenchmarkFlagsExcludePrivateArguments(t *testing.T) {
	args := engine.BuildArgs(engine.Options{ModelPath: "private model.gguf", APIKey: "private-key", Port: 12345, Ctx: 8192, Spec: "ngram"})
	got := strings.Join(visibleArgs(args), " ")
	for _, private := range []string{"private", "127.0.0.1", "12345", "--api-key"} {
		if strings.Contains(got, private) {
			t.Errorf("leaked %s in benchmark flags", private)
		}
	}
	if !strings.Contains(got, "-c 8192") || !strings.Contains(got, "--spec-type ngram-mod") {
		t.Errorf("missing tuning flags: %s", got)
	}
}

func TestRecommendationUsesAvailableGPUOnly(t *testing.T) {
	a := &app{cfg: config.Defaults()}
	a.paths.Models = t.TempDir()
	info := hw.Info{RAMTotalMiB: 16384, RAMFreeMiB: 12000, GPUs: hw.ParseNvidiaSMI("NVIDIA GeForce, 8192, 3072, 610.88")}
	for _, tc := range []struct {
		backend string
		free    int
		wantGiB float64
	}{
		{"auto", 3072, 2},
		{"auto", 1024, 0},
		{"auto", 0, 0},
		{"cpu", 8192, 0},
	} {
		a.cfg.Engine = tc.backend
		info.GPUs[0].FreeMiB = tc.free
		d, err := recommend(a, info)
		if err != nil || d.Budget.VRAMGiB != tc.wantGiB {
			t.Errorf("%s with %d MiB free: budget %+v, err %v", tc.backend, tc.free, d.Budget, err)
		}
	}
}

func TestTuningIsScopedAndExplicitSpecWins(t *testing.T) {
	a := &app{cfg: config.Defaults()}
	a.paths.Cache = t.TempDir()
	h := host{a: a, exe: "cuda"}
	m := testModel()
	if err := os.WriteFile(h.tuningPath(m, 8192), []byte("ngram\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if h.spec(m, 8192) != "ngram" || h.spec(m, 4096) != "none" {
		t.Fatal("tuning must only apply to the measured context")
	}
	a.cfg.Spec = "none"
	if h.spec(m, 8192) != "none" {
		t.Fatal("explicit spec ignored")
	}
	a.cfg.Spec, h.exe = "auto", "cpu"
	if h.spec(m, 8192) != "none" {
		t.Fatal("tuning carried over to another engine")
	}
}

func TestBackgroundNotices(t *testing.T) {
	root := t.TempDir()
	m := testModel()
	if err := os.MkdirAll(m.Dir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	part := m.FilePath(root, m.Files[0]) + ".part"

	b := &bgPull{model: m, root: root, cancel: func() {}, done: make(chan struct{}), intro: "Resuming."}
	if err := os.WriteFile(part, make([]byte, 600), 0o644); err != nil {
		t.Fatal(err)
	}
	b.reported = 0
	got := b.notices()
	if len(got) != 2 || got[0] != "Resuming." || !strings.Contains(got[1], "60%") {
		t.Fatalf("first notices = %q", got)
	}
	if got := b.notices(); len(got) != 0 {
		t.Fatalf("repeated notices = %q", got)
	}

	if err := os.Rename(part, strings.TrimSuffix(part, ".part")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.Dir(root), "a.gguf"), make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	close(b.done)
	if got := b.notices(); len(got) != 1 || !strings.Contains(got[0], "finished downloading") {
		t.Fatalf("finish notices = %q", got)
	}
	if b.stop() != "" {
		t.Fatal("stop after completion should say nothing")
	}
}

func TestBackgroundBusyIsSilent(t *testing.T) {
	b := &bgPull{model: testModel(), root: t.TempDir(), cancel: func() {}, done: make(chan struct{}), quiet: true, told: true}
	close(b.done)
	if got := b.notices(); len(got) != 0 {
		t.Fatalf("notices = %q", got)
	}
	if b.stop() != "" {
		t.Fatal("a download owned by another lca must not print a paused note")
	}
}

func TestNilBackgroundIsSafe(t *testing.T) {
	var b *bgPull
	if b.notices() != nil || b.stop() != "" {
		t.Fatal("nil bgPull must be a no-op")
	}
}
