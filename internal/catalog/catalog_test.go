package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sonia4na/LocalCoderAgent/internal/hw"
)

func machine(ramGiB, freeGiB float64, vramMiB int) hw.Info {
	in := hw.Info{RAMTotalMiB: int(ramGiB * 1024), RAMFreeMiB: int(freeGiB * 1024)}
	if vramMiB > 0 {
		in.GPUs = []hw.GPU{{Name: "NVIDIA GeForce", Vendor: "nvidia", Discrete: true, TotalMiB: vramMiB, FreeMiB: vramMiB}}
	}
	return in
}

func TestCatalogIsComplete(t *testing.T) {
	if len(All()) < 7 {
		t.Fatalf("catalog has only %d models", len(All()))
	}
	for _, m := range All() {
		if len(m.Files) == 0 || m.ResidentGiB <= 0 || m.KVKiBPerToken <= 0 || m.CtxDefault <= 0 {
			t.Errorf("%s is incomplete", m.ID)
		}
		for _, f := range m.Files {
			if len(f.SHA256) != 64 || f.Size <= 0 || !strings.HasSuffix(f.Path, ".gguf") {
				t.Errorf("%s: bad file %+v", m.ID, f)
			}
		}
	}
}

func TestFindAliasesAndDefaults(t *testing.T) {
	for spec, want := range map[string]string{
		"flagship":                "qwen4-35b-a3b:UD-Q4_K_XL",
		"qwen4-35b-a3b":           "qwen4-35b-a3b:UD-Q4_K_XL",
		"QWEN4-35B-A3B:ud-iq4_xs": "qwen4-35b-a3b:UD-IQ4_XS",
		"starter":                 "qwen3.5-4b:UD-Q4_K_XL",
		"qwen3.5-9b":              "qwen3.5-9b:UD-Q4_K_XL",
	} {
		m, ok := Find(spec)
		if !ok || m.ID != want {
			t.Errorf("Find(%q) = %q, %v; want %q", spec, m.ID, ok, want)
		}
	}
	if _, ok := Find("gpt-5"); ok {
		t.Error("unknown model found")
	}
}

func TestPickByHardware(t *testing.T) {
	cases := []struct {
		name string
		in   PickInput
		want string
	}{
		{"reference workstation", PickInput{Info: machine(63, 35, 8192)}, "qwen4-35b-a3b:UD-Q4_K_XL"},
		{"32 GiB laptop", PickInput{Info: machine(32, 20, 0)}, "qwen4-35b-a3b:UD-IQ4_XS"},
		{"24 GiB", PickInput{Info: machine(24, 14, 0)}, "qwen3.5-9b:UD-Q4_K_XL"},
		{"16 GiB", PickInput{Info: machine(16, 9, 0)}, "qwen3.5-9b:UD-Q4_K_XL"},
		{"10 GiB", PickInput{Info: machine(10, 6, 0)}, "qwen3.5-4b:UD-Q4_K_XL"},
		{"8 GiB", PickInput{Info: machine(8, 4, 0)}, "qwen3.5-2b:UD-Q4_K_XL"},
		{"4 GiB", PickInput{Info: machine(4, 2, 0)}, "qwen3.5-2b:UD-Q4_K_XL"},
		{"big RAM but tiny disk", PickInput{Info: machine(64, 40, 0), DiskFreeGiB: 20}, "qwen3.5-9b:UD-Q4_K_XL"},
		{"big RAM, installed so disk is irrelevant", PickInput{Info: machine(64, 40, 0), DiskFreeGiB: 20,
			Installed: func(m Model) bool { return m.ID == "qwen4-35b-a3b:UD-Q4_K_XL" }}, "qwen4-35b-a3b:UD-Q4_K_XL"},
		{"plenty of RAM but nearly all in use", PickInput{Info: machine(64, 8, 0)}, "qwen4-35b-a3b:UD-IQ4_XS"},
	}
	for _, tc := range cases {
		d, err := Pick(tc.in)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if d.Model.ID != tc.want {
			t.Errorf("%s: got %s want %s (usable %.1f)", tc.name, d.Model.ID, tc.want, d.Budget.UsableGiB)
		}
	}
}

func TestPickNeverAutoSelectsOptInQuants(t *testing.T) {
	d, _ := Pick(PickInput{Info: machine(256, 200, 24576)})
	if strings.Contains(d.Model.ID, "Q6_K") || strings.Contains(d.Model.ID, "IQ2") {
		t.Fatalf("picked opt-in quant %s", d.Model.ID)
	}
}

