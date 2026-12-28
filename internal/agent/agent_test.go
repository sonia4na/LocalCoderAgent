package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/perm"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
	"github.com/sonia4na/LocalCoderAgent/internal/undo"
)

// ---- a scripted OpenAI-compatible server ----

type call struct{ name, args string }

type step struct {
	reasoning string
	text      string
	calls     []call
	finish    string // default: "tool_calls" when there are calls, else "stop"
	status    int    // non-zero: reply with this HTTP error instead
	errType   string
	slow      bool // stream the text slowly (for cancellation tests)
	prompt    int  // usage.prompt_tokens (default 100)
}

type server struct {
	t     *testing.T
	ts    *httptest.Server
	mu    sync.Mutex
	steps []step
	reqs  []map[string]any
	reply func(n int, req map[string]any) *step // optional dynamic script
}

func newServer(t *testing.T, steps ...step) *server {
	s := &server{t: t, steps: steps}
	s.ts = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.ts.Close)
	return s
}

func (s *server) client() *llm.Client { return &llm.Client{BaseURL: s.ts.URL, HTTP: s.ts.Client()} }

func (s *server) requests() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.reqs...)
}

func (s *server) handle(w http.ResponseWriter, r *http.Request) {
	var req map[string]any
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	s.mu.Lock()
	n := len(s.reqs)
	s.reqs = append(s.reqs, req)
	var st step
	switch {
	case s.reply != nil:
		if p := s.reply(n, req); p != nil {
			st = *p
		}
	case n < len(s.steps):
		st = s.steps[n]
	default:
		st = step{text: "(script exhausted)"}
	}
	s.mu.Unlock()

	if st.status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st.status)
		fmt.Fprintf(w, `{"error":{"code":%d,"message":"scripted failure","type":%q}}`, st.status, st.errType)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	f := w.(http.Flusher)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		f.Flush()
	}
	delta := func(d map[string]any, finish any) {
		send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": d, "finish_reason": finish}}})
	}
	delta(map[string]any{"role": "assistant", "content": nil}, nil)
	if st.reasoning != "" {
		delta(map[string]any{"reasoning_content": st.reasoning}, nil)
	}
	if st.text != "" {
		if st.slow {
			for _, word := range strings.SplitAfter(st.text, " ") {
				delta(map[string]any{"content": word}, nil)
				time.Sleep(30 * time.Millisecond)
			}
		} else {
			delta(map[string]any{"content": st.text}, nil)
		}
	}
	for i, c := range st.calls {
		delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": fmt.Sprintf("srv_%d", i), "type": "function", "function": map[string]any{"name": c.name, "arguments": ""}}}}, nil)
		delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "function": map[string]any{"arguments": c.args}}}}, nil)
	}
	finish := st.finish
	if finish == "" {
		finish = "stop"
		if len(st.calls) > 0 {
			finish = "tool_calls"
		}
	}
	delta(map[string]any{}, finish)
	prompt := st.prompt
	if prompt == 0 {
		prompt = 100
	}
	send(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": prompt, "completion_tokens": 20, "prompt_tokens_details": map[string]any{"cached_tokens": prompt / 2}},
		"timings": map[string]any{"cache_n": prompt / 2, "prompt_n": prompt / 2, "predicted_per_second": 42.0}})
	fmt.Fprint(w, "data: [DONE]\n\n")
	f.Flush()
}

// ---- a recording UI ----

type testUI struct {
	NopUI
	mu         sync.Mutex
	text       strings.Builder
	runs       []string
	results    []tools.Result
	notices    []string
	stats      []Stats
	approvals  []Approval
	decide     func(Approval) Decision
	reasonings int
}

