package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/config"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
	"github.com/sonia4na/LocalCoderAgent/internal/netguard"
)

// parseArgs parses flags that may appear before or after positional arguments.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func confirm(a *app, question string) bool {
	fmt.Fprintf(a.out, "%s [y/N] ", question)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "y")
}

func gibStr(g float64) string { return fmt.Sprintf("%.1f GiB", g) }

// recommend picks the best model for this computer, preferring what is already installed when it
// is close in the ladder (see resolveModel for the runtime choice).
func recommend(a *app, info hw.Info) (catalog.Decision, error) {
	if a.cfg.Engine == "cpu" {
		info.GPUs = nil
	}
	return catalog.Pick(catalog.PickInput{
		Info:        info,
		Ctx:         a.cfg.Ctx,
		DiskFreeGiB: hw.FreeDiskGiB(a.paths.Models),
		Installed:   func(m catalog.Model) bool { return m.Present(a.paths.Models) },
	})
}

// chosenModel is the model lca will run and why.
type chosenModel struct {
	Model  catalog.Model
	Ctx    int
	Why    string // one line explaining an automatic choice
	Better *catalog.Model
}

// resolveModel applies the configured model. With "auto" it runs the best installed model that fits this
// computer and reports a better one that could be downloaded. It never downloads anything itself.
func resolveModel(a *app, info hw.Info) (chosenModel, error) {
	spec := strings.TrimSpace(a.cfg.Model)
	if spec != "" && !strings.EqualFold(spec, "auto") {
		m, err := catalog.Resolve(a.paths.Models, spec)
		if err != nil {
			return chosenModel{}, err
		}
		ctx := a.cfg.Ctx
		if ctx == 0 {
			ctx = m.DefaultCtx()
		}
		return chosenModel{Model: m, Ctx: ctx}, nil
	}
	d, err := recommend(a, info)
	if err != nil {
		return chosenModel{}, err
	}
	for _, c := range d.Candidates {
		if c.Fits && c.Model.Present(a.paths.Models) {
			cm := chosenModel{Model: c.Model, Ctx: c.Ctx, Why: fmt.Sprintf("chosen for this computer (%s)", c.Reason)}
			if c.Model.ID != d.Model.ID {
				better := d.Model
				cm.Better = &better
			}
			return cm, nil
		}
	}
	return chosenModel{}, fmt.Errorf("no model is installed yet: %w", catalog.ErrNotInstalled)
}

func cmdModels(args []string) error {
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	all := fs.Bool("all", false, "also list quantizations that are never chosen automatically")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	a, err := newApp(c, fs, false)
	if err != nil {
		return err
	}
	info := hw.Probe(context.Background())
	d, err := recommend(a, info)
	if err != nil {
		return err
	}
	w := a.out
	fmt.Fprintf(w, "This computer: %.0f GiB RAM", float64(info.RAMTotalMiB)/1024)
	if g := info.BestGPU(); g != nil {
		fmt.Fprintf(w, ", %s with %.0f GiB", g.Name, float64(g.TotalMiB)/1024)
	}
	fmt.Fprintf(w, "\nRecommended:   %s, %dK context (%s)\n\n", d.Model.Label(), d.Ctx/1024, candidateReason(d, d.Model.ID))
	fmt.Fprintf(w, "  %-28s %9s  %-16s %s\n", "MODEL", "SIZE", "STATUS", "")
	for _, m := range catalog.All() {
		if !m.Auto && !*all && !m.Present(a.paths.Models) {
			continue
		}
		status := "not downloaded"
		if m.Present(a.paths.Models) {
			status = "installed"
		} else if rem := m.RemainingBytes(a.paths.Models); rem < m.TotalBytes() {
			status = fmt.Sprintf("%d%% downloaded", 100-rem*100/m.TotalBytes())
		}
		note := ""
		switch {
		case m.ID == d.Model.ID:
			note = "recommended"
		case !m.Auto:
			note = "optional"
		}
		fmt.Fprintf(w, "  %-28s %9s  %-16s %s\n", m.ID, gibStr(m.TotalGiB()), status, note)
	}
	for _, m := range catalog.Installed(a.paths.Models) {
		if m.Role == "custom" {
			fmt.Fprintf(w, "  %-28s %9s  %-16s %s\n", m.ID, gibStr(m.ResidentGiB), "installed", "custom")
		}
	}
	cur := a.cfg.Model
	fmt.Fprintf(w, "\nIn use: %s (change with: lca use <model>)\n", cur)
	fmt.Fprintln(w, "Download: lca pull <model>    Import a file: lca import <file.gguf>    Remove: lca rm <model>")
	return nil
}

