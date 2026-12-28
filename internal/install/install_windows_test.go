package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestUserPathRoundTrip(t *testing.T) {
	scratch := `Software\LocalCoderAgentTest\Environment`
	oldKey, oldNotify := envKey, notify
	envKey, notify = scratch, func() {}
	t.Cleanup(func() {
		envKey, notify = oldKey, oldNotify
		registry.DeleteKey(registry.CURRENT_USER, scratch)
		registry.DeleteKey(registry.CURRENT_USER, `Software\LocalCoderAgentTest`)
	})

	k, _, err := registry.CreateKey(registry.CURRENT_USER, scratch, registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	const original = `%USERPROFILE%\bin;C:\Tools`
	if err := k.SetExpandStringValue("Path", original); err != nil {
		t.Fatal(err)
	}
	k.Close()

	const dir = `C:\Temp\lca-test-install`
	if changed, err := addToUserPath(dir); err != nil || !changed {
		t.Fatalf("add: %v, %v", changed, err)
	}
	if changed, err := addToUserPath(dir); err != nil || changed {
		t.Fatalf("adding twice must be a no-op: %v, %v", changed, err)
	}
	if !onPath(dir) {
		t.Fatal("onPath should see the new entry")
	}
	got, typ, _ := readUserPath()
	if typ != registry.EXPAND_SZ || got != original+";"+dir {
		t.Fatalf("PATH = %q (type %d); the %%USERPROFILE%% reference must stay unexpanded and the type unchanged", got, typ)
	}
	if changed, err := removeFromUserPath(dir); err != nil || !changed {
		t.Fatalf("remove: %v, %v", changed, err)
	}
	if got, _, _ := readUserPath(); got != original {
		t.Fatalf("PATH after remove = %q, want %q", got, original)
	}
}

func TestRemoveRunningProgram(t *testing.T) {
	system := os.Getenv("SystemRoot")
	if system == "" {
		t.Skip("no SystemRoot")
	}
	dir := t.TempDir()
	copyTo := filepath.Join(dir, "running.exe")
	if err := copyFile(filepath.Join(system, "System32", "PING.EXE"), copyTo); err != nil {
		t.Skip("cannot copy a system program:", err)
	}
	cmd := exec.Command(copyTo, "-n", "20", "127.0.0.1")
	if err := cmd.Start(); err != nil {
		t.Skip("cannot start the copy:", err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

	if err := os.Remove(copyTo); err == nil {
		t.Skip("this Windows version lets running programs be deleted; nothing to test")
	}
	left, err := removeFile(copyTo)
	if err != nil {
		t.Fatalf("removeFile: %v", err)
	}
	if left != "" && !strings.HasSuffix(left, ".old") {
		t.Fatalf("unexpected leftover %q", left)
	}
	if _, err := os.Stat(copyTo); !os.IsNotExist(err) {
		t.Fatalf("the original name must be free afterwards: %v", err)
	}
	t.Logf("leftover: %q (empty means it was unlinked outright)", left)
}
