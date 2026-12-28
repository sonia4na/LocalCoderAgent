// Package logx opens a per-run log file and prunes old ones.
package logx

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const keep = 20

// Open creates logs/<prefix>-<timestamp>.log and returns a logger plus a close function.
// If the file cannot be created the logger discards output, so logging never blocks the app.
func Open(dir, prefix string, verbose bool) (*slog.Logger, string, func()) {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	_ = os.MkdirAll(dir, 0o755)
	prune(dir, prefix)
	path := filepath.Join(dir, fmt.Sprintf("%s-%s.log", prefix, time.Now().Format("20060102-150405")))
	f, err := os.Create(path)
	if err != nil {
		return slog.New(slog.NewTextHandler(discard{}, nil)), "", func() {}
	}
	l := slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: level}))
	return l, path, func() { f.Close() }
}

// EnginePath returns a fresh log path for the engine child process.
func EnginePath(dir string) string {
	_ = os.MkdirAll(dir, 0o755)
	prune(dir, "engine")
	return filepath.Join(dir, fmt.Sprintf("engine-%s.log", time.Now().Format("20060102-150405")))
}

func prune(dir, prefix string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), prefix+"-") && strings.HasSuffix(e.Name(), ".log") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for len(names) >= keep {
		_ = os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
