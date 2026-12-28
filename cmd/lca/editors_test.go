package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sonia4na/LocalCoderAgent/internal/config"
	"github.com/sonia4na/LocalCoderAgent/internal/engine"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
	"github.com/sonia4na/LocalCoderAgent/internal/paths"
	"github.com/tailscale/hujson"
)

func TestEditorMergePreservesCommentsAndOtherProviders(t *testing.T) {
	const base = "http://127.0.0.1:8181/v1"
	models := []editorModel{{"starter", "Starter", 8192}}
	for _, tc := range []struct {
		vscode                  bool
		original, endpoint, key string
	}{
		{true, `[/* keep */ {"name":"Existing"},]`, "/1/models/0/url", "/1/apiKey"},
		{false, `{/* keep */ "model":"Existing","providers":{"another":{}},}`, "/providers/lca/settings/baseURL", "/providers/lca/settings/apiKey"},
		{false, `{/* keep */ "model":"Existing","provider":{"old":{}},}`, "/provider/lca/options/baseURL", "/provider/lca/options/apiKey"},
	} {
		path := filepath.Join(t.TempDir(), "settings.jsonc")
		if err := os.WriteFile(path, []byte(tc.original), 0o600); err != nil {
			t.Fatal(err)
		}
		change, err := planEditor(path, tc.vscode, base, "key-file", models)
		if err != nil {
			t.Fatal(err)
		}
		if err := change.apply(io.Discard); err != nil {
			t.Fatal(err)
		}
		again, err := planEditor(path, tc.vscode, base, "key-file", models)
		if err != nil || !bytes.Equal(again.after, again.before) {
			t.Fatalf("second setup changed %s: %v", again.after, err)
		}
		if !bytes.Contains(again.after, []byte(`/* keep */ "`)) && !bytes.Contains(again.after, []byte(`/* keep */ {"name":"Existing"}`)) {
			t.Fatalf("lost existing settings: %s", again.after)
		}
		root, err := hujson.Parse(again.after)
		if err != nil {
			t.Fatal(err)
		}
		url, key := base, "{file:key-file}"
		if tc.vscode {
			url += "/chat/completions"
			key = vsKey
		}
		if jsonString(&root, tc.endpoint) != url || jsonString(&root, tc.key) != key {
			t.Fatalf("wrong connection: %s", again.after)
		}
		if !tc.vscode && jsonString(&root, "/model") != "Existing" {
			t.Fatal("changed the OpenCode default model")
		}
		copies, err := filepath.Glob(path + ".lca-backup-*")
		if err != nil || len(copies) != 1 {
			t.Fatal("expected one backup")
		}
		original, err := os.ReadFile(copies[0])
		if err != nil || string(original) != tc.original {
			t.Fatal("backup differs")
		}
	}
}

func TestEditorRefreshKeepsVSCodeSecretReference(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chatLanguageModels.json")
	const ref = "${input:chat.lm.secret.example}"
	models := []editorModel{{"starter", "Starter", 8192}}
	initial, err := planEditor(path, true, "http://127.0.0.1:8080/v1", "", models)
	if err != nil {
		t.Fatal(err)
	}
	profile := bytes.Replace(initial.after, []byte(vsKey), []byte(ref), 1)
	if err := os.WriteFile(path, profile, 0o600); err != nil {
		t.Fatal(err)
	}
	models = append(models, editorModel{"second", "Second", 65536})
	change, err := planEditor(path, true, "http://127.0.0.1:8081/v1", "", models)
	if err != nil {
		t.Fatal(err)
	}
	var groups []struct {
		APIKey string
		Models []struct {
			URL                             string
			MaxInputTokens, MaxOutputTokens int
		}
	}
	if err := json.Unmarshal(change.after, &groups); err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].APIKey != ref || len(groups[0].Models) != 2 {
		t.Fatal("unexpected group after refresh")
	}
	for i, entry := range groups[0].Models {
		if entry.URL != "http://127.0.0.1:8081/v1/chat/completions" || entry.MaxInputTokens+entry.MaxOutputTokens != models[i].window {
			t.Fatalf("stale endpoint or context: %+v", entry)
		}
	}
}

