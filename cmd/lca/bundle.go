package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/sonia4na/LocalCoderAgent"
	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/dl"
	"github.com/sonia4na/LocalCoderAgent/internal/engine"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
	"github.com/sonia4na/LocalCoderAgent/internal/paths"
)

// bundleItem is one file that goes into a bundle.
type bundleItem struct {
	src  string
	rel  string // slash-separated path inside the bundle
	size int64
	mode fs.FileMode
}

func cmdBundle(args []string) error {
	fset := flag.NewFlagSet("bundle", flag.ContinueOnError)
	c := &common{}
	c.register(fset)
	out := fset.String("out", "", "where to write the bundle (default: ./lca-bundle-<model>)")
	asZip := fset.Bool("zip", false, "write one .zip file instead of a folder")
	pos, err := parseArgs(fset, args)
	if err != nil {
		return err
	}
	a, err := newApp(c, fset, false)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New("usage: lca bundle [model] [--out DIR] [--zip]")
	}
	m, err := installedModel(a, pos)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	items, engines, err := collectBundle(a, m, exe)
	if err != nil {
		return err
	}
	var total int64
	for _, it := range items {
		total += it.size
	}

	name := "lca-bundle-" + safeName(m.ID)
	dest := *out
	if dest == "" {
		dest = name
		if *asZip {
			dest += ".zip"
		}
	}
	if dest, err = filepath.Abs(dest); err != nil {
		return err
	}
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("%s already exists; choose another place with --out", dest)
	}
	if free := hw.FreeDiskGiB(filepath.Dir(dest)); free > 0 && free*(1<<30) < float64(total)+(256<<20) {
		return fmt.Errorf("not enough free space for %s in %s (%.1f GiB free)", humanBytes(total), filepath.Dir(dest), free)
	}

	w := a.out
	fmt.Fprintf(w, "Bundling %s with the %s engine (%s, ready to run offline)\n", m.Label(), strings.Join(engines, " + "), humanBytes(total))
	cfg, _ := json.MarshalIndent(map[string]any{"model": m.ID, "offline": true}, "", "  ")
	extra := map[string][]byte{
		"data/config.json": append(cfg, '\n'),
		paths.PortableMarker: []byte("This file makes lca keep all of its data in the data folder beside lca.\n" +
			"Delete it to make lca use the normal per-user folders again.\n"),
		"README.txt": []byte(bundleReadme(m, *asZip)),
	}
	for _, name := range []string{"LICENSE", "THIRD_PARTY.md"} {
		extra[name], err = notices.Files.ReadFile(name)
		if err != nil {
			return err
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	partial := dest + ".partial"
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	var sink bundleSink
	if *asZip {
		sink, err = newZipSink(partial, name)
	} else {
		sink, err = newDirSink(partial)
	}
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists; check for an unfinished bundle or choose a new --out path", partial)
	}
	if err != nil {
		return err
	}
	if err := writeBundle(ctx, sink, items, extra, total, a.progress()); err != nil {
		sink.abort()
		if cleanupErr := os.RemoveAll(partial); cleanupErr != nil {
			return errors.Join(err, cleanupErr)
		}
		if errors.Is(err, context.Canceled) {
			return errors.New("cancelled; nothing was left behind")
		}
		return err
	}
	if err := sink.close(); err != nil {
		return errors.Join(err, os.RemoveAll(partial))
	}
	if err := os.Rename(partial, dest); err != nil {
		return err
	}
	fmt.Fprintf(w, "Done: %s\n", dest)
	if *asZip {
		fmt.Fprintln(w, "Unzip it anywhere (a USB stick works), then run lca inside the folder. It needs no internet.")
	} else {
		fmt.Fprintln(w, "Copy that folder anywhere (a USB stick works), then run lca inside it. It needs no internet.")
	}
	return nil
}

