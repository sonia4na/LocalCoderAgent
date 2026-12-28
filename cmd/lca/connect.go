package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/engine"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
)

type providerDefaults struct {
	Port   int    `json:"port"`
	Model  string `json:"model"`
	Engine string `json:"engine"`
	Ctx    int    `json:"ctx"`
}

type setupOptions struct {
	port               int
	portSet, modelSet  bool
	vsConfig, ocConfig string
}

func applyProviderDefaults(a *app, fs *flag.FlagSet, port *int) error {
	path := filepath.Join(providerDir(a), "settings.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var p providerDefaults
	if err := json.Unmarshal(data, &p); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			p.Port = *port
		}
	})
	*port = p.Port
	unset := func(name string) bool {
		return a.common.explicit[name] == "" && os.Getenv("LCA_"+strings.ToUpper(name)) == ""
	}
	if unset("engine") {
		a.cfg.Engine = p.Engine
	}
	if unset("ctx") {
		a.cfg.Ctx = p.Ctx
	}
	if unset("model") {
		a.cfg.Model = p.Model
	}
	return a.cfg.Validate()
}

func cmdSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	var opts setupOptions
	fs.IntVar(&opts.port, "port", defaultPort, "local API port")
	fs.StringVar(&opts.vsConfig, "vscode-config", "", "path to a VS Code profile's chatLanguageModels.json")
	fs.StringVar(&opts.ocConfig, "opencode-config", "", "path to an OpenCode config file")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), `usage: lca setup [model] [--engine cpu|auto|cuda|vulkan] [--ctx N] [--port 8080]
                 [--vscode-config FILE] [--opencode-config FILE] [--offline]
Choose a warm model, connect VS Code or OpenCode and optionally start at Windows sign-in.
You see a preview before anything is changed.`)
	}
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	a, err := loadApp(c, fs, false, false)
	if err != nil {
		return err
	}
	if err := applyProviderDefaults(a, fs, &opts.port); err != nil {
		return err
	}
	if len(pos) > 1 || opts.port < 1 || opts.port > 65535 {
		return errors.New("use lca setup [model] [--port 1-65535]")
	}
	if len(pos) == 1 {
		a.cfg.Model = pos[0]
	}
	opts.modelSet = len(pos) == 1 || c.model != ""
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			opts.portSet = true
		}
	})
	return setupProvider(context.Background(), a, opts, bufio.NewReader(os.Stdin))
}

func chooseWarmModel(a *app, in *bufio.Reader, models []catalog.Model, explicit bool) (catalog.Model, error) {
	name := a.cfg.Model
	if isAuto(name) {
		name = "starter"
		explicit = false
	}
	current, err := providerModel(models, name)
	if explicit || len(models) == 0 {
		if err == nil {
			return current, nil
		}
		if known, ok := catalog.Find(name); ok {
			return known, nil
		}
		return catalog.Model{}, err
	}
	preferred := 0
	for i, m := range models {
		if current.ID == m.ID {
			preferred = i
		}
		fmt.Fprintf(a.out, "  %d. %s (%.1f GiB)\n", i+1, m.Label(), m.TotalGiB())
	}
	if len(models) == 1 {
		return models[0], nil
	}
	for {
		fmt.Fprintf(a.out, "Which model should stay loaded? [%d] ", preferred+1)
		line, err := in.ReadString('\n')
		if err != nil {
			return catalog.Model{}, errors.New("input closed; setup cancelled")
		}
		s := strings.TrimSpace(line)
		if s == "" {
			return models[preferred], nil
		}
		if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= len(models) {
			return models[n-1], nil
		}
		fmt.Fprintf(a.out, "Choose a number from 1 to %d.\n", len(models))
	}
}

