package engine

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/dl"
)

func joinPath(elem ...string) string { return filepath.Join(elem...) }

// ServerExe returns the server executable path inside an install directory.
func ServerExe(dir string) string {
	name := "llama-server"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, name)
}

// Installed reports whether a variant is fully installed.
func Installed(engineRoot string, v Variant) bool {
	st, err := os.Stat(ServerExe(Dir(engineRoot, v)))
	return err == nil && !st.IsDir()
}

// InstallOptions configures Install.
type InstallOptions struct {
	Root      string // engine root (paths.Engine)
	Downloads string // archive cache (paths.Downloads)
	Client    *http.Client
	OnStatus  func(msg string)
	OnBytes   func(archive string, p dl.Progress)
}

// Install downloads (resumably, verified) and extracts a variant. It is a no-op if already installed.
func Install(ctx context.Context, v Variant, o InstallOptions) (string, error) {
	final := Dir(o.Root, v)
	if Installed(o.Root, v) {
		return final, nil
	}
	say := func(s string) {
		if o.OnStatus != nil {
			o.OnStatus(s)
		}
	}
	var archives []string
	for _, a := range v.Archives {
		dest := filepath.Join(o.Downloads, a.Name)
		say("downloading " + a.Name)
		err := dl.Fetch(ctx, dl.Spec{URL: a.URL(), Dest: dest, Size: a.Size, SHA256: a.SHA256}, dl.Options{
			Client: o.Client,
			OnProgress: func(p dl.Progress) {
				if o.OnBytes != nil {
					o.OnBytes(a.Name, p)
				}
			},
		})
		if err != nil {
			return "", fmt.Errorf("%s: %w", a.Name, err)
		}
		archives = append(archives, dest)
	}

	tmp := final + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return "", err
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return "", err
	}
	for _, a := range archives {
		say("extracting " + filepath.Base(a))
		if err := Extract(a, tmp); err != nil {
			os.RemoveAll(tmp)
			return "", fmt.Errorf("extract %s: %w", filepath.Base(a), err)
		}
	}
	if st, err := os.Stat(ServerExe(tmp)); err != nil || st.IsDir() {
		os.RemoveAll(tmp)
		return "", errors.New("archive did not contain the llama-server executable")
	}
	if err := os.RemoveAll(final); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, final); err != nil {
		return "", err
	}
	for _, a := range archives {
		_ = os.Remove(a) // the extracted files are the cache now
	}
	return final, nil
}

// Extract unpacks a .zip or .tar.gz into dest, dropping a single wrapping top-level directory and
// rejecting any entry that would escape dest.
func Extract(archive, dest string) error {
	switch {
	case strings.HasSuffix(archive, ".zip"):
		return extractZip(archive, dest)
	case strings.HasSuffix(archive, ".tar.gz"), strings.HasSuffix(archive, ".tgz"):
		return extractTarGz(archive, dest)
	}
	return fmt.Errorf("unsupported archive type: %s", filepath.Base(archive))
}

func safeJoin(dest, name string) (string, error) {
	name = strings.ReplaceAll(name, `\`, "/")
	clean := path.Clean("/" + name)
	if clean == "/" {
		return "", nil
	}
	target := filepath.Join(dest, filepath.FromSlash(clean))
	rel, err := filepath.Rel(dest, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe path in archive: %q", name)
	}
	return target, nil
}

// commonRoot returns the single top-level directory shared by all names, or "".
func commonRoot(names []string) string {
	root := ""
	for _, n := range names {
		n = strings.TrimPrefix(strings.ReplaceAll(n, `\`, "/"), "./")
		if n == "" {
			continue
		}
		i := strings.Index(n, "/")
		if i < 0 {
			return "" // a file at the top level
		}
		if root == "" {
			root = n[:i]
		} else if root != n[:i] {
			return ""
		}
	}
	return root
}

func strip(name, root string) string {
	name = strings.TrimPrefix(strings.ReplaceAll(name, `\`, "/"), "./")
	if root != "" {
		name = strings.TrimPrefix(name, root+"/")
	}
	return name
}

func extractZip(archive, dest string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	root := commonRoot(names)
	for _, f := range zr.File {
		target, err := safeJoin(dest, strip(f.Name, root))
		if err != nil {
			return err
		}
		if target == "" {
			continue
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := writeEntry(target, f.Open, f.Mode()); err != nil {
			return err
		}
	}
	return nil
}

func extractTarGz(archive, dest string) error {
	// Two passes: the first finds the wrapping directory, the second writes files.
	names, err := tarNames(archive)
	if err != nil {
		return err
	}
	root := commonRoot(names)
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target, err := safeJoin(dest, strip(h.Name, root))
		if err != nil {
			return err
		}
		if target == "" {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := writeEntry(target, func() (io.ReadCloser, error) { return io.NopCloser(tr), nil }, os.FileMode(h.Mode)); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// Keep relative links that stay inside dest (shared-library version aliases).
			linkTarget := filepath.Join(filepath.Dir(target), filepath.FromSlash(h.Linkname))
			if rel, err := filepath.Rel(dest, linkTarget); err != nil || strings.HasPrefix(rel, "..") {
				return fmt.Errorf("unsafe symlink in archive: %q", h.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(h.Linkname, target); err != nil {
				return err
			}
		}
	}
}

func tarNames(archive string) ([]string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return names, nil
		}
		if err != nil {
			return nil, err
		}
		names = append(names, h.Name)
	}
}

func writeEntry(target string, open func() (io.ReadCloser, error), mode os.FileMode) error {
	rc, err := open()
	if err != nil {
		return err
	}
	defer rc.Close()
	perm := os.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, rc); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