func (u *testUI) Text(d string)    { u.mu.Lock(); u.text.WriteString(d); u.mu.Unlock() }
func (u *testUI) Reasoning(string) { u.mu.Lock(); u.reasonings++; u.mu.Unlock() }
func (u *testUI) ToolRun(c Call)   { u.mu.Lock(); u.runs = append(u.runs, c.Summary); u.mu.Unlock() }
func (u *testUI) ToolResult(_ Call, r tools.Result, _ time.Duration) {
	u.mu.Lock()
	u.results = append(u.results, r)
	u.mu.Unlock()
}
func (u *testUI) Notice(_ int, m string) {
	u.mu.Lock()
	u.notices = append(u.notices, m)
	u.mu.Unlock()
}
func (u *testUI) Stats(s Stats) { u.mu.Lock(); u.stats = append(u.stats, s); u.mu.Unlock() }
func (u *testUI) Approve(_ context.Context, a Approval) Decision {
	u.mu.Lock()
	u.approvals = append(u.approvals, a)
	d := u.decide
	u.mu.Unlock()
	if d == nil {
		return Decision{}
	}
	return d(a)
}

// ---- helpers ----

type rig struct {
	t    *testing.T
	root string
	srv  *server
	ui   *testUI
	ag   *Agent
	undo *undo.Store
	env  *tools.Env
}

