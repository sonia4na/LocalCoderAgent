package main

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/config"
	"github.com/sonia4na/LocalCoderAgent/internal/engine"
	"github.com/sonia4na/LocalCoderAgent/internal/paths"
)

// fakeInstall lays out a data folder with one engine and one imported model.
func fakeInstall(t *testing.T) (*app, string) {
	t.Helper()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	p := paths.Resolve("", func(k string) string {
		if k == "LCA_HOME" {
			return home
		}
		return ""
	})
	id := engine.Variants(runtime.GOOS, runtime.GOARCH)[0]
	v, _ := engine.Lookup(id)
	dir := engine.Dir(p.Engine, v)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(engine.ServerExe(dir), []byte("server"), 0o755)
	os.WriteFile(filepath.Join(dir, "ggml.dll"), []byte("lib"), 0o644)
	mdir := filepath.Join(p.Models, "custom", "mymodel")
	os.MkdirAll(mdir, 0o755)
	os.WriteFile(filepath.Join(mdir, "mymodel.gguf"), []byte("weights"), 0o644)
	exe := filepath.Join(tmp, installedName())
	os.WriteFile(exe, []byte("lca"), 0o755)
	return &app{paths: p, cfg: config.Defaults()}, exe
}

func TestBundleContentsAndPortableRoundTrip(t *testing.T) {
	a, exe := fakeInstall(t)
	m, err := installedModel(a, []string{"file:mymodel.gguf"})
	if err != nil {
		t.Fatal(err)
	}
	items, engines, err := collectBundle(a, m, exe)
	if err != nil {
		t.Fatal(err)
	}
	if len(engines) != 1 {
		t.Fatalf("engines = %v", engines)
	}
	rels := map[string]bool{}
	var total int64
	for _, it := range items {
		rels[it.rel] = true
		total += it.size
	}
	for _, want := range []string{installedName(), "data/models/custom/mymodel/mymodel.gguf"} {
		if !rels[want] {
			t.Errorf("bundle lacks %s; has %v", want, rels)
		}
	}
	extra := map[string][]byte{"data/config.json": []byte(`{"model":"file:mymodel.gguf","offline":true}` + "\n"), paths.PortableMarker: []byte("x")}

	t.Run("folder", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "bundle")
		sink, _ := newDirSink(out)
		if err := writeBundle(context.Background(), sink, items, extra, total, newProgress(io.Discard, nil)); err != nil {
			t.Fatal(err)
		}
		sink.close()

		// The folder must work as a portable install: lca.portable beside the exe selects ./data.
		p := paths.Resolve(out, func(string) string { return "" })
		if !p.Portable || p.Home != filepath.Join(out, "data") {
			t.Fatalf("bundle is not portable: %+v", p)
		}
		got, err := catalog.Resolve(p.Models, "file:mymodel.gguf")
		if err != nil || !got.Present(p.Models) {
			t.Fatalf("the bundled model cannot be found by a fresh lca: %v", err)
		}
		cfg, err := config.Load(p.ConfigFile(), "")
		if err != nil || cfg.Model != "file:mymodel.gguf" || !cfg.Offline {
			t.Fatalf("bundled config = %+v, %v", cfg, err)
		}
		for _, v := range engine.Variants(runtime.GOOS, runtime.GOARCH)[:1] {
			lv, _ := engine.Lookup(v)
			if !engine.Installed(p.Engine, lv) {
				t.Fatal("the bundled engine is not seen as installed")
			}
		}
	})

	t.Run("zip", func(t *testing.T) {
		zp := filepath.Join(t.TempDir(), "b.zip")
		sink, err := newZipSink(zp, "lca-bundle-x")
		if err != nil {
			t.Fatal(err)
		}
		if err := writeBundle(context.Background(), sink, items, extra, total, newProgress(io.Discard, nil)); err != nil {
			t.Fatal(err)
		}
		if err := sink.close(); err != nil {
			t.Fatal(err)
		}
		zr, err := zip.OpenReader(zp)
		if err != nil {
			t.Fatal(err)
		}
		defer zr.Close()
		seen := map[string]bool{}
		for _, f := range zr.File {
			seen[f.Name] = true
			if !strings.HasPrefix(f.Name, "lca-bundle-x/") {
				t.Errorf("%s is not inside the bundle's top folder", f.Name)
			}
			if f.Method != zip.Store {
				t.Errorf("%s is compressed; models should be stored", f.Name)
			}
		}
		for _, want := range []string{"lca-bundle-x/lca.portable", "lca-bundle-x/data/models/custom/mymodel/mymodel.gguf"} {
			if !seen[want] {
				t.Errorf("zip lacks %s", want)
			}
		}
	})
}

func TestBundleNeedsAnInstalledEngineAndModel(t *testing.T) {
	a, exe := fakeInstall(t)
	m, _ := installedModel(a, []string{"file:mymodel.gguf"})
	os.RemoveAll(a.paths.Engine)
	if _, _, err := collectBundle(a, m, exe); err == nil || !strings.Contains(err.Error(), "no engine") {
		t.Fatalf("want a 'no engine' error, got %v", err)
	}
	if _, err := installedModel(a, []string{"qwen3.5-2b"}); err == nil || !strings.Contains(err.Error(), "lca pull") {
		t.Fatalf("a model that is not downloaded must say how to get it, got %v", err)
	}
}

func TestBundleLeavesExistingPartialAlone(t *testing.T) {
	a, _ := fakeInstall(t)
	t.Setenv("LCA_HOME", a.paths.Home)
	t.Setenv("LCA_MODELS_DIR", a.paths.Models)
	for _, zip := range []bool{false, true} {
		out := filepath.Join(t.TempDir(), "my-bundle")
		args := []string{"file:mymodel.gguf", "--out", out}
		sentinel := out + ".partial"
		if zip {
			args = append(args, "--zip")
		} else {
			if err := os.Mkdir(sentinel, 0o700); err != nil {
				t.Fatal(err)
			}
			sentinel = filepath.Join(sentinel, "file")
		}
		if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := cmdBundle(args); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("expected a conflict, got %v", err)
		}
		if got, err := os.ReadFile(sentinel); err != nil || string(got) != "keep" {
			t.Fatalf("existing partial was lost: %q, %v", got, err)
		}
	}
}

func TestBundleCancelsWithinLargeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "weights")
	if err := os.WriteFile(path, make([]byte, 5<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	var copied int64
	err := countingCopy(io.Discard, path, func(n int64) error {
		copied += n
		return context.Canceled
	})
	if !errors.Is(err, context.Canceled) || copied >= 5<<20 {
		t.Fatalf("copied %d bytes; err=%v", copied, err)
	}
}