func candidateReason(d catalog.Decision, id string) string {
	for _, c := range d.Candidates {
		if c.Model.ID == id {
			return c.Reason
		}
	}
	return ""
}

// pullModel downloads a model spec (catalog id, alias or hf:owner/repo:quant).
func pullModel(ctx context.Context, a *app, spec string) (catalog.Model, error) {
	var m catalog.Model
	client := netguard.DownloadClient(a.cfg.Offline)
	if strings.HasPrefix(strings.ToLower(spec), "hf:") {
		var err error
		if m, err = catalog.ResolveHF(ctx, client, spec); err != nil {
			return m, err
		}
	} else if f, ok := catalog.Find(spec); ok {
		m = f
	} else {
		return m, fmt.Errorf("unknown model %q (try: lca models)", spec)
	}
	if m.Present(a.paths.Models) {
		fmt.Fprintf(a.out, "%s is already installed\n", m.Label())
		return m, nil
	}
	if a.cfg.Offline {
		return m, fmt.Errorf("%s is not installed and offline mode is on (%w)", m.Label(), netguard.ErrOffline)
	}
	if err := a.paths.Ensure(); err != nil {
		return m, err
	}
	pp := a.progress()
	pp.status(fmt.Sprintf("Downloading %s: %s", m.Label(), gibStr(float64(m.RemainingBytes(a.paths.Models))/(1<<30))))
	err := catalog.Pull(ctx, m, catalog.PullOptions{Root: a.paths.Models, Client: client, OnStatus: pp.status, OnBytes: pp.bytes})
	if err != nil {
		return m, err
	}
	pp.status("Downloaded " + m.Label())
	return m, nil
}

func cmdPull(args []string) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	a, err := newApp(c, fs, false)
	if err != nil {
		return err
	}
	spec := "auto"
	if len(pos) > 0 {
		spec = pos[0]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if strings.EqualFold(spec, "auto") {
		d, err := recommend(a, hw.Probe(ctx))
		if err != nil {
			return err
		}
		spec = d.Model.ID
		fmt.Fprintf(a.out, "Recommended for this computer: %s\n", d.Model.Label())
	}
	m, err := pullModel(ctx, a, spec)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(a.out, "\nStopped. Run the same command again to resume where it left off.")
			return nil
		}
		return err
	}
	fmt.Fprintf(a.out, "Use it with: lca use %s\n", m.ID)
	return nil
}

func cmdRm(args []string) error {
	fs := flag.NewFlagSet("rm", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	a, err := newApp(c, fs, false)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: lca rm <model>")
	}
	m, err := catalog.Resolve(a.paths.Models, pos[0])
	if err != nil {
		return err
	}
	size := m.TotalGiB() - float64(m.RemainingBytes(a.paths.Models))/(1<<30)
	if m.Path != "" {
		size = m.ResidentGiB
	}
	if !*yes && !confirm(a, fmt.Sprintf("Delete %s (%s on disk)?", m.Label(), gibStr(size))) {
		fmt.Fprintln(a.out, "Kept.")
		return nil
	}
	if err := catalog.Remove(a.paths.Models, m); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Removed %s\n", m.Label())
	return nil
}

func cmdUse(args []string) error {
	fs := flag.NewFlagSet("use", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	a, err := newApp(c, fs, false)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: lca use <model|auto>   (see: lca models)")
	}
	spec := pos[0]
	if !strings.EqualFold(spec, "auto") {
		if _, err := catalog.Resolve(a.paths.Models, spec); err != nil && !errors.Is(err, catalog.ErrNotInstalled) {
			return err
		}
	}
	if err := config.SaveKey(a.paths.ConfigFile(), "model", spec); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Model set to %s\n", spec)
	if m, err := catalog.Resolve(a.paths.Models, spec); err == nil && !m.Present(a.paths.Models) {
		fmt.Fprintf(a.out, "It is not downloaded yet: lca pull %s\n", m.ID)
	}
	return nil
}

func cmdImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	a, err := newApp(c, fs, false)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: lca import <file.gguf | folder>")
	}
	if err := a.paths.Ensure(); err != nil {
		return err
	}
	pp := a.progress()
	ms, err := catalog.Import(a.paths.Models, pos[0], pp.bytes)
	if err != nil {
		return err
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].ID < ms[j].ID })
	for _, m := range ms {
		state := "installed"
		if !m.Present(a.paths.Models) {
			state = "partly imported (more files are needed)"
		}
		pp.status(fmt.Sprintf("%s: %s", m.Label(), state))
	}
	return nil
}
