package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestResolveLCAHome(t *testing.T) {
	dir := t.TempDir()
	p := Resolve("", env(map[string]string{"LCA_HOME": dir}))
	if p.Home != dir || p.ConfigDir != dir {
		t.Fatalf("home/config = %q/%q, want %q", p.Home, p.ConfigDir, dir)
	}
	if p.Models != filepath.Join(dir, "models") {
		t.Fatalf("models = %q", p.Models)
	}
}

func TestResolvePortable(t *testing.T) {
	exeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(exeDir, PortableMarker), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	p := Resolve(exeDir, env(nil))
	if !p.Portable || p.Home != filepath.Join(exeDir, "data") {
		t.Fatalf("portable resolve = %+v", p)
	}
}

func TestResolveLCAHomeBeatsPortable(t *testing.T) {
	exeDir, home := t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(exeDir, PortableMarker), nil, 0o644)
	p := Resolve(exeDir, env(map[string]string{"LCA_HOME": home}))
	if p.Portable || p.Home != home {
		t.Fatalf("LCA_HOME should win: %+v", p)
	}
}

func TestModelsDirOverride(t *testing.T) {
	dir, models := t.TempDir(), t.TempDir()
	p := Resolve("", env(map[string]string{"LCA_HOME": dir, "LCA_MODELS_DIR": models}))
	if p.Models != models {
		t.Fatalf("models = %q, want %q", p.Models, models)
	}
}

func TestEnsure(t *testing.T) {
	p := Resolve("", env(map[string]string{"LCA_HOME": filepath.Join(t.TempDir(), "x")}))
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(p.Downloads); err != nil || !st.IsDir() {
		t.Fatalf("downloads dir missing: %v", err)
	}
}
