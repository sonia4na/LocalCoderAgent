package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/engine"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/netguard"
	"github.com/sonia4na/LocalCoderAgent/internal/repl"
)

// host owns the running llama-server and can swap the model it serves. It implements repl.Backend.
type host struct {
	a      *app
	info   hw.Info
	exe    string
	device engine.Device
	shared bool

	mu    sync.Mutex
	srv   *engine.Server
	model catalog.Model
	ctx   int

	extra []string // additional llama-server arguments (set by `lca bench` for tuning experiments)
}

func newHost(ctx context.Context, a *app, exe string) (*host, error) {
	h := &host{a: a, exe: exe}
	if err := h.refreshDevice(ctx); err != nil {
		return nil, err
	}
	return h, nil
}

// Sample after downloads and after releasing the previous model, not while it still owns VRAM.
func (h *host) refreshDevice(ctx context.Context) error {
	devs, err := engine.ListDevices(ctx, h.exe)
	if err != nil {
		return fmt.Errorf("the engine cannot list its devices: %w", err)
	}
	h.info = hw.Probe(ctx)
	h.device = engine.PickDevice(devs, h.info, h.a.cfg.Engine)
	if h.device.ID == "none" {
		h.info.GPUs = nil
	}
	return nil
}

// Diagnostics must never start a download, even when the user's session is online.
func localHost(ctx context.Context, a *app) (*host, error) {
	a.cfg.Offline = true
	info := hw.Probe(ctx)
	cands, err := engine.Candidates(info, a.cfg.Engine)
	if err != nil {
		return nil, err
	}
	exe, err := prepareEngine(ctx, a, info, cands, false)
	if err != nil {
		return nil, err
	}
	return newHost(ctx, a, exe)
}

// fitCtx is the largest context (at most want) whose estimated memory use fits this computer.
func (h *host) fitCtx(m catalog.Model, want int) int {
	if want <= 0 {
		want = m.DefaultCtx()
	}
	limit := 0.9 * catalog.ComputeBudget(h.info).UsableGiB
	ctx := want
	for ctx/2 >= catalog.MinCtx && m.NeedGiB(ctx) > limit {
		ctx /= 2
	}
	return ctx
}

func (h *host) tuningPath(m catalog.Model, ctx int) string {
	key := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s\n%d", engine.Build, h.exe, h.info.CPUName, h.device.Name, m.ID, m.Path, ctx)
	return filepath.Join(h.a.paths.Cache, fmt.Sprintf("tuned-%x.txt", sha256.Sum256([]byte(key))))
}

func (h *host) spec(m catalog.Model, ctx int) string {
	s := h.a.cfg.Spec
	if s == "auto" {
		path := h.tuningPath(m, ctx)
		data, err := os.ReadFile(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return "none"
		case err != nil:
			fmt.Fprintln(h.a.errw, "warning: cannot read tuning result:", err)
			return "none"
		}
		s = strings.TrimSpace(string(data))
		if s != "none" && s != "ngram" && s != "mtp" {
			fmt.Fprintln(h.a.errw, "warning: invalid tuning result in", path)
			return "none"
		}
	}
	if s == "mtp" && !m.MTP {
		return "none"
	}
	return s
}

// start launches the engine for a model. tick is called about once a second while it loads and notice
// reports automatic fallbacks (a smaller context, dropped tuning flags).
func (h *host) start(ctx context.Context, m catalog.Model, want int, tick func(time.Duration), notice func(string)) (repl.Engine, error) {
	opts := engine.Options{
		ModelPath:    m.MainPath(h.a.paths.Models),
		Device:       h.device.ID,
		FitTargetMiB: h.device.FitTargetMiB,
		Ctx:          want,
		Spec:         h.spec(m, want),
		Caps:         engine.Caps{MoE: m.MoE, Engram: m.Engram, MTP: m.MTP},
		Extra:        h.extra,
	}
	if h.shared {
		opts.Extra = append(opts.Extra, "--alias", publicModelID(m.ID))
	}
	srv, used, err := engine.StartWithFallback(ctx, h.exe, opts, filepath.Join(h.a.paths.Logs, "engine.log"), tick, notice)
	if err != nil {
		return repl.Engine{}, err
	}
	h.mu.Lock()
	h.srv, h.model, h.ctx = srv, m, used.Ctx
	h.mu.Unlock()
	return repl.Engine{
		Client: &llm.Client{BaseURL: srv.BaseURL, APIKey: srv.APIKey, HTTP: netguard.LoopbackClient()},
		Ctx:    used.Ctx,
		Label:  m.Label(),
	}, nil
}

func (h *host) stop() {
	h.mu.Lock()
	srv := h.srv
	h.srv = nil
	h.mu.Unlock()
	if srv != nil {
		srv.Stop()
	}
}

func (h *host) Stopped() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.srv == nil {
		return true
	}
	select {
	case <-h.srv.Exited():
		return true
	default:
		return false
	}
}

func (h *host) Restart(ctx context.Context) (repl.Engine, error) {
	h.mu.Lock()
	m, size := h.model, h.ctx
	h.mu.Unlock()
	h.stop()
	if err := h.refreshDevice(ctx); err != nil {
		return repl.Engine{}, err
	}
	return h.start(ctx, m, size, nil, nil)
}

func (h *host) current() catalog.Model {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.model
}

// Models lists the installed models for /model.
func (h *host) Models() []repl.ModelEntry {
	cur := h.current()
	var out []repl.ModelEntry
	for _, m := range catalog.Installed(h.a.paths.Models) {
		note := fmt.Sprintf("%.1f GiB", m.TotalGiB())
		if m.Path != "" {
			note = fmt.Sprintf("%.1f GiB, your file", m.ResidentGiB)
		}
		out = append(out, repl.ModelEntry{ID: m.ID, Label: m.Label(), Note: note, Active: m.ID == cur.ID})
	}
	return out
}

// Switch stops the engine and starts it on another installed model. If the new one cannot start, the
// previous model is brought back so the session keeps working.
func (h *host) Switch(ctx context.Context, id string) (repl.Engine, error) {
	var next catalog.Model
	found := false
	for _, m := range catalog.Installed(h.a.paths.Models) {
		if strings.EqualFold(m.ID, id) {
			next, found = m, true
		}
	}
	if !found {
		return repl.Engine{}, fmt.Errorf("%s is not installed", id)
	}
	prev := h.current()
	h.mu.Lock()
	prevCtx := h.ctx
	h.mu.Unlock()
	h.stop()
	if err := h.refreshDevice(ctx); err != nil {
		return repl.Engine{}, err
	}
	want := h.a.cfg.Ctx
	eng, err := h.start(ctx, next, h.fitCtx(next, want), nil, nil)
	if err == nil {
		return eng, nil
	}
	if ctx.Err() == nil && prev.ID != "" {
		if restored, rerr := h.start(ctx, prev, prevCtx, nil, nil); rerr == nil {
			return restored, fmt.Errorf("%s could not start (%s); still using %s", next.Label(), startReason(err), prev.Label())
		}
	}
	return repl.Engine{}, fmt.Errorf("%s could not start: %s", next.Label(), startReason(err))
}

// startReason is a short cause for a failed engine launch.
func startReason(err error) string {
	var se *engine.StartError
	if errors.As(err, &se) {
		return se.Error()
	}
	return err.Error()
}
