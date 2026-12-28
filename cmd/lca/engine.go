package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/engine"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
	"github.com/sonia4na/LocalCoderAgent/internal/netguard"
)

const engineUsage = `usage: lca engine <command>

  status      show the chosen engine variant and whether it is installed
  install     download and install the engine (resumable, checksum-verified)
  path        print the path of llama-server
  devices     list the compute devices the engine can see
  serve <gguf>  run the engine on a model file until Ctrl-C (for debugging)
`

func cmdEngine(args []string) error {
	fs := flag.NewFlagSet("engine", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	rest, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	a, err := newApp(c, fs, false)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		fmt.Print(engineUsage)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	info := hw.Probe(ctx)
	cands, err := engine.Candidates(info, a.cfg.Engine)
	if err != nil {
		return err
	}
	switch rest[0] {
	case "status":
		printEngineStatus(a, info, cands)
	case "install":
		_, err := ensureEngine(ctx, a, info, cands)
		return err
	case "path":
		v, ok := firstInstalled(a, cands)
		if !ok {
			return fmt.Errorf("no engine installed; run: lca engine install")
		}
		fmt.Println(engine.ServerExe(engine.Dir(a.paths.Engine, v)))
	case "devices":
		v, ok := firstInstalled(a, cands)
		if !ok {
			return fmt.Errorf("no engine installed; run: lca engine install")
		}
		devs, err := engine.ListDevices(ctx, engine.ServerExe(engine.Dir(a.paths.Engine, v)))
		if err != nil {
			return err
		}
		for _, d := range devs {
			fmt.Printf("  %-10s %s (%d MiB, %d MiB free)\n", d.ID, d.Name, d.TotalMiB, d.FreeMiB)
		}
		fmt.Printf("\nlca will use: %s\n", engine.PickDevice(devs, info, a.cfg.Engine))
	case "serve":
		if len(rest) < 2 {
			return fmt.Errorf("usage: lca engine serve <model.gguf>")
		}
		return serveEngine(ctx, a, info, cands, rest[1])
	default:
		return fmt.Errorf("unknown engine command %q\n\n%s", rest[0], engineUsage)
	}
	return nil
}

// serveEngine runs the engine on one model file until interrupted. It is a debugging aid; the agent
// uses the same engine.StartWithFallback path.
func serveEngine(ctx context.Context, a *app, info hw.Info, cands []engine.Variant, model string) error {
	exe, err := ensureEngine(ctx, a, info, cands)
	if err != nil {
		return err
	}
	devs, err := engine.ListDevices(ctx, exe)
	if err != nil {
		return err
	}
	dev := engine.PickDevice(devs, hw.Probe(ctx), a.cfg.Engine)
	if err := a.paths.Ensure(); err != nil {
		return err
	}
	opts := engine.Options{ModelPath: model, Device: dev.ID, Ctx: a.cfg.Ctx, FitTargetMiB: dev.FitTargetMiB}
	if opts.Ctx == 0 {
		opts.Ctx = 32768
	}
	logPath := filepath.Join(a.paths.Logs, "engine-serve.log")
	fmt.Fprintf(a.out, "starting engine on %s ...\n", dev)
	t0 := time.Now()
	srv, used, err := engine.StartWithFallback(ctx, exe, opts, logPath, nil, func(m string) { fmt.Fprintln(a.out, m) })
	if err != nil {
		var se *engine.StartError
		if errors.As(err, &se) {
			fmt.Fprintln(a.errw, se.Tail)
		}
		return err
	}
	defer srv.Stop()
	fmt.Fprintf(a.out, "ready in %.1fs (ctx %d)\nurl:     %s\napi key: %s\nlog:     %s\nCtrl-C to stop\n",
		time.Since(t0).Seconds(), used.Ctx, srv.BaseURL, srv.APIKey, srv.LogPath)
	select {
	case <-ctx.Done():
	case <-srv.Exited():
		return errors.New("the engine exited unexpectedly; see " + srv.LogPath)
	}
	return nil
}

func installedCandidates(a *app, cands []engine.Variant) []engine.Variant {
	var installed []engine.Variant
	for _, v := range cands {
		if engine.Installed(a.paths.Engine, v) {
			installed = append(installed, v)
		}
	}
	return installed
}

func firstInstalled(a *app, cands []engine.Variant) (engine.Variant, bool) {
	if installed := installedCandidates(a, cands); len(installed) != 0 {
		return installed[0], true
	}
	return engine.Variant{}, false
}

func printEngineStatus(a *app, info hw.Info, cands []engine.Variant) {
	w := a.out
	fmt.Fprintf(w, "llama.cpp build %s\n", engine.Build)
	for i, v := range cands {
		state := "not installed"
		if engine.Installed(a.paths.Engine, v) {
			state = "installed"
		}
		tag := ""
		if i == 0 {
			tag = " (preferred)"
		}
		fmt.Fprintf(w, "  %-10s %-14s %7s download%s\n", v.ID, state, humanBytes(v.DownloadSize()), tag)
	}
}

// ensureEngine returns the path of a working llama-server, installing the most preferred variant when it
// is missing. A candidate that cannot be fetched or cannot run is skipped in favour of the next one.
func ensureEngine(ctx context.Context, a *app, info hw.Info, cands []engine.Variant) (string, error) {
	return prepareEngine(ctx, a, info, cands, true)
}

// prepareEngine is ensureEngine; with announce=false it says nothing when the engine was already installed.
func prepareEngine(ctx context.Context, a *app, info hw.Info, cands []engine.Variant, announce bool) (string, error) {
	pp := a.progress()
	var lastErr error
	for _, v := range cands {
		dir := engine.Dir(a.paths.Engine, v)
		fresh := false
		if !engine.Installed(a.paths.Engine, v) {
			if a.cfg.Offline {
				lastErr = fmt.Errorf("engine %s is not installed and offline mode is on (%w)", v.ID, netguard.ErrOffline)
				continue
			}
			if err := a.paths.Ensure(); err != nil {
				return "", err
			}
			pp.status(fmt.Sprintf("Installing engine %s (%s download)", v.ID, humanBytes(v.DownloadSize())))
			var err error
			dir, err = engine.Install(ctx, v, engine.InstallOptions{
				Root:      a.paths.Engine,
				Downloads: a.paths.Downloads,
				Client:    netguard.DownloadClient(a.cfg.Offline),
				OnStatus:  pp.status,
				OnBytes:   pp.bytes,
			})
			if err != nil {
				if ctx.Err() != nil {
					return "", err
				}
				lastErr = err
				pp.status(fmt.Sprintf("could not install %s: %v", v.ID, err))
				continue
			}
			fresh = true
		}
		exe := engine.ServerExe(dir)
		if err := engine.Smoke(ctx, exe, v); err != nil {
			lastErr = fmt.Errorf("%s does not run on this computer: %w", v.ID, err)
			pp.status(lastErr.Error())
			continue
		}
		if announce || fresh {
			pp.status(fmt.Sprintf("Engine ready: %s (llama.cpp %s)", v.ID, engine.Build))
		}
		return exe, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no engine variant available for %s/%s", info.OS, info.Arch)
	}
	return "", lastErr
}
