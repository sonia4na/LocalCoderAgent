package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/sonia4na/LocalCoderAgent/internal/agent"
	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/engine"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/perm"
	"github.com/sonia4na/LocalCoderAgent/internal/repl"
	"github.com/sonia4na/LocalCoderAgent/internal/session"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
	"github.com/sonia4na/LocalCoderAgent/internal/ui"
	"github.com/sonia4na/LocalCoderAgent/internal/undo"
)

type chatOpts struct {
	print bool // answer once, print, exit
	cont  bool // continue the latest conversation in this folder
	yes   bool // accept the first-run defaults without asking
}

// maxStdin caps text piped into a request so it cannot fill the context window by itself.
const maxStdin = 256 << 10

// stdinWait is how long a request that was given on the command line waits for piped text before
// carrying on without it, so a parent process that leaves stdin open cannot hang lca.
const stdinWait = 2 * time.Second

// cmdChat is `lca`, `lca "request"` and `lca -p "request"`.
func cmdChat(args []string) int {
	fs := flag.NewFlagSet("lca", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	c := &common{}
	c.register(fs)
	var o chatOpts
	fs.BoolVar(&o.print, "p", false, "answer once, print the answer, and exit")
	fs.BoolVar(&o.print, "print", false, "same as -p")
	fs.BoolVar(&o.cont, "c", false, "continue the latest conversation in this folder")
	fs.BoolVar(&o.cont, "continue", false, "same as -c")
	fs.BoolVar(&o.yes, "y", false, "accept the first-run defaults without asking")
	fs.BoolVar(&o.yes, "yes", false, "same as -y")
	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	a, err := newApp(c, fs, true)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	defer a.close()
	return runChat(a, o, strings.Join(pos, " "))
}

func fail(a *app, err error) int {
	switch {
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(a.errw, "\nStopped. Run lca again to continue where it left off.")
		return repl.ExitInterrupted
	case errors.Is(err, catalog.ErrNoSpace):
		fmt.Fprintf(a.errw, "error: %v\nFree some space, or keep the models on another drive: lca config set models_dir D:\\lca-models\n", err)
	default:
		fmt.Fprintln(a.errw, "error:", err)
	}
	a.log.Error("lca failed", "err", err)
	return repl.ExitError
}

func isAuto(spec string) bool {
	spec = strings.TrimSpace(spec)
	return spec == "" || strings.EqualFold(spec, "auto")
}

func runChat(a *app, o chatOpts, prompt string) int {
	stdinTTY, stdoutTTY := ui.IsTerminal(os.Stdin), ui.IsTerminal(os.Stdout)
	printMode := o.print || !stdinTTY || !stdoutTTY
	ui.EnableVT(os.Stdout)
	ui.EnableVT(os.Stderr)
	if printMode {
		a.out = a.errw // stdout is for the answer only
	}
	if !stdinTTY {
		wait := time.Duration(0)
		if prompt != "" {
			wait = stdinWait
		}
		text, timedOut := readStdin(wait)
		if timedOut {
			fmt.Fprintf(a.errw, "note: nothing arrived on stdin within %s, so it was ignored. Use `< file` to pass a file in.\n", stdinWait)
		}
		switch {
		case text == "":
		case prompt == "":
			prompt = text
		default:
			prompt += "\n\n" + text
		}
	}
	if printMode && strings.TrimSpace(prompt) == "" {
		fmt.Fprintln(a.errw, "error: no request given. Use lca -p \"your request\" (or run lca in a terminal for the interactive session).")
		return repl.ExitError
	}
	st := ui.Style{On: ui.ColorOK(os.Stdout, a.cfg.NoColor) && (!printMode || ui.ColorOK(os.Stderr, a.cfg.NoColor))}
	interactive := !printMode

	ctx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stopSig()

	if run, err := findProvider(ctx, a); err != nil {
		return fail(a, err)
	} else if run != nil {
		shared := &sharedChat{run: *run}
		eng, err := shared.connect(ctx, a)
		if err != nil {
			return fail(a, err)
		}
		if interactive {
			fmt.Fprintln(a.out, st.Dim("  Connected to "+run.url()+" (shared model; lca serve stop to unload)."))
		}
		return chatSession(ctx, stopSig, a, o, prompt, st, interactive, shared, eng, shared.s.Model, nil)
	}

	info := hw.Probe(ctx)
	cands, err := engine.Candidates(info, a.cfg.Engine)
	if err != nil {
		return fail(a, err)
	}

	cm, bg, err := chooseModel(ctx, a, info, cands, st, o, interactive)
	if err != nil {
		return fail(a, err)
	}
	if bg == nil && interactive && !a.cfg.Offline && cm.Better != nil {
		// A stronger model was started earlier and not finished: carry on in the background.
		b := *cm.Better
		if rem := b.RemainingBytes(a.paths.Models); rem > 0 && rem < b.TotalBytes() {
			bg = startBackground(a, b, fmt.Sprintf("Resuming the %s download in the background.", b.Name))
		}
	}
	defer func() {
		if note := bg.stop(); note != "" {
			fmt.Fprintln(a.out, st.Dim(note))
		}
	}()

	// Prefer a working local variant over fetching a new backend on every launch.
	if installed := installedCandidates(a, cands); len(installed) > 0 {
		cands = installed
	} else if !a.cfg.Offline && !o.yes {
		if !interactive {
			return fail(a, errors.New("no matching engine is installed. Run: lca engine install"))
		}
		if !ask(a, fmt.Sprintf("Install the %s engine (%s download)?", cands[0].ID, humanBytes(cands[0].DownloadSize())), true) {
			return fail(a, errors.New("engine setup cancelled. Run lca engine install to set up later"))
		}
	}
	exe, err := prepareEngine(ctx, a, info, cands, false)
	if err != nil {
		return fail(a, err)
	}
	h, err := newHost(ctx, a, exe)
	if err != nil {
		return fail(a, err)
	}
	defer h.stop()

	ld := &loader{w: a.out, st: st, label: cm.Model.Name}
	if printMode {
		ld.tty = ui.IsTerminal(os.Stderr)
	} else {
		ld.tty = ui.IsTerminal(os.Stdout)
	}
	ld.tick(0)
	t0 := time.Now()
	eng, err := h.start(ctx, cm.Model, cm.Ctx, ld.tick, ld.note)
	ld.clear()
	if err != nil {
		var se *engine.StartError
		if errors.As(err, &se) {
			fmt.Fprintf(a.errw, "error: the model could not be started: %v\n", err)
			if se.Kind == engine.FailOOM {
				fmt.Fprintln(a.errw, "Try a smaller context (lca --ctx 32768) or a smaller model (lca use qwen3.5-4b).")
			}
			a.log.Error("engine start failed", "err", err, "tail", se.Tail)
			return repl.ExitError
		}
		return fail(a, err)
	}
	a.log.Info("engine ready", "model", cm.Model.ID, "ctx", eng.Ctx, "device", h.device.ID, "seconds", time.Since(t0).Seconds())
	if !printMode {
		where := "on " + h.device.ID
		if h.device.ID == "none" {
			where = "on the CPU"
		}
		fmt.Fprintln(a.out, st.Dim(fmt.Sprintf("  Ready in %.1f s %s", time.Since(t0).Seconds(), where)))
	}

	return chatSession(ctx, stopSig, a, o, prompt, st, interactive, h, eng, cm.Model.ID, bg)
}

func chatSession(ctx context.Context, stopSig context.CancelFunc, a *app, o chatOpts, prompt string, st ui.Style,
	interactive bool, h repl.Backend, eng repl.Engine, modelID string, bg *bgPull) int {
	env, err := tools.NewEnv(a.cwd, a.common.addDirs...)
	if err != nil {
		return fail(a, err)
	}
	store := session.NewStore(a.paths.Sessions, a.cwd)
	un, err := undo.Open(store.UndoDir())
	if err != nil {
		return fail(a, fmt.Errorf("cannot open the undo history: %w", err))
	}
	env.Recorder = un
	mode, _ := perm.ParseMode(a.cfg.Mode)
	pol := perm.New(env, mode)
	reg := tools.Default()

	var (
		sess    *session.Session
		history []llm.Message
	)
	if interactive {
		store.Prune(50)
	}
	if o.cont {
		if latest, ok := store.Latest(); ok {
			if sess, history, err = store.Open(latest.ID); err != nil {
				return fail(a, fmt.Errorf("cannot continue the last conversation: %w", err))
			}
		} else {
			fmt.Fprintln(a.out, st.Dim("  There is no earlier conversation in this folder; starting a new one."))
		}
	}
	if sess == nil && (interactive || o.cont) {
		if sess, err = store.Create(modelID, a.cwd); err != nil {
			return fail(a, fmt.Errorf("cannot save the conversation: %w", err))
		}
	}
	if sess != nil {
		defer func() { _ = sess.Close() }()
	}

	cfg := agent.Config{
		Client: eng.Client, Env: env, Tools: reg, Policy: pol, Undo: un, Session: sess,
		Ctx: eng.Ctx, Effort: a.cfg.Effort, MaxCalls: a.cfg.MaxToolCalls, Interactive: interactive,
	}

	if !interactive {
		in := ui.NewLineInput(strings.NewReader(""), os.Stderr)
		con := ui.NewConsole(ui.Options{Out: os.Stderr, Text: os.Stdout, Style: st, In: in, Quiet: !a.common.verbose})
		defer con.Close()
		cfg.UI = con
		return repl.Print(ctx, agent.New(cfg, history), con, env, os.Stdout, os.Stderr, prompt)
	}

	stopSig() // from here the session handles Ctrl+C itself
	return interactiveSession(a, st, cfg, history, sess, store, un, env, reg, pol, h, eng, bg, prompt)
}

// chooseModel settles which model to run, downloading what is missing. bg is a download that continues
// while the user works.
func chooseModel(ctx context.Context, a *app, info hw.Info, cands []engine.Variant, st ui.Style, o chatOpts, interactive bool) (cm chosenModel, bg *bgPull, err error) {
	cm, err = resolveModel(a, info)
	missing := errors.Is(err, catalog.ErrNotInstalled) || (err == nil && !cm.Model.Present(a.paths.Models))
	if err != nil && !missing {
		return cm, nil, err
	}
	if missing {
		switch {
		case isAuto(a.cfg.Model) && !interactive && !o.yes:
			return cm, nil, errors.New("no model is installed yet. Run lca in a terminal to set one up, or download one with: lca pull")
		case isAuto(a.cfg.Model):
			bg, err = firstRun(ctx, a, info, cands, st, o.yes)
		default:
			err = fetchExplicit(ctx, a, a.cfg.Model, o.yes, interactive)
		}
		if err != nil {
			return cm, nil, err
		}
		if cm, err = resolveModel(a, info); err != nil {
			return cm, nil, err
		}
	}
	return cm, bg, nil
}

var errDeclined = errors.New("the model was not downloaded. Use `lca use auto` to go back to the recommended one")

// fetchExplicit downloads the model the user chose by name.
func fetchExplicit(ctx context.Context, a *app, spec string, yes, interactive bool) error {
	if a.cfg.Offline {
		return fmt.Errorf("model %s is not installed and offline mode is on (copy it over with: lca import <file.gguf>)", spec)
	}
	if !yes {
		if !interactive {
			return fmt.Errorf("%s is not downloaded yet. Run: lca pull %s", spec, spec)
		}
		desc, size := spec, ""
		if m, ok := catalog.Find(spec); ok {
			desc, size = m.Label(), " ("+gibStr(m.TotalGiB())+")"
		}
		if !ask(a, fmt.Sprintf("%s%s is not downloaded yet. Download it now?", desc, size), true) {
			return errDeclined
		}
	}
	_, err := pullModel(ctx, a, spec)
	return err
}

// loader draws the "model is loading" line.
type loader struct {
	w     io.Writer
	st    ui.Style
	tty   bool
	label string
	shown bool
}

func (l *loader) tick(d time.Duration) {
	if !l.tty {
		if !l.shown {
			fmt.Fprintf(l.w, "Loading %s…\n", l.label)
			l.shown = true
		}
		return
	}
	fmt.Fprint(l.w, "\r"+l.st.Dim(fmt.Sprintf("  ◌ Loading %s… %ds", l.label, int(d.Seconds())))+"\x1b[K")
	l.shown = true
}

func (l *loader) clear() {
	if l.tty && l.shown {
		fmt.Fprint(l.w, "\r\x1b[K")
	}
	l.shown = false
}

func (l *loader) note(msg string) {
	l.clear()
	fmt.Fprintln(l.w, l.st.Yellow("  "+msg))
}

func interactiveSession(a *app, st ui.Style, cfg agent.Config, history []llm.Message, sess *session.Session,
	store *session.Store, un *undo.Store, env *tools.Env, reg *tools.Registry, pol *perm.Policy, h repl.Backend,
	eng repl.Engine, bg *bgPull, first string) int {

	in := ui.NewInput(os.Stdin, os.Stdout, filepath.Join(a.paths.Home, "history.jsonl"))
	con := ui.NewConsole(ui.Options{Out: os.Stdout, Style: st, In: in, Spinner: ui.IsTerminal(os.Stdout)})
	cfg.UI = con
	ag := agent.New(cfg, history)
	r := repl.New(repl.Options{
		Agent: ag, Env: env, Tools: reg, Policy: pol, Undo: un, Store: store, Session: sess, Con: con, In: in,
		Backend: h, Notices: bg.notices, Label: eng.Label, Ctx: eng.Ctx, Version: version, Resumed: history,
	})
	if warn := broadFolder(a.cwd); warn != "" {
		con.Say("%s", st.Yellow("  "+warn))
	}
	err := r.Run(context.Background(), first)

	in.Close()
	con.Close()
	if r.Session != nil && r.Session != sess {
		_ = r.Session.Close() // a session started by /clear or /resume
	}
	if err != nil && !errors.Is(err, io.EOF) {
		fmt.Fprintln(a.errw, "error:", err)
		return repl.ExitError
	}
	if len(ag.History()) > 0 {
		fmt.Fprintln(a.out, st.Dim("  Continue this conversation later with: lca -c"))
	}
	return repl.ExitOK
}

// broadFolder warns when the agent would work on a whole home folder or drive.
func broadFolder(cwd string) string {
	clean := filepath.Clean(cwd)
	if filepath.Dir(clean) == clean {
		return "You started lca at the top of a drive: the agent can read and change anything here. Open a project folder first."
	}
	if home, err := os.UserHomeDir(); err == nil && strings.EqualFold(clean, filepath.Clean(home)) {
		return "You started lca in your home folder: the agent can read and change anything here. Open a project folder first."
	}
	return ""
}

// readStdin reads piped input. With wait > 0 it gives up when nothing has arrived by then.
func readStdin(wait time.Duration) (text string, timedOut bool) {
	br := bufio.NewReader(os.Stdin)
	first := make(chan error, 1)
	go func() { _, err := br.Peek(1); first <- err }()
	var timeout <-chan time.Time
	if wait > 0 {
		timeout = time.After(wait)
	}
	select {
	case err := <-first:
		if err != nil {
			return "", false
		}
	case <-timeout:
		return "", true
	}
	b, _ := io.ReadAll(io.LimitReader(br, maxStdin+1))
	text = decodeText(b)
	if len(text) > maxStdin {
		text = strings.ToValidUTF8(text[:maxStdin], "") + "\n[input cut off at 256 KB]"
	}
	return strings.TrimSpace(text), false
}

// decodeText turns piped bytes into text, accepting the UTF-16 that Windows PowerShell can produce.
func decodeText(b []byte) string {
	switch {
	case len(b) >= 2 && b[0] == 0xff && b[1] == 0xfe:
		u := make([]uint16, 0, len(b)/2)
		for i := 2; i+1 < len(b); i += 2 {
			u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
		}
		return string(utf16.Decode(u))
	case len(b) >= 3 && b[0] == 0xef && b[1] == 0xbb && b[2] == 0xbf:
		return string(b[3:])
	}
	return string(b)
}
