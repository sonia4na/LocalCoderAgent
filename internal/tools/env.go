package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Recorder is told about every file the agent changes, so changes can be undone later.
type Recorder interface {
	// Before is called before a file is modified or created. path need not exist.
	Before(path string) error
	// After is called once the new content is on disk.
	After(path string)
}

// Env is what tools run against: the workspace and its sandbox rules.
type Env struct {
	Root     string // absolute, symlink-resolved workspace root
	Recorder Recorder
	Todos    *TodoList
	// Shell overrides the command interpreter (tests); empty = platform default.
	Shell []string

	mu    sync.Mutex
	roots []string
}

// ErrOutside is returned for paths outside the workspace and the directories the user allowed.
var ErrOutside = errors.New("path is outside the workspace")

// NewEnv creates an environment for a workspace; extra are additional directories the agent may use.
func NewEnv(root string, extra ...string) (*Env, error) {
	abs, err := canonical(root)
	if err != nil {
		return nil, err
	}
	e := &Env{Root: abs, Todos: &TodoList{}, roots: []string{abs}}
	for _, x := range extra {
		if a, err := canonical(x); err == nil {
			e.roots = append(e.roots, a)
		}
	}
	return e, nil
}

func canonical(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return resolveExisting(abs), nil
}

// resolveExisting resolves symlinks and junctions in the longest existing prefix of p and re-attaches
// the part that does not exist yet, so a path that is about to be created is judged by where it would land.
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	var tail []string
	cur := p
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return r
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// Within reports whether path is root or below it.
func Within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Inside reports whether an absolute path is in the workspace or an allowed directory.
func (e *Env) Inside(abs string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.roots {
		if Within(r, abs) {
			return true
		}
	}
	return false
}

// Grant allows a directory (or file) outside the workspace for the rest of the session.
func (e *Env) Grant(abs string) {
	if c, err := canonical(abs); err == nil {
		abs = c // judged the same way as the paths it will be compared with (short names, links)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.roots = append(e.roots, abs)
}

// Locate turns a path written by the model into an absolute, symlink-resolved path without checking
// whether it is allowed. Relative paths are relative to the workspace.
func (e *Env) Locate(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return e.Root, nil
	}
	if runtime.GOOS == "windows" {
		if err := checkWindowsPath(p); err != nil {
			return "", err
		}
	}
	if strings.HasPrefix(p, "~") && (len(p) == 1 || p[1] == '/' || p[1] == '\\') {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[1:])
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(e.Root, p)
	}
	return resolveExisting(p), nil
}

// Resolve is Locate plus the sandbox check.
func (e *Env) Resolve(p string) (string, error) {
	abs, err := e.Locate(p)
	if err != nil {
		return "", err
	}
	if !e.Inside(abs) {
		return "", fmt.Errorf("%w: %s (use a path inside %s)", ErrOutside, abs, e.Root)
	}
	return abs, nil
}

// Rel shows a path relative to the workspace when it is inside it.
func (e *Env) Rel(abs string) string {
	if Within(e.Root, abs) {
		if rel, err := filepath.Rel(e.Root, abs); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	return abs
}

var windowsDevices = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// checkWindowsPath rejects names that mean something special on Windows: device names, alternate data
// streams, and the \\?\ and \\.\ namespaces.
func checkWindowsPath(p string) error {
	if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`) || strings.HasPrefix(p, `//?/`) || strings.HasPrefix(p, `//./`) {
		return fmt.Errorf("device and extended-length paths are not allowed: %s", p)
	}
	rest := p
	if len(rest) >= 2 && rest[1] == ':' {
		rest = rest[2:]
	}
	if strings.Contains(rest, ":") {
		return fmt.Errorf("a path may not contain ':' (alternate data streams are blocked): %s", p)
	}
	for _, comp := range strings.FieldsFunc(rest, func(r rune) bool { return r == '/' || r == '\\' }) {
		base := strings.ToUpper(comp)
		if i := strings.IndexByte(base, '.'); i >= 0 {
			base = base[:i]
		}
		base = strings.TrimRight(base, " ")
		if windowsDevices[base] {
			return fmt.Errorf("%q is a reserved device name on Windows", comp)
		}
		if comp != "." && comp != ".." && (strings.HasSuffix(comp, ".") || strings.HasSuffix(comp, " ")) {
			return fmt.Errorf("names ending in a dot or a space are not allowed on Windows: %q", comp)
		}
	}
	return nil
}