func setupEndpoint(ctx context.Context, a *app, opts setupOptions, in *bufio.Reader) (port, activeCtx int, err error) {
	run, err := findProvider(ctx, a)
	if err != nil {
		return 0, 0, err
	}
	if run != nil {
		if opts.portSet && opts.port != run.Port {
			return 0, 0, fmt.Errorf("provider already running on port %d; use lca setup --port %d or lca serve stop first", run.Port, run.Port)
		}
		s, err := run.status(ctx)
		if err != nil {
			return 0, 0, err
		}
		if s.Context == 0 {
			return 0, 0, errors.New("wait for the provider to finish loading, then run lca setup again")
		}
		if (opts.modelSet && !isAuto(a.cfg.Model) && matchInstalled(s.Models, a.cfg.Model) != s.Model) ||
			(a.common.engine != "" && a.cfg.Engine != s.Engine) ||
			(a.common.explicit["ctx"] != "" && a.cfg.Ctx != s.RequestedCtx) {
			return 0, 0, errors.New("use lca serve stop before changing the running model, engine or context")
		}
		a.cfg.Model, a.cfg.Engine, a.cfg.Ctx = s.Model, s.Engine, s.RequestedCtx
		fmt.Fprintln(a.out, "Using the running provider. To change its settings, run lca serve stop first.")
		return run.Port, s.Context, nil
	}
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", opts.port))
	if err == nil {
		return opts.port, 0, ln.Close()
	}
	if !opts.portSet {
		alt, freeErr := engine.FreePort()
		if freeErr != nil {
			return 0, 0, freeErr
		}
		q := fmt.Sprintf("Port %d is busy. Use port %d instead?", opts.port, alt)
		if confirmChoice(in, a.out, q, true, false) == "yes" {
			return alt, 0, nil
		}
	}
	return 0, 0, fmt.Errorf("port %d is unavailable; choose another with lca setup --port N: %w", opts.port, err)
}

