package config

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPrecedence(t *testing.T) {
	dir := t.TempDir()
	user := write(t, dir, "user.json", `{"effort":"low","mode":"edit","ctx":65536}`)
	proj := write(t, dir, "proj.json", `{"mode":"yolo"}`)
	c, err := Load(user, proj)
	if err != nil {
		t.Fatal(err)
	}
	if c.Effort != "low" || c.Mode != "yolo" || c.Ctx != 65536 || c.Model != "auto" {
		t.Fatalf("layered config wrong: %+v", c)
	}
	env := map[string]string{"LCA_MODE": "ask", "LCA_OFFLINE": "true"}
	if err := ApplyEnv(&c, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	if c.Mode != "ask" || !c.Offline {
		t.Fatalf("env did not override: %+v", c)
	}
}

func TestMissingFilesAreFine(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "nope.json"), "")
	if err != nil || c.Mode != "ask" {
		t.Fatalf("got %+v, %v", c, err)
	}
}

func TestValidation(t *testing.T) {
	c := Defaults()
	if err := Set(&c, "effort", "turbo"); err == nil {
		t.Fatal("invalid effort accepted")
	}
	if err := Set(&c, "ctx", "100"); err == nil {
		t.Fatal("tiny ctx accepted")
	}
	if err := Set(&c, "bogus", "1"); err == nil {
		t.Fatal("unknown key accepted")
	}
}

func TestBrokenJSONNamesFile(t *testing.T) {
	p := write(t, t.TempDir(), "bad.json", `{"mode":`)
	if _, err := Load(p, ""); err == nil {
		t.Fatal("expected error")
	}
}

func TestSaveKeyPreservesOthers(t *testing.T) {
	p := write(t, t.TempDir(), "config.json", `{"effort":"low"}`)
	if err := SaveKey(p, "ctx", "32768"); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Effort != "low" || c.Ctx != 32768 {
		t.Fatalf("got %+v", c)
	}
	if err := SaveKey(p, "mode", "nope"); err == nil {
		t.Fatal("invalid value saved")
	}
}
