// Package repl is the interactive session: the prompt, slash commands, @file and !command shortcuts, and
// the loop that hands each request to the agent.
package repl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/agent"
	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/perm"
	"github.com/sonia4na/LocalCoderAgent/internal/session"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
	"github.com/sonia4na/LocalCoderAgent/internal/ui"
	"github.com/sonia4na/LocalCoderAgent/internal/undo"
)

// Engine is a running model server the agent can talk to.
type Engine struct {
	Client *llm.Client
	Ctx    int
	Label  string
}

// ModelEntry is one installed model, for /model.
type ModelEntry struct {
	ID     string
	Label  string
	Note   string
	Active bool
}

// Backend lets the session change models without knowing how engines are started. When Switch fails it
// may still return the previous model's restarted engine (a new address), which the session adopts.
type Backend interface {
	Models() []ModelEntry
	Switch(ctx context.Context, id string) (Engine, error)
	Stopped() bool
	Restart(ctx context.Context) (Engine, error)
}

// Options wires a session together. Agent, Env, Tools, Policy, Con and In are required.
type Options struct {
	Agent   *agent.Agent
	Env     *tools.Env
	Tools   *tools.Registry
	Policy  *perm.Policy
	Undo    *undo.Store
	Store   *session.Store
	Session *session.Session
	Con     *ui.Console
	In      *ui.Input
	Backend Backend

	// Notices returns messages to show at the next prompt (for example "download finished").
	Notices func() []string
	Label   string // the model's name
	Ctx     int
	Version string
	// Resumed is the stored conversation being continued, if any.
	Resumed []llm.Message
	// Exit ends the process; os.Exit unless replaced (tests).
	Exit func(code int)
}

// REPL is an interactive session.
type REPL struct {
	Options

	mu         sync.Mutex
	cancel     context.CancelFunc // of the running request
	lastCtrlC  time.Time
	slowHinted bool
	undoHinted bool
}

// New prepares a session and hooks the prompt's completion and Ctrl+C handling up to it.
func New(o Options) *REPL {
	r := &REPL{Options: o}
	if r.Exit == nil {
		r.Exit = os.Exit
	}
	r.Con.Interrupt = r.interrupt
	r.In.Complete = r.complete
	return r
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (r *REPL) say(s string) { r.Con.Say("%s", s) }

func (r *REPL) banner() {
	st := r.Con.Style()
	head := "LocalCoderAgent"
	if r.Version != "" {
		head += " " + r.Version
	}
	var parts []string
	if r.Label != "" {
		parts = append(parts, r.Label)
	}
	if r.Ctx > 0 {
		parts = append(parts, "ctx "+kfmt(r.Ctx))
	}
	parts = append(parts, "mode "+string(r.Policy.Mode()))
	r.say(st.Bold(head) + st.Dim(" · "+strings.Join(parts, " · ")))
	r.say(st.Dim("  " + r.Env.Root))
	if len(r.Resumed) > 0 {
		r.recap(r.Resumed)
	}
	r.say(st.Dim("  Ask for anything. /help lists commands · @file attaches a file · !cmd runs a command · Ctrl+D exits"))
	r.say("")
}

func kfmt(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%dk", (n+512)/1024)
	}
	return fmt.Sprint(n)
}

// recap shows where a continued conversation stood.
func (r *REPL) recap(msgs []llm.Message) {
	st := r.Con.Style()
	var lastUser, lastAnswer string
	for _, m := range msgs {
		switch {
		case m.Role == "user":
			lastUser = userRequest(m.Content)
		case m.Role == "assistant" && strings.TrimSpace(m.Content) != "":
			lastAnswer = m.Content
		}
	}
	r.say(st.Dim(fmt.Sprintf("  Continuing a conversation of %d messages.", len(msgs))))
	if lastUser != "" {
		r.say(st.Dim("  You:       " + oneLine(lastUser, 100)))
	}
	if lastAnswer != "" {
		r.say(st.Dim("  Assistant: " + oneLine(lastAnswer, 100)))
	}
}

