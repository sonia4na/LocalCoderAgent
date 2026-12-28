package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/dl"
	"github.com/sonia4na/LocalCoderAgent/internal/engine"
	"github.com/sonia4na/LocalCoderAgent/internal/proc"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
)

const defaultPort = 8080

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	port := fs.Int("port", defaultPort, "local API port")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), `usage: lca serve [model] [--port 8080] [--engine auto|cpu|cuda|vulkan] [--ctx N]
       lca serve start [model]    start in the background
       lca serve status           show the URL and loaded model
       lca serve key              print the private API key
       lca serve stop             unload and stop
       lca setup                  connect your editors and save defaults

Uses installed models only. One model stays warm until switched or stopped.
GET /v1/models and POST /v1/chat/completions require a Bearer key.`)
	}
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	a, err := loadApp(c, fs, false, false)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if len(pos) == 1 {
		switch pos[0] {
		case "key":
			key, err := providerKey(a, false)
			if err != nil {
				return err
			}
			fmt.Fprintln(a.out, key)
			return nil
		case "status", "stop":
			run, err := findProvider(ctx, a)
			if err != nil {
				return err
			}
			if run == nil {
				fmt.Fprintln(a.out, "Provider stopped. Start it with: lca serve start")
				return nil
			}
			if pos[0] == "stop" {
				return stopProvider(ctx, a, *run)
			}
			s, err := run.status(ctx)
			if err != nil {
				return err
			}
			printProvider(a, *run, s)
			return nil
		}
	}
	background := len(pos) > 0 && pos[0] == "start"
	if background {
		pos = pos[1:]
	}
	if err := applyProviderDefaults(a, fs, port); err != nil {
		return err
	}
	if len(pos) > 1 || *port < 1 || *port > 65535 {
		return errors.New("use lca serve [model] [--port 1-65535]; see lca serve --help")
	}
	if len(pos) == 1 {
		a.cfg.Model = pos[0]
	}
	if background {
		return startProvider(ctx, a, *port)
	}
	containChildren()
	return runProvider(ctx, a, *port)
}

func providerKey(a *app, create bool) (string, error) {
	dir := providerDir(a)
	path := filepath.Join(dir, "api.key")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return "", errors.New("no local key yet; run lca serve first")
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		data = []byte(engine.NewAPIKey())
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", err
		}
		_, err = f.Write(data)
		return string(data), errors.Join(err, f.Close())
	}
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(data))
	if b, err := hex.DecodeString(key); err != nil || len(b) != 16 {
		return "", fmt.Errorf("invalid local key in %s; move it aside and restart the provider", path)
	}
	return key, nil
}

func printProvider(a *app, run providerRun, s providerStatus) {
	fmt.Fprintf(a.out, "Local API: %s/v1\n", run.url())
	if s.Context == 0 {
		fmt.Fprintln(a.out, "No model ready yet.")
	} else {
		fmt.Fprintf(a.out, "Warm: %s (%d tokens). Switch by requesting another model.\n", publicModelID(s.Model), s.Context)
	}
	for _, m := range s.Models {
		fmt.Fprintf(a.out, "  %-30s %s\n", publicModelID(m.ID), m.Label)
	}
	fmt.Fprintln(a.out, "Connect editors: lca setup     API key: lca serve key     Stop: lca serve stop")
}

func providerModel(models []catalog.Model, name string) (catalog.Model, error) {
	known, ok := catalog.Find(name)
	for _, m := range models {
		if strings.EqualFold(m.ID, name) || (ok && m.ID == known.ID) {
			return m, nil
		}
	}
	return catalog.Model{}, fmt.Errorf("model %q is not installed; run lca setup or lca import first", name)
}

