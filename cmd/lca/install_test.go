package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sonia4na/LocalCoderAgent/internal/paths"
)

func TestWithin(t *testing.T) {
	root := filepath.Join("data", "lca")
	for p, want := range map[string]bool{
		filepath.Join(root, "models"):       true,
		filepath.Join(root, ".hidden", "x"): true,
		root:                                false,
		filepath.Join("data", "other"):      false,
		filepath.Join("data", "lca-models"): false,
		"data":                              false,
	} {
		if got := within(root, p); got != want {
			t.Errorf("within(%q, %q) = %v, want %v", root, p, got, want)
		}
	}
}

func TestPurgeLeavesForeignFilesAndOutsideModels(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	outside := filepath.Join(tmp, "my-models")
	for _, d := range []string{"engine", "cache", "logs", "sessions"} {
		os.MkdirAll(filepath.Join(home, d), 0o755)
	}
	os.MkdirAll(outside, 0o755)
	os.WriteFile(filepath.Join(home, "config.json"), []byte("{}"), 0o644)
	os.WriteFile(filepath.Join(home, "holiday-photos.zip"), []byte("not lca's"), 0o644)
	os.WriteFile(filepath.Join(outside, "big.gguf"), []byte("model"), 0o644)

	p := paths.Resolve("", func(k string) string {
		switch k {
		case "LCA_HOME":
			return home
		case "LCA_MODELS_DIR":
			return outside
		}
		return ""
	})
	got := map[string]bool{}
	for _, tg := range purgeTargets(&app{paths: p}) {
		got[tg.label] = true
	}
	for _, want := range []string{"engine", "cache", "sessions", "logs", "settings"} {
		if !got[want] {
			t.Errorf("%s should be offered for deletion, got %v", want, got)
		}
	}
	if got["models"] {
		t.Error("models stored outside the data folder must never be deleted")
	}
	if len(got) != 5 {
		t.Errorf("only lca's own folders may be listed, got %v", got)
	}
}