func TestEditorRejectsConflictsAndStalePreview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.json")
	change, err := planEditor(path, false, "local", "key", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"providers":{"lca":{"name":"Someone else"}}}`, `{"providers":{"lca":{"name":"LocalCoderAgent"}}}`, `{"providers":{},"providers":{}}`, `{"providers":`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := planEditor(path, false, "local", "key", nil); err == nil {
			t.Fatal("overwrote conflicting or invalid settings")
		}
		if err := change.apply(io.Discard); err == nil {
			t.Fatal("stale preview applied")
		}
	}
}

func TestSetupRequiresApprovalAndPersistsPrivateDefaults(t *testing.T) {
	tmp := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "LCA_HOME"} {
		t.Setenv(k, tmp)
	}
	for _, k := range []string{"LCA_MODEL", "LCA_MODELS_DIR", "LCA_CTX", "LCA_ENGINE"} {
		t.Setenv(k, "")
	}
	p := paths.Resolve("", os.Getenv)
	cands, err := engine.Candidates(hw.Info{OS: runtime.GOOS, Arch: runtime.GOARCH}, "cpu")
	if err != nil {
		t.Skip("no CPU engine for this target")
	}
	for _, file := range []string{engine.ServerExe(engine.Dir(p.Engine, cands[0])), filepath.Join(p.Models, "custom", "small", "tiny.gguf")} {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	a := &app{paths: p, cfg: config.Defaults(), common: &common{}, out: &out}
	a.cfg.Engine, a.cfg.Offline, a.cfg.Ctx = "cpu", true, 8192
	port, err := engine.FreePort()
	if err != nil {
		t.Fatal(err)
	}
	setup := func(input string) {
		t.Helper()
		if err := setupProvider(t.Context(), a, setupOptions{port: port}, bufio.NewReader(strings.NewReader(input))); err != nil {
			t.Fatal(err)
		}
	}
	setup("y\ny\nn\n")
	if _, err := os.Stat(providerDir(a)); !os.IsNotExist(err) {
		t.Fatal("closed input must decline")
	}
	for _, vscode := range []bool{true, false} {
		path, err := editorPath(vscode)
		if err != nil || !within(tmp, path) {
			t.Fatalf("not an isolated profile: %s %v", path, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("editor changed before approval")
		}
	}
	setup("y\ny\nn\ny\n")
	key, err := providerKey(a, false)
	if err != nil || key == "" || strings.Contains(out.String(), key) {
		t.Fatal("key was missing or shown in the preview")
	}
	for _, vscode := range []bool{true, false} {
		path, _ := editorPath(vscode)
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(data, []byte("tiny.gguf")) || bytes.Contains(data, []byte(key)) {
			t.Fatalf("bad editor settings: %s %v", path, err)
		}
	}
	a.cfg = config.Defaults()
	var saved int
	if err := applyProviderDefaults(a, flag.NewFlagSet("serve", flag.ContinueOnError), &saved); err != nil {
		t.Fatal(err)
	}
	if saved != port || a.cfg.Model != "file:tiny.gguf" || a.cfg.Engine != "cpu" || a.cfg.Ctx != 8192 {
		t.Fatalf("defaults: %d %+v", saved, a.cfg)
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	override := fs.Int("port", defaultPort, "")
	if err := fs.Parse([]string{"--port", "8181", "--model", "starter", "--engine", "auto", "--ctx", "0"}); err != nil {
		t.Fatal(err)
	}
	explicit, err := loadApp(c, fs, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyProviderDefaults(explicit, fs, override); err != nil {
		t.Fatal(err)
	}
	if *override != 8181 || explicit.cfg.Model != "starter" || explicit.cfg.Engine != "auto" || explicit.cfg.Ctx != 0 {
		t.Fatal("saved provider settings overrode explicit flags")
	}
}
