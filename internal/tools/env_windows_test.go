package tools

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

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