// userRequest strips the project snapshot and attachments from a stored user message.
func userRequest(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "<project") {
		if i := strings.LastIndex(s, "\n\n"); i >= 0 {
			s = s[i+2:]
		}
	}
	if i := strings.Index(s, "\n\nAttached by the user:"); i >= 0 {
		s = s[:i]
	}
	return s
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}

// Run reads requests until the user exits. first, when not empty, is handled before the first prompt.
func (r *REPL) Run(ctx context.Context, first string) error {
	stop := r.watchSignals()
	defer stop()
	r.banner()
	if first = strings.TrimSpace(first); first != "" {
		if r.dispatch(ctx, first) {
			return nil
		}
	}
	prompt := r.Con.Style().Bold(r.Con.Style().Cyan("› "))
	for ctx.Err() == nil {
		r.showNotices()
		line, err := r.In.ReadLine(prompt, "")
		switch {
		case errors.Is(err, ui.ErrInterrupt):
			if time.Since(r.lastCtrlC) < 2*time.Second {
				return nil
			}
			r.lastCtrlC = time.Now()
			r.say(r.Con.Style().Dim("  Press Ctrl+C again to exit (or Ctrl+D, or /exit)."))
			continue
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		r.lastCtrlC = time.Time{}
		r.In.AddHistory(line)
		if r.dispatch(ctx, line) {
			return nil
		}
	}
	return nil
}

func (r *REPL) showNotices() {
	if r.Notices == nil {
		return
	}
	for _, n := range r.Notices() {
		r.say(r.Con.Style().Dim("  · " + n))
	}
}

var commandWordRE = regexp.MustCompile(`^/[A-Za-z?-]*$`)

// dispatch handles one line of input. It reports whether the session should end.
func (r *REPL) dispatch(ctx context.Context, line string) bool {
	switch {
	case commandWordRE.MatchString(strings.Fields(line)[0]):
		return r.command(ctx, line)
	case strings.HasPrefix(line, "!"):
		r.shell(ctx, strings.TrimSpace(line[1:]))
	default:
		r.send(ctx, line)
	}
	return false
}

// watchSignals turns Ctrl+C (delivered as a signal while a request runs) into a cancellation.
func (r *REPL) watchSignals() func() {
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-sig:
				r.interrupt()
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(sig)
		close(done)
	}
}

// interrupt cancels the running request. With nothing running and no keyboard to read Ctrl+C from (input
// is a pipe), it ends the program.
func (r *REPL) interrupt() {
	r.mu.Lock()
	c := r.cancel
	r.mu.Unlock()
	switch {
	case c != nil:
		c()
	case !r.In.TTY():
		r.Exit(130)
	}
}

// running runs fn with a context that Ctrl+C cancels.
func (r *REPL) running(ctx context.Context, fn func(ctx context.Context)) {
	tctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.cancel = cancel
	r.mu.Unlock()
	r.In.Running(true)
	defer func() {
		r.In.Running(false)
		r.mu.Lock()
		r.cancel = nil
		r.mu.Unlock()
		cancel()
	}()
	fn(tctx)
}

func (r *REPL) lastSeq() int {
	if r.Undo == nil {
		return 0
	}
	sum, _ := r.Undo.Last()
	return sum.Seq
}

// Restart only before a new request. Replaying a failed turn could repeat a command or edit.
func (r *REPL) ensureEngine(ctx context.Context) error {
	if r.Backend == nil || !r.Backend.Stopped() {
		return nil
	}
	r.say(r.Con.Style().Yellow("  The engine stopped. Reloading " + r.Label + "..."))
	stop := r.Con.Busy("restarting the engine")
	defer stop()
	eng, err := r.Backend.Restart(ctx)
	if err != nil {
		return fmt.Errorf("could not restart the engine: %w", err)
	}
	r.Agent.SetEngine(eng.Client, eng.Ctx)
	r.Label, r.Ctx = eng.Label, eng.Ctx
	return nil
}

