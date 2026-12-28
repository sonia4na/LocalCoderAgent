// Package agent runs the conversation loop: it sends the history to the local model, executes the tool
// calls the model asks for (after the permission policy has had its say), and feeds the results back until
// the model answers in plain text.
//
// The loop is built for small local models: every tool result is already size-capped, malformed calls are
// answered with a short explanation instead of an exception, repeated failures are cut short, and the
// history only ever grows (until it is compacted) so the engine's prompt cache stays valid.
package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/perm"
	"github.com/sonia4na/LocalCoderAgent/internal/session"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
	"github.com/sonia4na/LocalCoderAgent/internal/undo"
)

// Defaults for the per-turn guards.
const (
	DefaultMaxCalls = 60
	maxRepairs      = 3
	nudgeAfter      = 3
	stopAfter       = 5
)

// ErrInterrupted is returned by Run when the user cancelled the turn.
var ErrInterrupted = errors.New("interrupted")

// Config wires the agent to its collaborators.
type Config struct {
	Client  *llm.Client
	Env     *tools.Env
	Tools   *tools.Registry
	Policy  *perm.Policy
	Undo    *undo.Store      // optional
	Session *session.Session // optional
	UI      UI

	Ctx         int    // the engine's context window in tokens
	Effort      string // off | low | high | xhigh (default high)
	MaxCalls    int    // tool calls per turn (default 60)
	Interactive bool   // false: nothing may ask the user, so every approval is declined

	System      string // replaces the built-in system prompt (tests)
	SkipProject bool   // do not add the workspace snapshot to the first message (tests)
	Sampling    *llm.Sampling
	Now         func() time.Time
}

// TurnResult summarises one call of Run.
type TurnResult struct {
	Text      string // the model's final answer
	Steps     int    // model requests made
	ToolCalls int
	Repairs   int    // invalid tool requests
	Reason    string // why the turn ended when it was not a normal answer
}

type loopGuard struct {
	result string
	count  int
}

// Agent holds the conversation.
type Agent struct {
	cfg    Config
	ui     UI
	system string

	mu      sync.Mutex
	msgs    []llm.Message
	effort  string
	nextID  int
	lastUse int // server-reported tokens (prompt + completion) as of lastLen messages
	lastLen int
	// do not try to compact again until the history has this many messages (after a failed attempt)
	noCompactUntil int
	notes          []string // context to put in front of the next request (output of a !command)

	// per-turn state
	calls   int
	repairs int
	guard   map[string]*loopGuard
	stop    string
}

// New creates an agent, optionally continuing a stored history.
func New(cfg Config, history []llm.Message) *Agent {
	if cfg.UI == nil {
		cfg.UI = NopUI{}
	}
	if cfg.MaxCalls <= 0 {
		cfg.MaxCalls = DefaultMaxCalls
	}
	if cfg.Ctx <= 0 {
		cfg.Ctx = 32768
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	a := &Agent{cfg: cfg, ui: cfg.UI, effort: normEffort(cfg.Effort)}
	a.system = cfg.System
	if a.system == "" {
		a.system = SystemPrompt(cfg.Env.Root, cfg.Now())
	}
	a.msgs = RepairHistory(history)
	return a
}

func normEffort(e string) string {
	switch strings.ToLower(strings.TrimSpace(e)) {
	case "off", "none", "instant":
		return "off"
	case "low", "minimal":
		return "low"
	case "xhigh", "max":
		return "xhigh"
	}
	return "high"
}

func (a *Agent) Effort() string { a.mu.Lock(); defer a.mu.Unlock(); return a.effort }

func (a *Agent) SetEffort(e string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.effort = normEffort(e)
}

// History returns a copy of the stored messages (without the system prompt).
func (a *Agent) History() []llm.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Message(nil), a.msgs...)
}

// Note queues text that is placed in front of the user's next request, so the model sees what the user ran
// or looked at without an extra model round trip.
func (a *Agent) Note(text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if strings.TrimSpace(text) != "" {
		a.notes = append(a.notes, text)
	}
}

// SetEngine points the agent at a (re)started engine. The history stays; the next request re-processes
// it, since the new engine's cache is empty.
func (a *Agent) SetEngine(client *llm.Client, ctx int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.Client = client
	if ctx > 0 {
		a.cfg.Ctx = ctx
	}
	a.lastUse, a.lastLen = 0, 0
	a.noCompactUntil = 0
}

// Ctx returns the context window the agent plans for.
func (a *Agent) Ctx() int { a.mu.Lock(); defer a.mu.Unlock(); return a.cfg.Ctx }