func TestPickExplainsEveryRung(t *testing.T) {
	d, _ := Pick(PickInput{Info: machine(16, 9, 0)})
	if len(d.Candidates) < 5 {
		t.Fatalf("candidates: %d", len(d.Candidates))
	}
	for _, c := range d.Candidates {
		if c.Reason == "" {
			t.Errorf("%s has no reason", c.Model.ID)
		}
	}
}

func TestPresentRemainingAndRemove(t *testing.T) {
	root := t.TempDir()
	m := Model{ID: "t:q", Family: "t", Quant: "q", Files: []File{{Path: "a.gguf", Size: 4}, {Path: "b.gguf", Size: 6}}}
	if m.Present(root) || m.RemainingBytes(root) != 10 {
		t.Fatal("empty dir should have everything remaining")
	}
	os.MkdirAll(m.Dir(root), 0o755)
	os.WriteFile(filepath.Join(m.Dir(root), "a.gguf"), []byte("1234"), 0o644)
	os.WriteFile(filepath.Join(m.Dir(root), "b.gguf.part"), []byte("123"), 0o644)
	if m.Present(root) || m.RemainingBytes(root) != 3 {
		t.Fatalf("remaining = %d", m.RemainingBytes(root))
	}
	os.WriteFile(filepath.Join(m.Dir(root), "b.gguf"), []byte("123456"), 0o644)
	if !m.Present(root) {
		t.Fatal("should be present")
	}
	if err := Remove(root, m); err != nil || m.Present(root) {
		t.Fatalf("remove: %v", err)
	}
}

type rewrite struct{ to *url.URL }

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.to.Scheme, r.to.Host
	return http.DefaultTransport.RoundTrip(req)
}

func fakeHF(t *testing.T, handler http.HandlerFunc) *http.Client {
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return &http.Client{Transport: rewrite{u}}
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func TestPullDownloadsVerifiesAndSkipsPresentFiles(t *testing.T) {
	a, b := []byte("first-shard"), []byte("second-shard-data")
	hits := map[string]int{}
	c := fakeHF(t, func(w http.ResponseWriter, r *http.Request) {
		hits[r.URL.Path]++
		switch {
		case strings.HasSuffix(r.URL.Path, "a.gguf"):
			w.Write(a)
		case strings.HasSuffix(r.URL.Path, "b.gguf"):
			w.Write(b)
		default:
			http.NotFound(w, r)
		}
	})
	root := t.TempDir()
	m := Model{ID: "t:q", Family: "t", Quant: "q", Repo: "o/r", Files: []File{
		{Path: "q/a.gguf", Size: int64(len(a)), SHA256: sum(a)},
		{Path: "q/b.gguf", Size: int64(len(b)), SHA256: sum(b)},
	}}
	os.MkdirAll(m.Dir(root), 0o755)
	os.WriteFile(m.FilePath(root, m.Files[0]), a, 0o644) // already downloaded
	if err := Pull(context.Background(), m, PullOptions{Root: root, Client: c}); err != nil {
		t.Fatal(err)
	}
	if !m.Present(root) {
		t.Fatal("not present after pull")
	}
	if hits["/o/r/resolve/main/q/a.gguf"] != 0 || hits["/o/r/resolve/main/q/b.gguf"] != 1 {
		t.Fatalf("unexpected requests: %v", hits)
	}
}

func TestPullRejectsCorruptFile(t *testing.T) {
	c := fakeHF(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("tampered!!")) })
	root := t.TempDir()
	m := Model{ID: "t:q", Family: "t", Quant: "q", Repo: "o/r", Files: []File{{Path: "x.gguf", Size: 10, SHA256: sum([]byte("0123456789"))}}}
	err := Pull(context.Background(), m, PullOptions{Root: root, Client: c})
	if err == nil || m.Present(root) {
		t.Fatalf("corrupt download accepted: %v", err)
	}
}

