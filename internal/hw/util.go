package hw

import (
	"os"
	"path/filepath"
	"strings"
)

func trimSpaces(s string) string { return strings.Join(strings.Fields(s), " ") }

func parentDir(p string) string { return filepath.Dir(p) }

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