func newRig(t *testing.T, mode perm.Mode, interactive bool, steps ...step) *rig {
	t.Helper()
	root := t.TempDir()
	env, err := tools.NewEnv(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := undo.Open(filepath.Join(t.TempDir(), "undo"))
	if err != nil {
		t.Fatal(err)
	}
	env.Recorder = st
	srv := newServer(t, steps...)
	ui := &testUI{}
	cfg := Config{
		Client: srv.client(), Env: env, Tools: tools.Default(), Policy: perm.New(env, mode), Undo: st, UI: ui,
		Ctx: 32768, Interactive: interactive, SkipProject: true, System: "You are a test.",
	}
	return &rig{t: t, root: env.Root, srv: srv, ui: ui, ag: New(cfg, nil), undo: st, env: env}
}

func (r *rig) file(name, content string) {
	r.t.Helper()
	p := filepath.Join(r.root, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) read(name string) string {
	b, err := os.ReadFile(filepath.Join(r.root, name))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func (r *rig) run(msg string) (TurnResult, error) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return r.ag.Run(ctx, msg)
}

func roles(msgs []llm.Message) string {
	var s []string
	for _, m := range msgs {
		s = append(s, m.Role)
	}
	return strings.Join(s, ",")
}

func jsonArgs(kv map[string]any) string { b, _ := json.Marshal(kv); return string(b) }

// ---- tests ----

func TestReadThenAnswer(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true,
		step{reasoning: "let me look", calls: []call{{"read_file", `{"path":"hello.txt"}`}}},
		step{text: "It says hello."})
	r.file("hello.txt", "hello world\n")

	res, err := r.run("what is in hello.txt?")
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "It says hello." || res.Steps != 2 || res.ToolCalls != 1 {
		t.Fatalf("result: %+v", res)
	}
	h := r.ag.History()
	if roles(h) != "user,assistant,tool,assistant" {
		t.Fatalf("roles: %s", roles(h))
	}
	if !strings.Contains(h[2].Content, "hello world") || h[2].ToolCallID != h[1].ToolCalls[0].ID {
		t.Fatalf("tool message: %+v", h[2])
	}
	if h[1].Reasoning != "let me look" {
		t.Errorf("reasoning should be kept in history, got %q", h[1].Reasoning)
	}
	if r.ui.text.String() != "It says hello." || len(r.ui.runs) != 1 || r.ui.runs[0] != "read_file hello.txt" {
		t.Errorf("ui: text=%q runs=%v", r.ui.text.String(), r.ui.runs)
	}
	if len(r.ui.approvals) != 0 {
		t.Error("reads must not ask for approval")
	}
	if len(r.ui.stats) != 2 || r.ui.stats[0].CacheHit != 0.5 || r.ui.stats[0].DecodeTPS != 42 {
		t.Errorf("stats: %+v", r.ui.stats)
	}

	reqs := r.srv.requests()
	second := reqs[1]["messages"].([]any)
	if len(second) != 4 { // system + user + assistant + tool
		t.Errorf("second request has %d messages", len(second))
	}
	if second[0].(map[string]any)["role"] != "system" {
		t.Error("system prompt must be first")
	}
	if kw := reqs[0]["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != true || kw["reasoning_effort"] != "high" {
		t.Errorf("template kwargs: %v", kw)
	}
	if len(reqs[0]["tools"].([]any)) != 8 {
		t.Error("tools missing from the request")
	}
}

func TestEditNeedsApprovalAndIsUndoable(t *testing.T) {
	edit := jsonArgs(map[string]any{"path": "a.txt", "old_string": "two", "new_string": "TWO"})

	t.Run("approved", func(t *testing.T) {
		r := newRig(t, perm.ModeAsk, true, step{calls: []call{{"edit_file", edit}}}, step{text: "done"})
		r.file("a.txt", "one\ntwo\n")
		r.ui.decide = func(a Approval) Decision {
			if a.Preview == nil || !strings.Contains(a.Preview.Diff, "+TWO") || !a.CanAlways {
				t.Errorf("approval request: %+v", a)
			}
			return Decision{Allow: true}
		}
		if _, err := r.run("change two"); err != nil {
			t.Fatal(err)
		}
		if r.read("a.txt") != "one\nTWO\n" {
			t.Fatalf("file: %q", r.read("a.txt"))
		}
		if res, err := r.undo.Undo(); err != nil || len(res.Restored) != 1 || res.Label != "change two" {
			t.Fatalf("undo: %+v %v", res, err)
		}
		if r.read("a.txt") != "one\ntwo\n" {
			t.Fatal("undo did not restore the file")
		}
	})

	t.Run("declined with a reason", func(t *testing.T) {
		r := newRig(t, perm.ModeAsk, true, step{calls: []call{{"edit_file", edit}}}, step{text: "ok, I will not"})
		r.file("a.txt", "one\ntwo\n")
		r.ui.decide = func(Approval) Decision { return Decision{Reason: "use uppercase TWO only in docs"} }
		if _, err := r.run("change two"); err != nil {
			t.Fatal(err)
		}
		if r.read("a.txt") != "one\ntwo\n" {
			t.Fatal("a declined edit must not be applied")
		}
		tool := r.ag.History()[2]
		if !strings.Contains(tool.Content, "declined") || !strings.Contains(tool.Content, "use uppercase TWO only in docs") {
			t.Errorf("the model should hear the reason: %q", tool.Content)
		}
	})

	t.Run("non-interactive declines", func(t *testing.T) {
		r := newRig(t, perm.ModeAsk, false, step{calls: []call{{"edit_file", edit}}}, step{text: "cannot"})
		r.file("a.txt", "one\ntwo\n")
		r.run("change two")
		if r.read("a.txt") != "one\ntwo\n" || !strings.Contains(r.ag.History()[2].Content, "cannot ask") {
			t.Errorf("history: %+v", r.ag.History()[2])
		}
	})

	t.Run("edit mode applies without asking", func(t *testing.T) {
		r := newRig(t, perm.ModeEdit, true, step{calls: []call{{"edit_file", edit}}}, step{text: "done"})
		r.file("a.txt", "one\ntwo\n")
		r.run("change two")
		if r.read("a.txt") != "one\nTWO\n" || len(r.ui.approvals) != 0 {
			t.Errorf("file %q approvals %d", r.read("a.txt"), len(r.ui.approvals))
		}
	})

	t.Run("an edit that cannot apply is reported to the model, not the user", func(t *testing.T) {
		bad := jsonArgs(map[string]any{"path": "a.txt", "old_string": "does not exist", "new_string": "x"})
		r := newRig(t, perm.ModeAsk, true, step{calls: []call{{"edit_file", bad}}}, step{text: "oops"})
		r.file("a.txt", "one\ntwo\n")
		r.run("x")
		if len(r.ui.approvals) != 0 {
			t.Error("the user should not be asked to approve an edit that cannot apply")
		}
		if !strings.Contains(r.ag.History()[2].Content, "ERROR") {
			t.Errorf("tool message: %q", r.ag.History()[2].Content)
		}
	})
}

func TestAlwaysAllowIsRemembered(t *testing.T) {
	e := func(old, nw string) string {
		return jsonArgs(map[string]any{"path": "a.txt", "old_string": old, "new_string": nw})
	}
	r := newRig(t, perm.ModeAsk, true,
		step{calls: []call{{"edit_file", e("one", "1")}}},
		step{calls: []call{{"edit_file", e("two", "2")}}},
		step{text: "done"})
	r.file("a.txt", "one\ntwo\n")
	r.ui.decide = func(Approval) Decision { return Decision{Allow: true, Always: true} }
	r.run("go")
	if r.read("a.txt") != "1\n2\n" || len(r.ui.approvals) != 1 {
		t.Errorf("file %q, approvals %d (want 1)", r.read("a.txt"), len(r.ui.approvals))
	}
}

func TestUserCanEditTheCommand(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true,
		step{calls: []call{{"run_command", `{"command":"go version && echo original"}`}}}, step{text: "ok"})
	r.ui.decide = func(a Approval) Decision {
		if a.Command != "go version && echo original" {
			t.Errorf("approval command: %q", a.Command)
		}
		return Decision{Allow: true, Command: "echo edited"}
	}
	r.run("run it")
	out := r.ag.History()[2].Content
	if !strings.Contains(out, "edited") || strings.Contains(out, "original") || !strings.Contains(out, "the user changed the command") {
		t.Errorf("tool output: %q", out)
	}
}