// installedModel picks the model named, otherwise the one lca would run now.
func installedModel(a *app, pos []string) (catalog.Model, error) {
	spec := strings.TrimSpace(a.cfg.Model)
	if len(pos) == 1 {
		spec = pos[0]
	}
	var m catalog.Model
	if spec == "" || isAuto(spec) {
		cm, err := resolveModel(a, hw.Probe(context.Background()))
		if err != nil {
			return m, err
		}
		m = cm.Model
	} else {
		var err error
		if m, err = catalog.Resolve(a.paths.Models, spec); err != nil && !errors.Is(err, catalog.ErrNotInstalled) {
			return m, err
		}
	}
	if !m.Present(a.paths.Models) {
		return m, fmt.Errorf("%s is not downloaded yet. Download it first: lca pull %s", m.Label(), m.ID)
	}
	return m, nil
}

var shardSuffix = regexp.MustCompile(`-\d{5}-of-\d{5}\.gguf$`)

// collectBundle lists every file of a bundle and the names of the engines in it.
func collectBundle(a *app, m catalog.Model, exe string) ([]bundleItem, []string, error) {
	var items []bundleItem
	add := func(src, rel string) error {
		st, err := os.Stat(src)
		if err != nil {
			return err
		}
		items = append(items, bundleItem{src: src, rel: filepath.ToSlash(rel), size: st.Size(), mode: st.Mode().Perm()})
		return nil
	}
	if err := add(exe, installedName()); err != nil {
		return nil, nil, err
	}

	var engines []string
	for _, id := range engine.Variants(runtime.GOOS, runtime.GOARCH) {
		v, ok := engine.Lookup(id)
		if !ok || !engine.Installed(a.paths.Engine, v) {
			continue
		}
		engines = append(engines, id)
		dir := engine.Dir(a.paths.Engine, v)
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			// Follow links (Linux engines ship some): the bundle holds plain files.
			if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(a.paths.Engine, p)
			if err != nil {
				return err
			}
			return add(p, filepath.Join("data", "engine", rel))
		})
		if err != nil {
			return nil, nil, err
		}
	}
	if len(engines) == 0 {
		return nil, nil, errors.New("no engine is installed yet, so there is nothing to bundle. Run lca once first (or: lca engine install)")
	}

	files, err := bundleModelFiles(a.paths.Models, m)
	if err != nil {
		return nil, nil, err
	}
	for rel, src := range files {
		if err := add(src, filepath.Join("data", "models", rel)); err != nil {
			return nil, nil, err
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].rel < items[j].rel })
	return items, engines, nil
}

func installedName() string {
	if runtime.GOOS == "windows" {
		return "lca.exe"
	}
	return "lca"
}

// bundleModelFiles maps the path inside the models folder to the file on disk.
func bundleModelFiles(root string, m catalog.Model) (map[string]string, error) {
	out := map[string]string{}
	if m.Path == "" {
		for _, f := range m.Files {
			out[filepath.Join(m.Family, m.Quant, f.Name())] = m.FilePath(root, f)
		}
		return out, nil
	}
	dir := filepath.Dir(m.Path)
	if within(root, dir) {
		rel, _ := filepath.Rel(root, dir)
		ents, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".gguf") {
				out[filepath.Join(rel, e.Name())] = filepath.Join(dir, e.Name())
			}
		}
		return out, nil
	}
	// A file from somewhere else: keep it, with its shards, as an imported model.
	base := filepath.Base(m.Path)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	prefix := ""
	if shardSuffix.MatchString(base) {
		prefix = shardSuffix.ReplaceAllString(base, "")
		stem = prefix
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !(n == base || (prefix != "" && strings.HasPrefix(n, prefix) && shardSuffix.MatchString(n))) {
			continue
		}
		out[filepath.Join("custom", stem, n)] = filepath.Join(dir, n)
	}
	return out, nil
}

func safeName(id string) string {
	return strings.NewReplacer(":", "-", "/", "-", "\\", "-", " ", "-").Replace(id)
}