// Reset forgets the conversation (the session file keeps what was said before).
func (a *Agent) Reset(s *session.Session) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.notes = nil
	a.msgs = nil
	a.lastUse, a.lastLen = 0, 0
	a.cfg.Session = s
	if a.cfg.Env.Todos != nil {
		a.cfg.Env.Todos.Set(nil)
	}
}

// Load replaces the conversation with a stored one (used by /resume).
func (a *Agent) Load(s *session.Session, msgs []llm.Message) {
	a.Reset(s)
	a.mu.Lock()
	a.msgs = RepairHistory(msgs)
	a.mu.Unlock()
}

// add appends a message to the history and the session file.
func (a *Agent) add(m llm.Message) {
	a.mu.Lock()
	a.msgs = append(a.msgs, m)
	a.mu.Unlock()
	if a.cfg.Session != nil {
		if err := a.cfg.Session.Append(m); err != nil {
			a.ui.Notice(Warn, "could not save the session: "+err.Error())
			a.cfg.Session = nil // say it once
		}
	}
}

func (a *Agent) newCallID() string {
	a.nextID++
	return fmt.Sprintf("call_%d_%d", a.cfg.Now().Unix()%100000, a.nextID)
}

// Run handles one user request until the model gives its final answer.
func (a *Agent) Run(ctx context.Context, request string) (res TurnResult, err error) {
	a.calls, a.repairs, a.stop = 0, 0, ""
	a.guard = map[string]*loopGuard{}
	defer func() { res.ToolCalls, res.Repairs = a.calls, a.repairs }()

	if a.cfg.Undo != nil {
		a.cfg.Undo.Begin(oneLine(request, 80))
	}

	text := request
	a.mu.Lock()
	first := len(a.msgs) == 0
	notes := a.notes
	a.notes = nil
	a.mu.Unlock()
	if len(notes) > 0 {
		text = strings.Join(notes, "\n\n") + "\n\n" + request
	}
	if first && !a.cfg.SkipProject {
		text = ProjectContext(ctx, a.cfg.Env, a.cfg.Tools) + "\n\n" + text
	}
	a.add(llm.Message{Role: "user", Content: text})

	var lengthHits, emptyHits int
	for {
		if a.calls >= a.cfg.MaxCalls {
			res.Reason = fmt.Sprintf("stopped after %d tool calls", a.calls)
			a.ui.Notice(Warn, res.Reason+". Say \"continue\" to let it keep going.")
			break
		}
		if err := a.fit(ctx); err != nil {
			if ctx.Err() != nil {
				return res, ErrInterrupted
			}
			return res, err
		}

		resp, err := a.complete(ctx)
		res.Steps++
		if err != nil {
			if ctx.Err() != nil {
				a.keepPartial(resp)
				return res, ErrInterrupted
			}
			return res, err
		}
		a.report(resp)

		msg := resp.Message
		msg.Role = "assistant"
		calls := msg.ToolCalls
		if resp.FinishReason == "length" {
			calls = nil
			msg.ToolCalls = nil
			msg.Reasoning = ""
		} else if len(calls) == 0 {
			if clean, fb := llm.ExtractToolCalls(msg.Content, a.cfg.Tools.Known); len(fb) > 0 {
				msg.Content, calls = clean, fb
			}
		}
		for i := range calls {
			calls[i].ID, calls[i].Type = a.newCallID(), "function"
		}
		msg.ToolCalls = calls

		switch {
		case resp.FinishReason == "length":
			lengthHits++
			if strings.TrimSpace(msg.Content) != "" {
				a.add(msg)
				a.setUsage(resp)
			}
			if lengthHits > 1 {
				res.Reason = "the reply was cut off twice"
				a.ui.Notice(Warn, "The model's reply was cut off twice (it hit the length limit). Try a smaller step, or /effort low.")
				res.Text = msg.Content
				a.ui.TurnEnd()
				return res, nil
			}
			a.ui.Notice(Warn, "The reply hit the length limit; asking the model to continue more briefly.")
			a.add(llm.Message{Role: "user", Content: "Your last reply was cut off because it was too long. Continue, more briefly. If you were writing a big file or edit, split it into smaller edit_file calls."})
			continue

		case len(calls) == 0 && strings.TrimSpace(msg.Content) == "":
			emptyHits++
			if emptyHits > 1 {
				res.Reason = "the model returned an empty reply"
				a.ui.Notice(Warn, "The model returned an empty reply twice. Try rephrasing, or /effort high.")
				a.ui.TurnEnd()
				return res, nil
			}
			a.ui.Notice(Info, "The model returned an empty reply; retrying once.")
			continue

		case len(calls) == 0:
			a.add(msg)
			a.setUsage(resp)
			res.Text = msg.Content
			a.ui.TurnEnd()
			return res, nil
		}

		a.add(msg)
		a.setUsage(resp)
		interrupted := a.execute(ctx, calls)
		if interrupted {
			return res, ErrInterrupted
		}
		if a.stop != "" {
			res.Reason = a.stop
			break
		}
	}
	a.ui.TurnEnd()
	return res, nil
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}