func TestMalformedCallsAreRepairedThenGiveUp(t *testing.T) {
	r := newRig(t, perm.ModeEdit, true,
		step{calls: []call{{"edit_file", `{"path":"a.txt"}`}}},
		step{calls: []call{{"edit_file", jsonArgs(map[string]any{"path": "a.txt", "old_string": "one", "new_string": "1"})}}},
		step{text: "fixed"})
	r.file("a.txt", "one\n")
	if _, err := r.run("x"); err != nil {
		t.Fatal(err)
	}
	h := r.ag.History()
	if !strings.Contains(h[2].Content, "Usage: edit_file(") || !strings.Contains(h[2].Content, "old_string") {
		t.Errorf("a malformed call should get a usage hint: %q", h[2].Content)
	}
	if r.read("a.txt") != "1\n" {
		t.Errorf("the repaired call should have applied: %q", r.read("a.txt"))
	}

	// the model never gets it right
	bad := step{calls: []call{{"edit_file", `{"path":"a.txt"}`}}}
	r2 := newRig(t, perm.ModeEdit, true, bad, bad, bad, bad, bad, bad)
	res, err := r2.run("x")
	if err != nil || !strings.Contains(res.Reason, "malformed") {
		t.Fatalf("want a stop for malformed calls, got %+v, %v", res, err)
	}
	if n := len(r2.srv.requests()); n > 5 {
		t.Errorf("too many requests: %d", n)
	}
	checkPaired(t, r2.ag.History())
}

// checkPaired asserts every tool call has exactly one result directly after its assistant message.
func checkPaired(t *testing.T, h []llm.Message) {
	t.Helper()
	for i, m := range h {
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		for k, c := range m.ToolCalls {
			if i+1+k >= len(h) || h[i+1+k].Role != "tool" || h[i+1+k].ToolCallID != c.ID {
				t.Fatalf("call %s at %d has no result in place: %s", c.ID, i, roles(h))
			}
		}
	}
}