func bundleReadme(m catalog.Model, zipped bool) string {
	exe := installedName()
	steps := []string{
		"Open a terminal in this folder (in Explorer: type cmd in the address bar).",
		"Go to the folder of the project you want help with and run:\n   <this folder>\\" + exe + "\n   or ask something right away: " + exe + " \"explain what this project does\"",
	}
	if zipped {
		steps = append([]string{"Unzip this file anywhere."}, steps...)
	}
	var list strings.Builder
	for i, s := range steps {
		fmt.Fprintf(&list, "%d. %s\n", i+1, s)
	}
	return fmt.Sprintf(`LocalCoderAgent offline bundle
==============================

Model:   %s
Engine:  the llama.cpp engine, included
Needs:   no internet connection, no installation, no administrator rights

How to use
%s
Everything lca stores stays in the "data" folder next to %s: models, settings and
conversations. Delete the "lca.portable" file if you would rather use the normal
per-user folders.

Windows may show "Windows protected your PC" the first time (the program is not
code-signed): choose More info, then Run anyway.
`, m.Label(), list.String(), exe)
}

type bundleSink interface {
	file(rel, src string, mode fs.FileMode, count func(int64) error) error
	data(rel string, b []byte) error
	close() error
	abort()
}

func writeBundle(ctx context.Context, sink bundleSink, items []bundleItem, extra map[string][]byte, total int64, pp *progressPrinter) error {
	var done int64
	start := time.Now()
	report := func(n int64) error {
		done += n
		rate := 0.0
		if el := time.Since(start).Seconds(); el > 0 {
			rate = float64(done) / el
		}
		pp.bytes("Bundling", dl.Progress{Done: done, Total: total, Rate: rate})
		return ctx.Err()
	}
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sink.file(it.rel, it.src, it.mode, report); err != nil {
			return fmt.Errorf("%s: %w", it.rel, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(extra))
	for n := range extra {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := sink.data(n, extra[n]); err != nil {
			return err
		}
	}
	return nil
}

// countingCopy copies src to w and reports the bytes as they go.
func countingCopy(w io.Writer, src string, count func(int64) error) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	buf := make([]byte, 4<<20)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
			if err := count(int64(n)); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type dirSink struct{ root string }

func newDirSink(root string) (*dirSink, error) {
	return &dirSink{root: root}, os.Mkdir(root, 0o755)
}

func (d *dirSink) file(rel, src string, mode fs.FileMode, count func(int64) error) error {
	dest := filepath.Join(d.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode|0o600)
	if err != nil {
		return err
	}
	if err := countingCopy(f, src, count); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (d *dirSink) data(rel string, b []byte) error {
	dest := filepath.Join(d.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dest, b, 0o644)
}

func (d *dirSink) close() error { return nil }
func (d *dirSink) abort()       {}

// zipSink stores files without compression: model files are already as small as they will get, and
// storing them keeps both packing and unpacking fast.
type zipSink struct {
	f    *os.File
	zw   *zip.Writer
	root string
}

func newZipSink(path, root string) (*zipSink, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	return &zipSink{f: f, zw: zip.NewWriter(f), root: root}, nil
}

func (z *zipSink) header(rel string, mode fs.FileMode) *zip.FileHeader {
	h := &zip.FileHeader{Name: z.root + "/" + rel, Method: zip.Store, Modified: time.Now()}
	h.SetMode(mode)
	return h
}

func (z *zipSink) file(rel, src string, mode fs.FileMode, count func(int64) error) error {
	w, err := z.zw.CreateHeader(z.header(rel, mode))
	if err != nil {
		return err
	}
	return countingCopy(w, src, count)
}

func (z *zipSink) data(rel string, b []byte) error {
	w, err := z.zw.CreateHeader(z.header(rel, 0o644))
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

func (z *zipSink) close() error {
	if err := z.zw.Close(); err != nil {
		z.f.Close()
		return err
	}
	return z.f.Close()
}

func (z *zipSink) abort() { z.f.Close() }
