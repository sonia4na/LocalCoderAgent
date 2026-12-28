package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestLongWindowsPathAndCRLF(t *testing.T) {
	name := "OneDrive - Example Team/Code Projects/" + strings.Repeat("nested folder/", 20) + "hello world.txt"
	env := newTestEnv(t, map[string]string{name: "first\r\nsecond\r\n"})
	res := run(t, env, "edit_file", map[string]string{
		"path": filepath.FromSlash(name), "old_string": "first\nsecond", "new_string": "first\nupdated",
	})
	if res.IsError || readBack(t, env, name) != "first\r\nupdated\r\n" {
		t.Fatalf("long path edit failed: %+v", res)
	}
}

// CI machines hand out temp folders by their 8.3 names (RUNNER~1); a granted folder must still match the
// long names that resolved paths use.
func TestGrantMatchesLongAndShortNames(t *testing.T) {
	env := newTestEnv(t, nil)
	dir := t.TempDir()
	file := filepath.Join(dir, "o.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	src, _ := windows.UTF16PtrFromString(dir)
	buf := make([]uint16, windows.MAX_PATH)
	n, err := windows.GetShortPathName(src, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		t.Skip("no short names on this volume")
	}
	short := windows.UTF16ToString(buf[:n])
	if short == dir {
		t.Skip("the temp folder has no separate short name")
	}
	env.Grant(short)
	if _, err := env.Resolve(file); err != nil {
		t.Fatalf("granting %s did not allow %s: %v", short, file, err)
	}
}