func TestUnknownToolListsTheRealOnes(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true, step{calls: []call{{"open_browser", `{}`}}}, step{text: "ok"})
	r.run("x")
	if c := r.ag.History()[2].Content; !strings.Contains(c, "unknown tool") || !strings.Contains(c, "read_file") {
		t.Errorf("tool message: %q", c)
	}
}

func TestFallbackParserRunsToolsFoundInText(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true,
		step{text: "I'll read it.\n<tool_call>\n{\"name\": \"read_file\", \"arguments\": {\"path\": \"a.txt\"}}\n</tool_call>"},
		step{text: "done"})
	r.file("a.txt", "alpha\n")
	res, err := r.run("x")
	if err != nil || res.ToolCalls != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	h := r.ag.History()
	if len(h[1].ToolCalls) != 1 || strings.Contains(h[1].Content, "tool_call") || !strings.Contains(h[2].Content, "alpha") {
		t.Errorf("history: %+v", h)
	}
}

func TestParallelReadsKeepOrder(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true,
		step{calls: []call{{"read_file", `{"path":"a.txt"}`}, {"read_file", `{"path":"b.txt"}`}, {"grep", `{"pattern":"beta"}`}}},
		step{text: "done"})
	r.file("a.txt", "alpha\n")
	r.file("b.txt", "beta\n")
	if _, err := r.run("x"); err != nil {
		t.Fatal(err)
	}
	h := r.ag.History()
	if roles(h) != "user,assistant,tool,tool,tool,assistant" {
		t.Fatalf("roles: %s", roles(h))
	}
	if !strings.Contains(h[2].Content, "alpha") || !strings.Contains(h[3].Content, "beta") || !strings.Contains(h[4].Content, "b.txt") {
		t.Errorf("results out of order: %q | %q | %q", h[2].Content, h[3].Content, h[4].Content)
	}
	checkPaired(t, h)
}

func TestLoopGuardNudgesThenStops(t *testing.T) {
	same := step{calls: []call{{"grep", `{"pattern":"nothing-matches-this"}`}}}
	r := newRig(t, perm.ModeAsk, true, same, same, same, same, same, same, same)
	r.file("a.txt", "x\n")
	res, err := r.run("find it")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Reason, "same call") {
		t.Fatalf("reason: %+v", res)
	}
	h := r.ag.History()
	nudged := false
	for _, m := range h {
		if m.Role == "tool" && strings.Contains(m.Content, "exact call three times") {
			nudged = true
		}
	}
	if !nudged {
		t.Error("the third repeat should carry a nudge")
	}
	if n := len(r.srv.requests()); n != 5 {
		t.Errorf("want exactly 5 requests before stopping, got %d", n)
	}
	checkPaired(t, h)
}