// keepPartial stores what the model had said when the user cancelled, so the conversation stays coherent.
func (a *Agent) keepPartial(resp llm.Response) {
	text := strings.TrimSpace(resp.Message.Content)
	if text == "" {
		return
	}
	a.add(llm.Message{Role: "assistant", Content: text + "\n\n[interrupted by the user]"})
}

func (a *Agent) setUsage(resp llm.Response) {
	if resp.Usage.PromptTokens <= 0 {
		return
	}
	a.mu.Lock()
	a.lastUse = resp.Usage.PromptTokens + resp.Usage.CompletionTokens
	a.lastLen = len(a.msgs)
	a.mu.Unlock()
}

func (a *Agent) report(resp llm.Response) {
	s := Stats{CtxMax: a.cfg.Ctx, Prompt: resp.Usage.PromptTokens, Output: resp.Usage.CompletionTokens,
		DecodeTPS: resp.Timings.PredictedPerSec, PrefillMS: resp.Timings.PromptMS}
	s.CtxUsed = resp.Usage.PromptTokens + resp.Usage.CompletionTokens
	switch {
	case resp.Usage.CachedTokens > 0 && resp.Usage.PromptTokens > 0:
		s.CacheHit = float64(resp.Usage.CachedTokens) / float64(resp.Usage.PromptTokens)
	case resp.Timings.CacheN+resp.Timings.PromptN > 0:
		s.CacheHit = float64(resp.Timings.CacheN) / float64(resp.Timings.CacheN+resp.Timings.PromptN)
	}
	a.ui.Stats(s)
}

// ---- talking to the model ----

func (a *Agent) sampling() llm.Sampling {
	if a.cfg.Sampling != nil {
		return *a.cfg.Sampling
	}
	if a.Effort() == "off" {
		return llm.Sampling{Temperature: 0.7, TopP: 0.8, TopK: 20}
	}
	return llm.Sampling{Temperature: 1.0, TopP: 0.95, TopK: 20}
}

func templateFor(effort string) map[string]any {
	if effort == "off" {
		return map[string]any{"enable_thinking": false}
	}
	return map[string]any{"enable_thinking": true, "reasoning_effort": effort, "preserve_thinking": true}
}

func (a *Agent) maxTokens() int {
	n := a.cfg.Ctx / 4
	if n > 16384 {
		n = 16384
	}
	if n < 2048 {
		n = 2048
	}
	return n
}

func (a *Agent) request() llm.Request {
	a.mu.Lock()
	msgs := make([]llm.Message, 0, len(a.msgs)+1)
	msgs = append(msgs, llm.Message{Role: "system", Content: a.system})
	msgs = append(msgs, a.msgs...)
	a.mu.Unlock()
	return llm.Request{
		Messages:  msgs,
		Tools:     a.cfg.Tools.Defs(),
		Sampling:  a.sampling(),
		MaxTokens: a.maxTokens(),
		Template:  templateFor(a.Effort()),
	}
}

// complete asks the model for the next message. If the engine says the prompt does not fit, the history is
// compacted and the request is retried.
func (a *Agent) complete(ctx context.Context) (llm.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := a.stream(ctx, a.request())
		var ae *llm.APIError
		if errors.As(err, &ae) && ae.IsContextExceeded() && attempt < 2 {
			a.ui.Notice(Warn, "The conversation no longer fits the model's window; compacting it.")
			if cerr := a.compact(ctx, true); cerr != nil {
				return resp, fmt.Errorf("the conversation is too long and could not be compacted: %w", cerr)
			}
			continue
		}
		return resp, err
	}
}

// stream sends one request and forwards the streamed text, reasoning and tool names to the UI.
func (a *Agent) stream(ctx context.Context, req llm.Request) (llm.Response, error) {
	var (
		rStart time.Time
		rChars int
		rDone  bool
	)
	endReasoning := func() {
		if !rStart.IsZero() && !rDone {
			rDone = true
			a.ui.ReasoningDone(time.Since(rStart), rChars/4)
		}
	}
	h := llm.Handler{
		OnReasoning: func(d string) {
			if rStart.IsZero() {
				rStart = time.Now()
			}
			rChars += len(d)
			a.ui.Reasoning(d)
		},
		OnText: func(d string) {
			endReasoning()
			a.ui.Text(d)
		},
		OnToolStart: func(_ int, name string) {
			endReasoning()
			a.ui.ToolStart(name)
		},
	}
	resp, err := a.cfg.Client.Chat(ctx, req, h)
	endReasoning()
	return resp, err
}
