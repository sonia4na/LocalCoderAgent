package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/dl"
)

// ErrNotInstalled means a model is known but its files are not on disk.
var ErrNotInstalled = errors.New("model is not installed")

// Present reports whether every file of the model exists with the expected size. Files only reach their
// final name after their checksum has been verified, so size is enough here.
func (m Model) Present(root string) bool {
	if m.Path != "" {
		st, err := os.Stat(m.Path)
		return err == nil && !st.IsDir()
	}
	if len(m.Files) == 0 {
		return false
	}
	for _, f := range m.Files {
		st, err := os.Stat(m.FilePath(root, f))
		if err != nil || st.IsDir() || (f.Size > 0 && st.Size() != f.Size) {
			return false
		}
	}
	return true
}

// RemainingBytes is how much still has to be downloaded, counting partial files.
func (m Model) RemainingBytes(root string) int64 {
	var n int64
	for _, f := range m.Files {
		p := m.FilePath(root, f)
		if st, err := os.Stat(p); err == nil && st.Size() == f.Size {
			continue
		}
		have := int64(0)
		// On Windows directory metadata can lag until the writer closes the file.
		if part, err := os.Open(p + ".part"); err == nil {
			if st, err := part.Stat(); err == nil {
				have = st.Size()
			}
			part.Close()
		}
		n += max(f.Size-have, 0)
	}
	return n
}

// Remove deletes the model's files (and partial downloads).
func Remove(root string, m Model) error {
	if m.Path != "" {
		dir := filepath.Dir(m.Path)
		if rel, err := filepath.Rel(root, dir); err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("%s is a file you supplied; delete it yourself if you no longer need it", m.Path)
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		_ = os.Remove(filepath.Dir(dir))
		return nil
	}
	dir := m.Dir(root)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	// Drop the family directory when it is now empty.
	_ = os.Remove(filepath.Dir(dir))
	return nil
}

var shardRe = regexp.MustCompile(`-(\d{5})-of-(\d{5})\.gguf$`)

// customFamily returns the directory name used for a model pulled from an arbitrary Hugging Face repo.
func customFamily(repo string) string {
	return "hf-" + strings.NewReplacer("/", "-", ":", "-", " ", "-").Replace(strings.ToLower(repo))
}

// FromFile describes a GGUF file the user pointed at.
func FromFile(p string) (Model, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return Model{}, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return Model{}, err
	}
	if st.IsDir() || !strings.EqualFold(filepath.Ext(abs), ".gguf") {
		return Model{}, fmt.Errorf("%s is not a .gguf file", abs)
	}
	return customModel(filepath.Base(abs), "", abs, st.Size()), nil
}

func customModel(name, quant, path string, size int64) Model {
	return Model{
		ID: "file:" + name, Family: "custom", Name: strings.TrimSuffix(name, ".gguf"), Quant: quant, Role: "custom",
		Files:       []File{{Path: name, Size: size}},
		ResidentGiB: float64(size) / (1 << 30), CtxDefault: 32768, CtxNative: 32768, KVKiBPerToken: 24,
		Notes: "Custom model; lca uses conservative defaults for it.", Path: path,
	}
}

// Resolve turns a --model value into a model. "auto" is handled by the caller (see Pick).
// Accepted: a catalog id/family/alias, a path to a .gguf file, or hf:owner/repo:quant for a model that
// has already been pulled.
func Resolve(root, spec string) (Model, error) {
	spec = strings.TrimSpace(spec)
	if strings.HasPrefix(strings.ToLower(spec), "hf:") {
		repo, quant, _ := strings.Cut(spec[3:], ":")
		if strings.Count(repo, "/") != 1 {
			return Model{}, fmt.Errorf("%q is not of the form hf:owner/repo:quant", spec)
		}
		dir := filepath.Join(root, customFamily(repo), quant)
		if p := firstGGUF(dir); p != "" {
			m, err := FromFile(p)
			m.ID, m.Family, m.Quant = spec, customFamily(repo), quant
			return m, err
		}
		return Model{}, fmt.Errorf("%s has not been downloaded yet: run lca pull %s: %w", spec, spec, ErrNotInstalled)
	}
	if m, ok := Find(spec); ok {
		return m, nil
	}
	if st, err := os.Stat(spec); err == nil && !st.IsDir() {
		return FromFile(spec)
	}
	// Imported files are listed as "file:<name>".
	if strings.HasPrefix(strings.ToLower(spec), "file:") {
		for _, m := range Installed(root) {
			if strings.EqualFold(m.ID, spec) {
				return m, nil
			}
		}
	}
	return Model{}, fmt.Errorf("unknown model %q (try: lca models)", spec)
}

// firstGGUF returns the file llama-server should open in dir: the first shard, or the only file.
func firstGGUF(dir string) string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".gguf") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ""
	}
	return filepath.Join(dir, names[0])
}