func runProvider(parent context.Context, a *app, port int) error {
	dir := providerDir(a)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	unlock, err := dl.LockFile(filepath.Join(dir, "server.lock"))
	if errors.Is(err, dl.ErrBusy) {
		return errors.New("LCA is already running; use lca serve status or lca serve stop")
	}
	if err != nil {
		return err
	}
	defer unlock()
	state := filepath.Join(dir, "running.json")
	if err := os.Remove(state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fmt.Errorf("cannot listen on local port %d; try lca serve --port 8081: %w", port, err)
	}
	defer ln.Close()
	var m catalog.Model
	if isAuto(a.cfg.Model) {
		m, err = installedModel(a, nil)
	} else {
		m, err = providerModel(catalog.Installed(a.paths.Models), a.cfg.Model)
	}
	if err != nil {
		return fmt.Errorf("choose an installed model (lca setup): %w", err)
	}
	if err := a.paths.Ensure(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	h, err := localHost(ctx, a)
	if err != nil {
		return err
	}
	defer h.stop()
	h.shared = true
	if matchInstalled(h.Models(), m.ID) == "" {
		return errors.New("only installed models can be served; use lca import first")
	}
	key, err := providerKey(a, true)
	if err != nil {
		return err
	}
	run := providerRun{Port: port, ID: engine.NewAPIKey(), Token: engine.NewAPIKey()}
	g := &gateway{backend: h, run: run, key: key, slot: make(chan struct{}, 1), cancel: cancel}
	g.status.Engine = a.cfg.Engine
	g.status.RequestedCtx = a.cfg.Ctx
	g.slot <- struct{}{}
	srv := &http.Server{
		Handler: g, BaseContext: func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second,
	}
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ln)
		cancel()
	}()
	data, _ := json.Marshal(run)
	if err := tools.AtomicWrite(state, data, 0o600); err != nil {
		_ = srv.Close()
		return err
	}
	defer os.Remove(state)
	fmt.Fprintf(a.out, "Loading %s on %s. Ctrl+C to stop.\n", m.Label(), h.device)
	err = g.activate(ctx, m.ID)
	if err != nil {
		cancel()
	} else {
		printProvider(a, run, g.snapshot())
	}
	<-g.slot
	<-ctx.Done()
	shutdown, finish := context.WithTimeout(context.Background(), 10*time.Second)
	defer finish()
	if stopErr := srv.Shutdown(shutdown); stopErr != nil {
		_ = srv.Close()
		return stopErr
	}
	if serveErr := <-done; !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func stopProvider(ctx context.Context, a *app, run providerRun) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := run.call(ctx, "POST", "/lca/stop", "", nil); err != nil {
		return err
	}
	for {
		unlock, err := dl.LockFile(filepath.Join(providerDir(a), "server.lock"))
		if err == nil {
			unlock()
			fmt.Fprintln(a.out, "Provider stopped. Model unloaded.")
			return nil
		}
		if !errors.Is(err, dl.ErrBusy) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the provider to stop: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func startProvider(ctx context.Context, a *app, port int) error {
	run, err := findProvider(ctx, a)
	if err != nil {
		return err
	}
	if run != nil {
		return errors.New("provider already running; use lca serve status or lca serve stop")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := a.paths.Ensure(); err != nil {
		return err
	}
	args := []string{"serve", "--offline", "--port", strconv.Itoa(port), "--model", a.cfg.Model,
		"--engine", a.cfg.Engine, "--ctx", strconv.Itoa(a.cfg.Ctx)}
	if a.common.home != "" || os.Getenv("LCA_HOME") != "" {
		args = append(args, "--home", a.paths.Home)
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = a.paths.Home
	proc.Background(cmd)
	logPath := filepath.Join(a.paths.Logs, "provider.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = log, log
	err = cmd.Start()
	log.Close()
	if err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	fmt.Fprintln(a.out, "Starting local provider. Logs:", logPath)
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("stopped waiting; check lca serve status or use lca serve stop")
		case err := <-exited:
			return fmt.Errorf("provider exited during startup (%v): %s", err, engine.LogTail(logPath, 3))
		case <-time.After(300 * time.Millisecond):
			run, err := findProvider(ctx, a)
			if err != nil {
				return err
			}
			if run != nil {
				s, err := run.status(ctx)
				if err != nil {
					return err
				}
				if s.Context > 0 {
					printProvider(a, *run, s)
					return nil
				}
			}
		}
	}
}