func TestDifferentResultsDoNotTripTheGuard(t *testing.T) {
	// the same call six times, but the file changes in between: that is progress, not a loop
	r := newRig(t, perm.ModeAsk, true)
	r.file("status.txt", "round 0\n")
	r.srv.reply = func(i int, _ map[string]any) *step {
		if i < 6 {
			r.file("status.txt", fmt.Sprintf("round %d\n", i+1)) // changes what the next call will see
			return &step{calls: []call{{"read_file", `{"path":"status.txt"}`}}}
		}
		return &step{text: "done"}
	}
	res, err := r.run("x")
	if err != nil || res.Text != "done" || res.Reason != "" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestToolCallLimit(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true)
	r.ag.cfg.MaxCalls = 3
	r.srv.reply = func(i int, _ map[string]any) *step {
		return &step{calls: []call{{"read_file", jsonArgs(map[string]any{"path": fmt.Sprintf("f%d.txt", i)})}}}
	}
	for i := 0; i < 6; i++ {
		r.file(fmt.Sprintf("f%d.txt", i), fmt.Sprintf("c%d\n", i))
	}
	res, err := r.run("x")
	if err != nil || !strings.Contains(res.Reason, "3 tool calls") || res.ToolCalls != 3 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestEmptyReplyIsRetriedOnce(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true, step{}, step{text: "here I am"})
	res, err := r.run("hi")
	if err != nil || res.Text != "here I am" {
		t.Fatalf("%+v %v", res, err)
	}
	if roles(r.ag.History()) != "user,assistant" {
		t.Errorf("an empty reply must not be stored: %s", roles(r.ag.History()))
	}
	r2 := newRig(t, perm.ModeAsk, true, step{}, step{})
	res, err = r2.run("hi")
	if err != nil || !strings.Contains(res.Reason, "empty") {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestLengthLimitAsksToContinueOnce(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true,
		step{text: "a very long ans", finish: "length"}, step{text: "short answer"})
	res, err := r.run("hi")
	if err != nil || res.Text != "short answer" {
		t.Fatalf("%+v %v", res, err)
	}
	if roles(r.ag.History()) != "user,assistant,user,assistant" {
		t.Errorf("roles: %s", roles(r.ag.History()))
	}

	r2 := newRig(t, perm.ModeAsk, true, step{text: "x", finish: "length"}, step{text: "y", finish: "length"})
	res, err = r2.run("hi")
	if err != nil || !strings.Contains(res.Reason, "cut off") {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestPartialToolCallIsDroppedOnLength(t *testing.T) {
	r := newRig(t, perm.ModeEdit, true,
		step{calls: []call{{"write_file", `{"path":"big.txt","content":"half of a fi`}}, finish: "length"},
		step{text: "ok, smaller"})
	r.run("write it")
	if r.read("big.txt") != "<missing>" {
		t.Error("an incomplete tool call must never run")
	}
	checkPaired(t, r.ag.History())
}

func TestInterruptKeepsPartialAnswer(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true, step{text: "one two three four five six seven eight nine ten", slow: true})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for i := 0; i < 200; i++ {
			time.Sleep(10 * time.Millisecond)
			r.ui.mu.Lock()
			n := r.ui.text.Len()
			r.ui.mu.Unlock()
			if n > 10 {
				cancel()
				return
			}
		}
		cancel()
	}()
	_, err := r.ag.Run(ctx, "talk")
	if err != ErrInterrupted {
		t.Fatalf("want ErrInterrupted, got %v", err)
	}
	h := r.ag.History()
	if len(h) != 2 || h[1].Role != "assistant" || !strings.Contains(h[1].Content, "[interrupted by the user]") || !strings.Contains(h[1].Content, "one") {
		t.Errorf("history: %+v", h)
	}

	// and the next turn works normally
	r.srv.reply = func(int, map[string]any) *step { return &step{text: "back"} }
	if res, err := r.run("again"); err != nil || res.Text != "back" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestInterruptDuringToolsAnswersEveryCall(t *testing.T) {
	r := newRig(t, perm.ModeYolo, true,
		step{calls: []call{{"run_command", `{"command":"Start-Sleep -Seconds 30; echo hi","timeout":60}`}, {"read_file", `{"path":"a.txt"}`}}})
	if os.PathSeparator != '\\' {
		r.srv.steps[0].calls[0].args = `{"command":"sleep 30","timeout":60}`
	}
	r.file("a.txt", "x\n")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(1500*time.Millisecond, cancel)
	start := time.Now()
	_, err := r.ag.Run(ctx, "go")
	if err != ErrInterrupted {
		t.Fatalf("want ErrInterrupted, got %v", err)
	}
	if time.Since(start) > 15*time.Second {
		t.Error("cancelling must kill the running command promptly")
	}
	h := r.ag.History()
	checkPaired(t, h)
	if len(h) != 4 || !strings.Contains(h[3].Content, "Interrupted") {
		t.Errorf("history: %s / %+v", roles(h), h)
	}
}

func TestContextExceededCompactsAndRetries(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true)
	big := strings.Repeat("x", 5000)
	var hist []llm.Message
	hist = append(hist, llm.Message{Role: "user", Content: "<project>ctx</project>\n\nfirst task"})
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("old_%d", i)
		hist = append(hist,
			llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Type: "function", Function: llm.FuncCall{Name: "read_file", Arguments: fmt.Sprintf(`{"path":"f%d.go"}`, i)}}}},
			llm.Message{Role: "tool", ToolCallID: id, Name: "read_file", Content: big})
		if i%3 == 2 {
			hist = append(hist, llm.Message{Role: "assistant", Content: "progress"}, llm.Message{Role: "user", Content: fmt.Sprintf("next %d", i)})
		}
	}
	r.ag.msgs = hist
	r.srv.reply = func(i int, req map[string]any) *step {
		switch {
		case i == 0:
			return &step{status: 400, errType: "exceed_context_size_error"}
		case req["tools"] == nil: // the summariser call has no tools
			return &step{text: "Goal: test. Done: read many files."}
		}
		return &step{text: "all good"}
	}
	res, err := r.run("keep going")
	if err != nil || res.Text != "all good" {
		t.Fatalf("%+v %v", res, err)
	}
	h := r.ag.History()
	if h[0].Content != hist[0].Content {
		t.Error("the first message must survive compaction")
	}
	var notes bool
	for _, m := range h {
		if strings.Contains(m.Content, "Goal: test.") {
			notes = true
		}
	}
	if !notes || len(h) >= len(hist) {
		t.Errorf("expected notes (%v) and a shorter history (%d vs %d); roles %s", notes, len(h), len(hist), roles(h))
	}
	checkPaired(t, h)
}