// Installed lists what is on disk: catalog models that are fully present plus custom models found
// under the models root.
func Installed(root string) []Model {
	var out []Model
	for _, m := range models {
		if m.Present(root) {
			out = append(out, m)
		}
	}
	known := map[string]bool{}
	for _, m := range models {
		known[m.Family] = true
	}
	fams, _ := os.ReadDir(root)
	for _, f := range fams {
		if !f.IsDir() || known[f.Name()] {
			continue
		}
		if f.Name() == "custom" {
			subs, _ := os.ReadDir(filepath.Join(root, "custom"))
			for _, s := range subs {
				if p := firstGGUF(filepath.Join(root, "custom", s.Name())); p != "" {
					if m, err := FromFile(p); err == nil {
						out = append(out, m)
					}
				}
			}
			continue
		}
		if strings.HasPrefix(f.Name(), "hf-") {
			quants, _ := os.ReadDir(filepath.Join(root, f.Name()))
			for _, q := range quants {
				if p := firstGGUF(filepath.Join(root, f.Name(), q.Name())); p != "" {
					if m, err := FromFile(p); err == nil {
						m.ID, m.Family, m.Quant = "hf:"+strings.TrimPrefix(f.Name(), "hf-")+":"+q.Name(), f.Name(), q.Name()
						out = append(out, m)
					}
				}
			}
		}
	}
	return out
}

// Import copies a GGUF file (or every .gguf directly inside a directory) into the models folder.
// Files that match a catalog entry by name and size are verified against its checksum and stored where
// that model is expected; anything else is kept as a custom model. onBytes may be nil.
func Import(root, src string, onBytes func(name string, p dl.Progress)) ([]Model, error) {
	st, err := os.Stat(src)
	if err != nil {
		return nil, err
	}
	var files []string
	if st.IsDir() {
		ents, _ := os.ReadDir(src)
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".gguf") {
				files = append(files, filepath.Join(src, e.Name()))
			}
		}
		if len(files) == 0 {
			return nil, fmt.Errorf("no .gguf files found in %s", src)
		}
	} else {
		files = []string{src}
	}
	seen := map[string]bool{}
	var out []Model
	for _, f := range files {
		m, err := importOne(root, f, onBytes)
		if err != nil {
			return out, err
		}
		if !seen[m.ID] {
			seen[m.ID] = true
			out = append(out, m)
		}
	}
	return out, nil
}

func importOne(root, src string, onBytes func(string, dl.Progress)) (Model, error) {
	st, err := os.Stat(src)
	if err != nil {
		return Model{}, err
	}
	base := filepath.Base(src)
	for _, m := range models {
		for _, f := range m.Files {
			if f.Name() == base && f.Size == st.Size() {
				dest := m.FilePath(root, f)
				if err := copyVerified(src, dest, f.SHA256, onBytes); err != nil {
					return Model{}, fmt.Errorf("%s: %w", base, err)
				}
				return m, nil
			}
		}
	}
	name := strings.TrimSuffix(base, filepath.Ext(base))
	if m := shardRe.ReplaceAllString(base, ""); m != base {
		name = strings.TrimSuffix(m, ".gguf")
	}
	dest := filepath.Join(root, "custom", name, base)
	if err := copyVerified(src, dest, "", onBytes); err != nil {
		return Model{}, fmt.Errorf("%s: %w", base, err)
	}
	return FromFile(firstGGUF(filepath.Dir(dest)))
}

// copyVerified copies src to dest through a .part file and checks the SHA-256 when one is given.
func copyVerified(src, dest, want string, onBytes func(string, dl.Progress)) error {
	if st, err := os.Stat(dest); err == nil {
		if ss, err := os.Stat(src); err == nil && st.Size() == ss.Size() {
			return nil
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, _ := in.Stat()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	part := dest + ".part"
	out, err := os.Create(part)
	if err != nil {
		return err
	}
	h := sha256.New()
	var done int64
	last := time.Now()
	start := last
	buf := make([]byte, 4<<20)
	for {
		n, rerr := in.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			if _, werr := out.Write(buf[:n]); werr != nil {
				out.Close()
				os.Remove(part)
				return werr
			}
			done += int64(n)
			if onBytes != nil && time.Since(last) >= time.Second {
				last = time.Now()
				onBytes(filepath.Base(dest), dl.Progress{Done: done, Total: st.Size(), Rate: float64(done) / time.Since(start).Seconds()})
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			out.Close()
			os.Remove(part)
			return rerr
		}
	}
	if err := out.Close(); err != nil {
		return err
	}
	if want != "" && hex.EncodeToString(h.Sum(nil)) != want {
		os.Remove(part)
		return dl.ErrHashMismatch
	}
	if onBytes != nil {
		onBytes(filepath.Base(dest), dl.Progress{Done: done, Total: st.Size(), Rate: float64(done) / max(time.Since(start).Seconds(), 0.001)})
	}
	return os.Rename(part, dest)
}
