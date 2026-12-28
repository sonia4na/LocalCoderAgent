package install

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// ExeName is the installed program's file name.
func ExeName() string {
	if runtime.GOOS == "windows" {
		return "lca.exe"
	}
	return "lca"
}

// DefaultDir is where lca installs itself: a per-user folder that needs no administrator rights.
func DefaultDir() (string, error) {
	if runtime.GOOS == "windows" {
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			base = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(base, "Programs", "LocalCoderAgent"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "bin"), nil
}

// OnPath reports whether new terminals will find a program in dir.
func OnPath(dir string) bool { return onPath(dir) }

// Result describes what Install did.
type Result struct {
	Exe       string
	Same      bool // the running copy already is the installed one
	Replaced  bool // an older copy was replaced
	PathAdded bool // the user PATH was changed; only new terminals see it
	OnPath    bool // new terminals will find lca
}

// Install copies the program at src to dir and, when addPath is set, puts dir on the user PATH.
func Install(src, dir string, addPath bool) (Result, error) {
	dest := filepath.Join(dir, ExeName())
	r := Result{Exe: dest}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return r, err
	}
	if a, err := os.Stat(src); err != nil {
		return r, err
	} else if b, err := os.Stat(dest); err == nil && os.SameFile(a, b) {
		r.Same = true
	} else {
		r.Replaced = err == nil
		if err := replaceFile(src, dest); err != nil {
			return r, err
		}
	}
	if addPath {
		added, err := addToUserPath(dir)
		if err != nil {
			return r, fmt.Errorf("installed, but could not update your PATH: %w", err)
		}
		r.PathAdded = added
	}
	r.OnPath = onPath(dir)
	return r, nil
}

// replaceFile copies src over dest without ever leaving a half-written dest. A running program cannot be
// overwritten on Windows but can be renamed, so the old copy is moved aside first.
func replaceFile(src, dest string) error {
	tmp := dest + ".new"
	if err := copyFile(src, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		old := dest + ".old"
		os.Remove(old)
		if err2 := os.Rename(dest, old); err2 != nil {
			os.Remove(tmp)
			return err
		}
		if err2 := os.Rename(tmp, dest); err2 != nil {
			_ = os.Rename(old, dest)
			os.Remove(tmp)
			return err2
		}
	}
	os.Remove(dest + ".old") // fails harmlessly while that copy is still running
	return nil
}

func copyFile(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// UninstallResult describes what Uninstall did.
type UninstallResult struct {
	NotInstalled bool
	PathRemoved  bool
	Leftover     string // a file that could not be deleted yet (it is still running)
}

// Uninstall removes the installed program and its PATH entry. Only lca's own files are deleted, never the
// folder's other contents.
func Uninstall(dir string, removePath bool) (UninstallResult, error) {
	var r UninstallResult
	exe := filepath.Join(dir, ExeName())
	_, statErr := os.Stat(exe)
	r.NotInstalled = errors.Is(statErr, fs.ErrNotExist)
	for _, f := range []string{exe, exe + ".new", exe + ".old"} {
		left, err := removeFile(f)
		if err != nil {
			return r, err
		}
		if left != "" {
			r.Leftover = left
		}
	}
	_ = os.Remove(dir) // only succeeds when it is empty
	if removePath {
		removed, err := removeFromUserPath(dir)
		if err != nil {
			return r, fmt.Errorf("could not update your PATH: %w", err)
		}
		r.PathRemoved = removed
		if removed {
			r.NotInstalled = false
		}
	}
	return r, nil
}