// send gives a request to the agent and shows how it went.
func (r *REPL) send(ctx context.Context, line string) {
	st := r.Con.Style()
	text, names := expandMentions(r.Env, line)
	if len(names) > 0 {
		r.say(st.Dim("  + attached " + strings.Join(names, ", ")))
	}
	before := r.lastSeq()
	var err error
	r.running(ctx, func(tctx context.Context) {
		if err = r.ensureEngine(tctx); err != nil {
			return
		}
		r.Con.BeginTurn()
		_, err = r.Agent.Run(tctx, text)
	})
	r.Con.Idle()
	switch {
	case errors.Is(err, agent.ErrInterrupted), errors.Is(err, context.Canceled):
		r.say(st.Dim("  Stopped. Changes already made are kept; /undo reverts them."))
	case err != nil:
		r.say(st.Red("  ✗ " + describe(err)))
	default:
		r.Con.Footer(r.changeSummary(before))
		r.slowHint()
	}
	r.say("")
}

// changeSummary describes the files the last request changed ("2 files +24 −2"), or "" if it changed none.
func (r *REPL) changeSummary(before int) string {
	if r.Undo == nil {
		return ""
	}
	sum, ok := r.Undo.Last()
	if !ok || sum.Seq == before {
		return ""
	}
	n := len(sum.Files)
	s := fmt.Sprintf("%d file%s +%d −%d", n, plural(n), sum.Added, sum.Removed)
	if !r.undoHinted {
		r.undoHinted = true
		s += " (/undo reverts)"
	}
	return s
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// slowHint tells the user once when generation is slow, and what to do about it.
func (r *REPL) slowHint() {
	st, ok := r.Con.LastStats()
	if r.slowHinted || !ok || st.Output < 30 || st.DecodeTPS <= 0 || st.DecodeTPS >= 8 {
		return
	}
	r.slowHinted = true
	r.say(r.Con.Style().Yellow(fmt.Sprintf("  ! Generation is slow here (%.0f tok/s). /effort low gives faster answers; `lca models` shows lighter models.", st.DecodeTPS)))
}

func describe(err error) string {
	msg := err.Error()
	low := strings.ToLower(msg)
	if strings.Contains(low, "connection refused") || strings.Contains(low, "actively refused") ||
		strings.Contains(low, "forcibly closed") || strings.Contains(low, "unexpected eof") {
		return "The model engine stopped responding. In an interactive session the next message reloads an exited engine. Check changes before retrying."
	}
	return msg
}

// shell runs "!command" for the user and lets the model see the result on the next request.
func (r *REPL) shell(ctx context.Context, command string) {
	st := r.Con.Style()
	if command == "" {
		r.say(st.Dim("  Type a command after !, for example: !git status"))
		return
	}
	var res tools.Result
	r.running(ctx, func(tctx context.Context) {
		stop := r.Con.Busy(clip(command, 60))
		defer stop()
		res = r.runShell(tctx, command)
	})
	r.Con.Idle()
	body := res.Output
	trailer := ""
	if i := strings.LastIndex(body, "\n["); i >= 0 {
		body, trailer = body[:i], strings.TrimSpace(body[i:])
	}
	lines := strings.Split(strings.TrimRight(body, "\r\n"), "\n")
	if len(lines) > 60 {
		r.say(st.Dim(fmt.Sprintf("  … %d earlier lines", len(lines)-60)))
		lines = lines[len(lines)-60:]
	}
	for _, l := range lines {
		r.say(st.Dim("  " + clip(l, 200)))
	}
	if trailer != "" {
		r.say(st.Dim("  " + trailer))
	}
	r.Agent.Note(fmt.Sprintf("The user ran `%s` in their terminal. Output:\n```\n%s\n```", command, strings.TrimSpace(res.Output)))
	r.say(st.Dim("  (the model will see this output with your next message)"))
	r.say("")
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