func setupProvider(ctx context.Context, a *app, opts setupOptions, in *bufio.Reader) error {
	w := a.out
	yes := func(q string, def bool) bool { return confirmChoice(in, w, q, def, false) == "yes" }
	fmt.Fprintln(w, "Set up local AI for your editors")
	fmt.Fprintln(w, "One model stays in memory until you change models or stop LCA. Only this computer can connect.")
	port, activeCtx, err := setupEndpoint(ctx, a, opts, in)
	if err != nil {
		return err
	}
	running := activeCtx > 0
	models := catalog.Installed(a.paths.Models)
	m, err := chooseWarmModel(a, in, models, opts.modelSet || running)
	if err != nil {
		return err
	}
	missing := !m.Present(a.paths.Models)
	if missing {
		models = append(models, m)
	}
	info := hw.Probe(ctx)
	if _, cpu := engine.Lookup("cpu"); cpu && !running && info.BestGPU() != nil && a.cfg.Engine == "auto" && yes("Leave the GPU free for other apps and use the CPU instead?", false) {
		a.cfg.Engine = "cpu"
	}
	cands, err := engine.Candidates(info, a.cfg.Engine)
	if err != nil {
		return err
	}
	variant, installed := firstInstalled(a, cands)
	if a.cfg.Offline && (missing || !installed) {
		return errors.New("the model or engine is missing; run lca setup without --offline once or import an offline bundle")
	}
	if a.cfg.Engine == "cpu" || variant.Backend == "cpu" {
		info.GPUs = nil
	}
	h := host{info: info}
	var entries []editorModel
	for _, model := range models {
		window := h.fitCtx(model, a.cfg.Ctx)
		if model.ID == m.ID && activeCtx > 0 {
			window = activeCtx
		}
		if model.CtxNative > 0 {
			window = min(window, model.CtxNative)
		}
		entries = append(entries, editorModel{publicModelID(model.ID), model.Label(), window})
	}
	base := providerRun{Port: port}.url() + "/v1"
	vs := yes("Add LocalCoderAgent to VS Code Chat?", false)
	oc := yes("Add LocalCoderAgent to OpenCode?", false)
	var changes []editorChange
	for _, vscode := range []bool{true, false} {
		if (vscode && !vs) || (!vscode && !oc) {
			continue
		}
		path := opts.ocConfig
		if vscode {
			path = opts.vsConfig
		}
		if path == "" {
			path, err = editorPath(vscode)
		} else {
			path, err = filepath.Abs(path)
		}
		if err != nil {
			return err
		}
		if len(changes) > 0 && strings.EqualFold(path, changes[0].path) {
			return errors.New("VS Code and OpenCode need separate configuration files")
		}
		change, err := planEditor(path, vscode, base, filepath.Join(providerDir(a), "api.key"), entries)
		if err != nil {
			return err
		}
		changes = append(changes, change)
	}
	loginExe, login, err := offerLogin(a, in)
	if err != nil {
		return err
	}
	start := !running && yes("Start the provider in the background now?", true)
	fmt.Fprintf(w, "\nPreview\n  Local API: %s\n  Keep warm: %s, engine %s\n", base, m.Label(), a.cfg.Engine)
	fmt.Fprintf(w, "  Save provider defaults and keep one private key in %s\n", providerDir(a))
	if missing {
		fmt.Fprintf(w, "  Download %s (%s)\n", m.Name, humanBytes(m.TotalBytes()))
	}
	if !installed {
		fmt.Fprintf(w, "  Download engine %s (%s)\n", cands[0].ID, humanBytes(cands[0].DownloadSize()))
	}
	for _, change := range changes {
		action := "Create"
		if bytes.Equal(change.before, change.after) {
			action = "Unchanged"
		} else if change.before != nil {
			action = "Back up and update"
		}
		fmt.Fprintf(w, "  %s: %s\n", action, change.path)
	}
	if len(changes) > 0 {
		fmt.Fprintf(w, "  Refresh %s models only. Keep other providers and your default model.\n", editorGroup)
		for _, entry := range entries {
			fmt.Fprintf(w, "    %s (%d tokens)\n", entry.id, entry.window)
		}
	}
	if vs {
		fmt.Fprintln(w, "  VS Code: enter the API key once in VS Code's secure prompt.")
	}
	if oc {
		fmt.Fprintln(w, "  OpenCode: reference the local key file, not the key itself.")
	}
	if loginExe != "" {
		if login {
			fmt.Fprintln(w, "  Start at Windows sign-in:", loginExe)
		} else {
			fmt.Fprintln(w, "  Windows sign-in startup: off")
		}
	}
	if start {
		fmt.Fprintln(w, "  Start the background provider now.")
	}
	if !yes("Apply this setup?", false) {
		fmt.Fprintln(w, "Cancelled. Nothing changed.")
		return nil
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	if !installed {
		if _, err := ensureEngine(ctx, a, info, cands[:1]); err != nil {
			return err
		}
	}
	if missing {
		if _, err := pullModel(ctx, a, m.ID); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := providerKey(a, true); err != nil {
		return err
	}
	data, err := json.MarshalIndent(providerDefaults{port, m.ID, a.cfg.Engine, a.cfg.Ctx}, "", "  ")
	if err != nil {
		return err
	}
	if err := tools.AtomicWrite(filepath.Join(providerDir(a), "settings.json"), data, 0o600); err != nil {
		return err
	}
	for _, change := range changes {
		if err := change.apply(w); err != nil {
			return err
		}
	}
	if loginExe != "" {
		if err := setProviderLogin(loginExe, login); err != nil {
			return err
		}
	}
	a.cfg.Model = m.ID
	if start {
		if err := startProvider(ctx, a, port); err != nil {
			return err
		}
	} else if !running {
		fmt.Fprintln(w, "Start when ready: lca serve start")
	}
	if vs {
		fmt.Fprintln(w, "VS Code: reload, then open Chat: Manage Language Models. On LocalCoderAgent choose Update API Key.")
		fmt.Fprintln(w, "Paste the output of lca serve key there once. In Chat select an LCA model.")
	}
	if oc {
		fmt.Fprintln(w, "OpenCode: restart it and select LocalCoderAgent in /models.")
	}
	fmt.Fprintln(w, "Check: lca serve status     Stop: lca serve stop")
	return nil
}