func TestStubOldResults(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true)
	big := strings.Repeat("y", 3000)
	var h []llm.Message
	h = append(h, llm.Message{Role: "user", Content: "start"})
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("c%d", i)
		h = append(h,
			llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Type: "function", Function: llm.FuncCall{Name: "read_file", Arguments: fmt.Sprintf(`{"path":"src/f%d.go"}`, i)}}}},
			llm.Message{Role: "tool", ToolCallID: id, Content: big})
	}
	r.ag.msgs = h
	if n := r.ag.stubOldResults(); n != 2 {
		t.Fatalf("stubbed %d, want 2 (10 results, the last 8 are protected)", n)
	}
	got := r.ag.History()
	if !strings.Contains(got[2].Content, "read_file src/f0.go") || !strings.Contains(got[2].Content, "3000 bytes") {
		t.Errorf("stub: %q", got[2].Content)
	}
	if got[len(got)-1].Content != big {
		t.Error("recent results must be left alone")
	}
	if n := r.ag.stubOldResults(); n != 0 {
		t.Errorf("stubbing twice changed %d", n)
	}
}

func TestRepairHistory(t *testing.T) {
	asst := llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
		{ID: "a", Type: "function", Function: llm.FuncCall{Name: "read_file", Arguments: "{}"}},
		{ID: "b", Type: "function", Function: llm.FuncCall{Name: "grep", Arguments: "{}"}}}}
	in := []llm.Message{
		{Role: "tool", ToolCallID: "orphan", Content: "stray"},
		{Role: "user", Content: "hi"},
		asst,
		{Role: "tool", ToolCallID: "b", Content: "result b"}, // a is missing, and the order is swapped
	}
	out := RepairHistory(in)
	if roles(out) != "user,assistant,tool,tool" || out[2].ToolCallID != "a" || out[3].ToolCallID != "b" || out[3].Content != "result b" {
		t.Fatalf("repaired: %s %+v", roles(out), out)
	}
	if !strings.Contains(out[2].Content, "interrupted") {
		t.Errorf("synthetic result: %q", out[2].Content)
	}
}