func TestResolveHF(t *testing.T) {
	c := fakeHF(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/models/o/r/tree/main":
			fmt.Fprint(w, `[{"type":"file","path":"r-Q4_K_M.gguf","lfs":{"oid":"aa","size":100}},
			 {"type":"file","path":"r-Q8_0.gguf","lfs":{"oid":"bb","size":200}},
			 {"type":"file","path":"mmproj-F16.gguf","lfs":{"oid":"cc","size":5}},
			 {"type":"directory","path":"BF16"}]`)
		case "/api/models/o/r/tree/main/BF16":
			fmt.Fprint(w, `[{"type":"file","path":"BF16/r-BF16-00001-of-00002.gguf","lfs":{"oid":"d1","size":9}},
			 {"type":"file","path":"BF16/r-BF16-00002-of-00002.gguf","lfs":{"oid":"d2","size":8}}]`)
		default:
			http.NotFound(w, r)
		}
	})
	m, err := ResolveHF(context.Background(), c, "hf:o/r:Q4_K_M")
	if err != nil || len(m.Files) != 1 || m.Files[0].Path != "r-Q4_K_M.gguf" || m.Files[0].SHA256 != "aa" {
		t.Fatalf("single file: %+v %v", m, err)
	}
	m, err = ResolveHF(context.Background(), c, "hf:o/r:BF16")
	if err != nil || len(m.Files) != 2 || m.Files[0].Path != "BF16/r-BF16-00001-of-00002.gguf" {
		t.Fatalf("sharded dir: %+v %v", m, err)
	}
	if _, err := ResolveHF(context.Background(), c, "hf:o/r"); err == nil || !strings.Contains(err.Error(), "Q4_K_M") {
		t.Fatalf("missing quant should list options: %v", err)
	}
	if _, err := ResolveHF(context.Background(), c, "hf:o/r:Q9"); err == nil {
		t.Fatal("unknown quant accepted")
	}
	if _, err := ResolveHF(context.Background(), c, "hf:o/missing:Q4"); err == nil {
		t.Fatal("missing repo accepted")
	}
}

func TestResolveSpecs(t *testing.T) {
	root := t.TempDir()
	if m, err := Resolve(root, "starter"); err != nil || m.Family != "qwen3.5-4b" {
		t.Fatalf("alias: %v %v", m.ID, err)
	}
	gguf := filepath.Join(root, "my-model.gguf")
	os.WriteFile(gguf, []byte("x"), 0o644)
	if m, err := Resolve(root, gguf); err != nil || m.MainPath(root) != gguf {
		t.Fatalf("path: %v %v", m.ID, err)
	}
	if _, err := Resolve(root, "hf:o/r:Q4"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("unpulled hf model: %v", err)
	}
	if _, err := Resolve(root, "nope"); err == nil {
		t.Fatal("unknown accepted")
	}
	d := filepath.Join(root, customFamily("o/r"), "Q4")
	os.MkdirAll(d, 0o755)
	os.WriteFile(filepath.Join(d, "r-Q4.gguf"), []byte("x"), 0o644)
	if m, err := Resolve(root, "hf:o/r:Q4"); err != nil || filepath.Base(m.MainPath(root)) != "r-Q4.gguf" {
		t.Fatalf("pulled hf model: %v", err)
	}
	var found bool
	for _, m := range Installed(root) {
		found = found || strings.HasPrefix(m.ID, "hf:o-r") || m.ID == "hf:o/r:Q4"
	}
	if !found {
		t.Fatalf("Installed missed the custom model: %+v", Installed(root))
	}
}

func TestImportMatchesCatalogAndVerifies(t *testing.T) {
	root, src := t.TempDir(), t.TempDir()
	data := []byte("pretend this is the 4B model")
	orig := models
	defer func() { models = orig }()
	models = []Model{{ID: "t:q", Family: "t", Quant: "q", Files: []File{{Path: "q/t-q.gguf", Size: int64(len(data)), SHA256: sum(data)}}}}

	good := filepath.Join(src, "t-q.gguf")
	os.WriteFile(good, data, 0o644)
	got, err := Import(root, good, nil)
	if err != nil || len(got) != 1 || got[0].ID != "t:q" || !got[0].Present(root) {
		t.Fatalf("import: %+v %v", got, err)
	}

	bad := filepath.Join(t.TempDir(), "t-q.gguf")
	os.WriteFile(bad, []byte("pretend this is the 4B modeX"), 0o644)
	os.RemoveAll(filepath.Join(root, "t"))
	if _, err := Import(root, bad, nil); err == nil {
		t.Fatal("corrupted import accepted")
	}
	if _, err := os.Stat(filepath.Join(root, "t", "q", "t-q.gguf")); err == nil {
		t.Fatal("corrupted file was left in place")
	}

	other := filepath.Join(src, "mine-Q4.gguf")
	os.WriteFile(other, []byte("custom"), 0o644)
	got, err = Import(root, other, nil)
	if err != nil || len(got) != 1 || got[0].Role != "custom" || !strings.Contains(got[0].MainPath(root), "custom") {
		t.Fatalf("custom import: %+v %v", got, err)
	}
	if m, err := Resolve(root, got[0].ID); err != nil || m.MainPath(root) != got[0].MainPath(root) {
		t.Fatalf("an imported model must be selectable by its listed id %q: %v", got[0].ID, err)
	}
}
