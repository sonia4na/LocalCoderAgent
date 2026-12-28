package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/install"
)

func cmdInstall(args []string) error {
	fset := flag.NewFlagSet("install", flag.ContinueOnError)
	c := &common{}
	c.register(fset)
	dir := fset.String("dir", "", "install folder (default: your per-user programs folder)")
	noPath := fset.Bool("no-path", false, "do not add the folder to your PATH")
	if _, err := parseArgs(fset, args); err != nil {
		return err
	}
	a, err := newApp(c, fset, false)
	if err != nil {
		return err
	}
	return installSelf(a, *dir, !*noPath)
}

// installSelf copies the running lca to the install folder and puts it on the user PATH.
func installSelf(a *app, dir string, addPath bool) error {
	if a.paths.Portable {
		return errors.New("this copy is portable (lca.portable sits beside it) and keeps its data next to itself; run it from where it is, or delete lca.portable before installing")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if dir == "" {
		if dir, err = install.DefaultDir(); err != nil {
			return err
		}
	}
	r, err := install.Install(exe, dir, addPath)
	if err != nil {
		return err
	}
	w := a.out
	switch {
	case r.Same:
		fmt.Fprintf(w, "lca is already installed at %s\n", r.Exe)
	case r.Replaced:
		fmt.Fprintf(w, "Updated lca at %s\n", r.Exe)
	default:
		fmt.Fprintf(w, "Installed lca to %s\n", r.Exe)
	}
	switch {
	case r.OnPath && r.PathAdded:
		fmt.Fprintln(w, "Added that folder to your PATH. Open a new terminal, then type: lca")
	case r.OnPath:
		fmt.Fprintln(w, "Type lca in any terminal to start it.")
	case runtime.GOOS == "windows":
		fmt.Fprintf(w, "Your PATH was not changed. Start it with: %s\n", r.Exe)
	default:
		fmt.Fprintf(w, "Add this folder to your PATH to type just lca:  export PATH=\"%s:$PATH\"\n", dir)
	}
	fmt.Fprintln(w, "To connect VS Code, OpenCode or another chat client, run: lca setup")
	return nil
}

// offerInstall asks once, at the very first run, whether to put lca on the PATH. It does nothing when
// lca is already installed, runs portably, or nobody is there to answer.
func offerInstall(a *app, yes bool) {
	if yes || a.paths.Portable || !isTerminal(os.Stdin) || !isTerminal(os.Stdout) {
		return
	}
	dir, err := install.DefaultDir()
	exe, err2 := os.Executable()
	if err != nil || err2 != nil {
		return
	}
	if filepath.Clean(filepath.Dir(exe)) == filepath.Clean(dir) || install.OnPath(dir) {
		return
	}
	if !ask(a, "Install lca so you can type `lca` in any folder? (no admin rights needed)", true) {
		fmt.Fprintln(a.out, "  Skipped. You can do it later with: lca install")
		return
	}
	if err := installSelf(a, dir, true); err != nil {
		fmt.Fprintln(a.out, "  Could not install:", err)
	}
	fmt.Fprintln(a.out)
}

func cmdUninstall(args []string) error {
	fset := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	c := &common{}
	c.register(fset)
	dir := fset.String("dir", "", "install folder (default: your per-user programs folder)")
	purge := fset.Bool("purge", false, "also delete downloaded engines and models, settings, logs and conversations")
	yes := fset.Bool("y", false, "do not ask for confirmation")
	if _, err := parseArgs(fset, args); err != nil {
		return err
	}
	a, err := newApp(c, fset, false)
	if err != nil {
		return err
	}
	if *dir == "" {
		if *dir, err = install.DefaultDir(); err != nil {
			return err
		}
	}
	w := a.out

	if run, err := findProvider(context.Background(), a); err != nil {
		return err
	} else if run != nil {
		return errors.New("stop the local provider before uninstalling: lca serve stop")
	}
	var targets []purgeTarget
	if *purge {
		targets = purgeTargets(a)
		fmt.Fprintln(w, "This deletes:")
		var total int64
		for _, t := range targets {
			fmt.Fprintf(w, "  %-9s %s  (%s)\n", t.label, t.path, humanBytes(t.size))
			total += t.size
		}
		if len(targets) == 0 {
			fmt.Fprintln(w, "  nothing: there is no downloaded data.")
		}
		if !within(a.paths.Home, a.paths.Models) {
			fmt.Fprintf(w, "  (models in %s live outside the data folder and are left alone)\n", a.paths.Models)
		}
		if len(targets) > 0 && !*yes && !confirm(a, fmt.Sprintf("Delete %s of data and uninstall lca?", humanBytes(total))) {
			fmt.Fprintln(w, "Nothing was changed.")
			return nil
		}
	}

	if err := removeProviderLogin(filepath.Join(*dir, install.ExeName())); err != nil {
		return fmt.Errorf("remove login startup: %w", err)
	}
	r, err := install.Uninstall(*dir, true)
	if err != nil {
		return err
	}
	switch {
	case r.NotInstalled && !*purge:
		fmt.Fprintf(w, "lca is not installed in %s\n", *dir)
	case r.NotInstalled:
	default:
		fmt.Fprintf(w, "Removed lca from %s", *dir)
		if r.PathRemoved {
			fmt.Fprint(w, " and from your PATH")
		}
		fmt.Fprintln(w, ".")
	}
	if r.Leftover != "" {
		fmt.Fprintf(w, "Delete %s by hand once lca is no longer running.\n", r.Leftover)
	}

	if *purge {
		for _, t := range targets {
			if err := os.RemoveAll(t.path); err != nil {
				return fmt.Errorf("could not delete %s: %w", t.path, err)
			}
		}
		for _, d := range []string{a.paths.ConfigDir, a.paths.Home} {
			_ = os.Remove(d) // only when empty
		}
		if len(targets) > 0 {
			fmt.Fprintln(w, "Deleted the downloaded data.")
		}
	} else {
		fmt.Fprintf(w, "Your downloaded models and settings in %s were kept. To delete them too: lca uninstall --purge\n", a.paths.Home)
	}
	return nil
}

type purgeTarget struct {
	label string
	path  string
	size  int64
}

// purgeTargets lists what lca itself created under the data folder. Anything else that happens to be in
// that folder is never touched, and neither are models kept outside it.
func purgeTargets(a *app) []purgeTarget {
	p := a.paths
	cand := []purgeTarget{
		{label: "engine", path: p.Engine},
		{label: "models", path: p.Models},
		{label: "cache", path: p.Cache},
		{label: "sessions", path: p.Sessions},
		{label: "logs", path: p.Logs},
		{label: "settings", path: p.ConfigFile()},
		{label: "provider", path: providerDir(a)},
	}
	var out []purgeTarget
	for _, t := range cand {
		if t.label == "models" && !within(p.Home, t.path) {
			continue
		}
		if _, err := os.Lstat(t.path); err != nil {
			continue
		}
		t.size = treeSize(t.path)
		out = append(out, t)
	}
	return out
}

// within reports whether p is strictly inside root.
func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func treeSize(p string) int64 {
	var n int64
	_ = filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if info, err := d.Info(); err == nil && !d.IsDir() {
			n += info.Size()
		}
		return nil
	})
	return n
}