func TestEffortOffDisablesThinking(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true, step{text: "hi"})
	r.ag.SetEffort("off")
	r.run("x")
	req := r.srv.requests()[0]
	if kw := req["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != false {
		t.Errorf("kwargs: %v", kw)
	}
	if req["temperature"].(float64) != 0.7 {
		t.Errorf("instant sampling expected, got temperature %v", req["temperature"])
	}
}

func TestFirstMessageCarriesProjectContext(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true, step{text: "hi"}, step{text: "again"})
	r.ag.cfg.SkipProject = false
	r.file("go.mod", "module x\n\ngo 1.22\n")
	r.file("AGENTS.md", "Always use tabs.\n")
	r.file("main.go", "package main\n")
	r.run("do the thing")
	first := r.ag.History()[0].Content
	for _, want := range []string{"<project>", "Go (go.mod)", "go test ./...", "main.go", "Always use tabs.", "do the thing"} {
		if !strings.Contains(first, want) {
			t.Errorf("first message lacks %q:\n%s", want, first)
		}
	}
	r.run("second")
	if strings.Contains(r.ag.History()[2].Content, "<project>") {
		t.Error("project context belongs in the first message only")
	}
}

func TestSessionIsWrittenAndRestored(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true, step{calls: []call{{"read_file", `{"path":"a.txt"}`}}}, step{text: "done"})
	r.file("a.txt", "x\n")
	r.run("go")
	h := r.ag.History()
	// a crash between the tool call and its result leaves an unpaired call; New repairs it
	broken := h[:2]
	a2 := New(Config{Client: r.srv.client(), Env: r.env, Tools: tools.Default(), Policy: perm.New(r.env, perm.ModeAsk), System: "s"}, broken)
	checkPaired(t, a2.History())
	if len(a2.History()) != 3 {
		t.Errorf("history: %s", roles(a2.History()))
	}
}

func TestNotesRideAlongWithTheNextRequest(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true, step{text: "one"}, step{text: "two"})
	r.ag.Note("I ran `git status`:\nclean")
	r.ag.Note("  ")
	r.run("what now?")
	r.run("and then?")
	h := r.ag.History()
	if got := h[0].Content; !strings.HasPrefix(got, "I ran `git status`:\nclean") || !strings.HasSuffix(got, "what now?") {
		t.Errorf("first message: %q", got)
	}
	if h[2].Content != "and then?" {
		t.Errorf("a note is delivered once: %q", h[2].Content)
	}
}

func TestSetEngineSwitchesServerAndContext(t *testing.T) {
	r := newRig(t, perm.ModeAsk, true, step{text: "old"})
	r.run("a")
	other := newServer(t, step{text: "new"})
	r.ag.SetEngine(other.client(), 65536)
	res, err := r.run("b")
	if err != nil || res.Text != "new" {
		t.Fatalf("%+v %v", res, err)
	}
	if len(other.requests()) != 1 || len(r.srv.requests()) != 1 {
		t.Errorf("requests: new=%d old=%d", len(other.requests()), len(r.srv.requests()))
	}
	if r.ag.Ctx() != 65536 {
		t.Errorf("ctx %d", r.ag.Ctx())
	}
	if n := len(other.requests()[0]["messages"].([]any)); n != 4 {
		t.Errorf("the whole history goes to the new engine: %d messages", n)
	}
}

func TestSummarize(t *testing.T) {
	for _, c := range []struct{ name, args, want string }{
		{"read_file", `{"path":"a/b.go","start":10,"end":50}`, "read_file a/b.go:10-50"},
		{"grep", `{"pattern":"foo","path":"src"}`, "grep /foo/ in src"},
		{"run_command", `{"command":"go test ./..."}`, "run_command go test ./..."},
		{"list_dir", `{}`, "list_dir ."},
		{"todo", `{"items":[{},{}]}`, "todo 2 items"},
		{"weird", `not json`, "weird"},
	} {
		if got := Summarize(c.name, json.RawMessage(c.args)); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}
