package install

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPathEntries(t *testing.T) {
	const dir = `C:\Users\me\AppData\Local\Programs\LocalCoderAgent`
	list := `C:\Windows;%USERPROFILE%\bin`

	added, changed := AddEntry(list, dir)
	if !changed || added != list+";"+dir {
		t.Fatalf("AddEntry = %q, %v", added, changed)
	}
	if again, changed := AddEntry(added, dir+`\`); changed || again != added {
		t.Fatalf("adding an entry that differs only by a trailing slash must be a no-op, got %q", again)
	}
	if again, changed := AddEntry(added, "c:/users/ME/appdata/local/programs/localcoderagent"); changed || again != added {
		t.Fatalf("matching must ignore case and slash direction, got %q", again)
	}
	if got, changed := AddEntry("", dir); !changed || got != dir {
		t.Fatalf("AddEntry to an empty PATH = %q", got)
	}
	if got, _ := AddEntry(list+";", dir); got != list+";"+dir {
		t.Fatalf("a trailing separator must not leave an empty entry, got %q", got)
	}

	back, removed := RemoveEntry(added, dir)
	if !removed || back != list {
		t.Fatalf("RemoveEntry = %q, %v (want the original %q)", back, removed, list)
	}
	if same, removed := RemoveEntry(list, dir); removed || same != list {
		t.Fatalf("removing an absent entry must change nothing, got %q", same)
	}
}

func TestInstallAndUninstall(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "download", "lca-new.exe")
	os.MkdirAll(filepath.Dir(src), 0o755)
	os.WriteFile(src, []byte("v1"), 0o755)
	dir := filepath.Join(tmp, "Programs", "LocalCoderAgent")

	r, err := Install(src, dir, false)
	if err != nil || r.Same || r.Replaced {
		t.Fatalf("first install: %+v, %v", r, err)
	}
	if b, _ := os.ReadFile(r.Exe); string(b) != "v1" {
		t.Fatalf("installed file has wrong content %q", b)
	}

	os.WriteFile(src, []byte("v2"), 0o755)
	r, err = Install(src, dir, false)
	if err != nil || !r.Replaced {
		t.Fatalf("update: %+v, %v", r, err)
	}
	if b, _ := os.ReadFile(r.Exe); string(b) != "v2" {
		t.Fatalf("update did not replace the file: %q", b)
	}
	if r, err = Install(r.Exe, dir, false); err != nil || !r.Same {
		t.Fatalf("installing the installed copy onto itself: %+v, %v", r, err)
	}
	if b, _ := os.ReadFile(r.Exe); string(b) != "v2" {
		t.Fatalf("self-install damaged the file: %q", b)
	}

	// Files that are not lca's must survive an uninstall, and so must the folder that holds them.
	other := filepath.Join(dir, "notes.txt")
	os.WriteFile(other, []byte("keep me"), 0o644)
	if _, err := Uninstall(dir, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.Exe); !os.IsNotExist(err) {
		t.Fatalf("lca should be gone: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("uninstall removed a file that is not lca's: %v", err)
	}
	os.Remove(other)
	if u, err := Uninstall(dir, false); err != nil || !u.NotInstalled {
		t.Fatalf("second uninstall: %+v, %v", u, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("an empty install folder should be removed: %v", err)
	}
}
