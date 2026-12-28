package repl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/agent"
	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/perm"
	"github.com/sonia4na/LocalCoderAgent/internal/session"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
	"github.com/sonia4na/LocalCoderAgent/internal/ui"
	"github.com/sonia4na/LocalCoderAgent/internal/undo"
)

// ---- a scripted OpenAI-compatible server ----

type step struct {
	text  string
	calls [][2]string // name, JSON arguments
	slow  bool
	tps   float64
}

type server struct {
	ts    *httptest.Server
	mu    sync.Mutex
	steps []step
	reqs  []map[string]any
	seen  chan struct{} // receives once per request
}

func newServer(t *testing.T, steps ...step) *server {
	s := &server{steps: steps, seen: make(chan struct{}, 16)}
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

// lastUser returns the content of the newest user message of request n.
func (s *server) lastUser(n int) string {
	msgs := s.requests()[n]["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i].(map[string]any)
		if m["role"] == "user" {
			return m["content"].(string)
		}
	}
	return ""
}

func (s *server) handle(w http.ResponseWriter, r *http.Request) {
	var req map[string]any
	_ = json.NewDecoder(r.Body).Decode(&req)
	s.mu.Lock()
	n := len(s.reqs)
	s.reqs = append(s.reqs, req)
	st := step{text: "(script exhausted)"}
	if n < len(s.steps) {
		st = s.steps[n]
	}
	s.mu.Unlock()
	select {
	case s.seen <- struct{}{}:
	default:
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
	if st.slow {
		for i := 0; i < 100; i++ {
			delta(map[string]any{"content": "word "}, nil)
			time.Sleep(20 * time.Millisecond)
		}
	} else if st.text != "" {
		delta(map[string]any{"content": st.text}, nil)
	}
	for i, c := range st.calls {
		delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": fmt.Sprintf("srv_%d", i), "type": "function", "function": map[string]any{"name": c[0], "arguments": ""}}}}, nil)
		delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "function": map[string]any{"arguments": c[1]}}}}, nil)
	}
	finish := "stop"
	if len(st.calls) > 0 {
		finish = "tool_calls"
	}
	delta(map[string]any{}, finish)
	tps := st.tps
	if tps == 0 {
		tps = 42
	}
	send(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 40},
		"timings": map[string]any{"cache_n": 0, "prompt_n": 100, "predicted_per_second": tps}})
	fmt.Fprint(w, "data: [DONE]\n\n")
	f.Flush()
}

// ---- harness ----

type harness struct {
	t     *testing.T
	r     *REPL
	out   *bytes.Buffer
	srv   *server
	root  string
	store *session.Store
}

func newHarness(t *testing.T, input string, mode perm.Mode, steps ...step) *harness {
	t.Helper()
	root := t.TempDir()
	env, err := tools.NewEnv(root)
	if err != nil {
		t.Fatal(err)
	}
	store := &session.Store{Dir: filepath.Join(t.TempDir(), "sessions")}
	un, err := undo.Open(store.UndoDir())
	if err != nil {
		t.Fatal(err)
	}
	env.Recorder = un
	sess, err := store.Create("test-model", root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() }) // after /clear or /resume the old one is already closed; Close is idempotent
	srv := newServer(t, steps...)
	var out bytes.Buffer
	in := ui.NewLineInput(strings.NewReader(input), &out)
	con := ui.NewConsole(ui.Options{Out: &out, In: in})
	t.Cleanup(con.Close)
	pol := perm.New(env, mode)
	reg := tools.Default()
	ag := agent.New(agent.Config{
		Client: srv.client(), Env: env, Tools: reg, Policy: pol, Undo: un, Session: sess, UI: con,
		Ctx: 32768, Interactive: true, SkipProject: true, System: "You are a test.",
	}, nil)
	r := New(Options{Agent: ag, Env: env, Tools: reg, Policy: pol, Undo: un, Store: store, Session: sess, Con: con, In: in,
		Label: "Test 4B", Ctx: 32768, Version: "0.0.0", Exit: func(int) {}})
	h := &harness{t: t, r: r, out: &out, srv: srv, root: env.Root, store: store}
	t.Cleanup(func() {
		if r.Session != nil {
			r.Session.Close()
		}
	})
	return h
}

func (h *harness) run() string {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := h.r.Run(ctx, ""); err != nil {
		h.t.Fatal(err)
	}
	return h.out.String()
}

func (h *harness) file(name, content string) {
	h.t.Helper()
	p := filepath.Join(h.root, name)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func has(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

// ---- tests ----

func TestRequestAnswerAndFooter(t *testing.T) {
	h := newHarness(t, "say hi\n", perm.ModeAsk, step{text: "Hello there."})
	out := h.run()
	has(t, out, "LocalCoderAgent 0.0.0 · Test 4B · ctx 32k · mode ask", "Hello there.", "ctx ", "42 tok/s")
	if got := h.srv.lastUser(0); got != "say hi" {
		t.Errorf("sent %q", got)
	}
}

func TestUnknownCommandSuggestsTheNearestOne(t *testing.T) {
	h := newHarness(t, "/mdoe\n/zzzzzz\n/he\n", perm.ModeAsk)
	out := h.run()
	has(t, out, "Unknown command /mdoe. Did you mean /mode?", "Unknown command /zzzzzz. /help lists the commands.", "Shortcuts")
	if n := len(h.srv.requests()); n != 0 {
		t.Errorf("commands must not reach the model, got %d requests", n)
	}
}

func TestPathsAreNotCommands(t *testing.T) {
	h := newHarness(t, "/usr/bin/foo is missing\n", perm.ModeAsk, step{text: "ok"})
	h.run()
	if got := h.srv.lastUser(0); got != "/usr/bin/foo is missing" {
		t.Errorf("sent %q", got)
	}
}

func TestModeAndEffort(t *testing.T) {
	h := newHarness(t, "/mode edit\n/mode bogus\n/effort low\n/effort\n/effort 11\n/mode\n", perm.ModeAsk)
	out := h.run()
	if h.r.Policy.Mode() != perm.ModeEdit {
		t.Errorf("mode %s", h.r.Policy.Mode())
	}
	if h.r.Agent.Effort() != "low" {
		t.Errorf("effort %s", h.r.Agent.Effort())
	}
	has(t, out, "Use /mode ask, edit or yolo.", "Use /effort off, low, high or xhigh.", "Reasoning effort: low")
}

func TestShellOutputGoesToTheNextRequest(t *testing.T) {
	h := newHarness(t, "!echo marker-123\nwhat did that print?\n", perm.ModeAsk, step{text: "It printed marker-123."})
	out := h.run()
	has(t, out, "marker-123", "the model will see this output")
	got := h.srv.lastUser(0)
	if !strings.Contains(got, "The user ran `echo marker-123`") || !strings.HasSuffix(got, "what did that print?") {
		t.Errorf("sent %q", got)
	}
}

func TestFileMentionsAreInlined(t *testing.T) {
	h := newHarness(t, "explain @calc.go, and @missing.go and @sub\n", perm.ModeAsk, step{text: "ok"})
	h.file("calc.go", "package calc\n\nfunc Add(a, b int) int { return a - b }\n")
	_ = os.MkdirAll(filepath.Join(h.root, "sub"), 0o755)
	out := h.run()
	has(t, out, "+ attached calc.go, sub")
	got := h.srv.lastUser(0)
	has(t, got, "explain @calc.go, and @missing.go and @sub", `<file path="calc.go">`, "return a - b", "[@sub is a folder")
	if strings.Contains(got, "missing.go\">") {
		t.Errorf("a name that does not exist must not be attached")
	}
}

func TestMentionsStayInsideTheWorkspace(t *testing.T) {
	h := newHarness(t, "", perm.ModeAsk)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("top secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	text, names := expandMentions(h.r.Env, "look at @"+outside)
	if len(names) != 0 || strings.Contains(text, "top secret") {
		t.Errorf("attached something outside the workspace: %q", text)
	}
	h.file("big.txt", strings.Repeat("x", maxInline+10))
	h.file("bin.dat", "a\x00b")
	text, names = expandMentions(h.r.Env, "see @big.txt and @bin.dat")
	if !strings.Contains(text, "too big to attach") || strings.Contains(text, "xxxx") || len(names) != 1 {
		t.Errorf("%q %v", text, names)
	}
}

func TestEditThenUndo(t *testing.T) {
	edit := `{"path":"calc.go","old_string":"a - b","new_string":"a + b"}`
	h := newHarness(t, "fix Add\n/diff\n/undo\n/undo\nthanks\n", perm.ModeEdit,
		step{calls: [][2]string{{"edit_file", edit}}}, step{text: "Fixed."}, step{text: "You're welcome."})
	h.file("calc.go", "package calc\n\nfunc Add(a, b int) int { return a - b }\n")
	out := h.run()
	has(t, out, "1 file +1 −1 (/undo reverts)", "Last change: “fix Add”", "+func Add(a, b int) int { return a + b }", "✓ Undid", "restored calc.go", "Nothing to undo")
	b, _ := os.ReadFile(filepath.Join(h.root, "calc.go"))
	if !strings.Contains(string(b), "a - b") {
		t.Errorf("undo did not restore the file: %s", b)
	}
	if got := h.srv.lastUser(2); !strings.Contains(got, "reverted your last changes with /undo (restored calc.go)") {
		t.Errorf("the model should be told: %q", got)
	}
}

func TestClearAndResume(t *testing.T) {
	h := newHarness(t, "first question\n/clear\nsecond question\n/resume 1\n/tokens\n", perm.ModeAsk,
		step{text: "first answer"}, step{text: "second answer"})
	out := h.run()
	has(t, out, "Started a fresh conversation", "Continuing a conversation of 2 messages", "You:       first question", "Assistant: first answer", "2 messages")
	reqs := h.srv.requests()
	if n := len(reqs[1]["messages"].([]any)); n != 2 {
		t.Errorf("after /clear the second request carries only its own message, got %d messages", n)
	}
}

func TestSaveWritesMarkdown(t *testing.T) {
	h := newHarness(t, "hello\n/save notes.md\n", perm.ModeAsk, step{text: "world"})
	out := h.run()
	has(t, out, "✓ Saved notes.md")
	b, err := os.ReadFile(filepath.Join(h.root, "notes.md"))
	if err != nil {
		t.Fatal(err)
	}
	has(t, string(b), "## You", "hello", "## Assistant", "world")
}

type fakeBackend struct {
	active  string
	engine  Engine
	switchd string
	failure error
	stopped bool
}

func (f *fakeBackend) Stopped() bool { return f.stopped }

func (f *fakeBackend) Restart(context.Context) (Engine, error) {
	f.stopped = f.failure != nil
	return f.engine, f.failure
}

func TestReloadOnNextRequestPreservesHistoryWithoutReplaying(t *testing.T) {
	h := newHarness(t, "second\n", perm.ModeAsk, step{text: "first answer"})
	h.r.send(t.Context(), "first")
	restarted := newServer(t, step{text: "second answer"})
	h.r.Backend = &fakeBackend{stopped: true, engine: Engine{Client: restarted.client(), Ctx: 8192, Label: "reloaded"}}
	out := h.run()
	has(t, out, "Reloading", "second answer")
	if len(h.srv.requests()) != 1 || len(restarted.requests()) != 1 || restarted.lastUser(0) != "second" {
		t.Fatal("a request was lost or replayed")
	}
	if !strings.Contains(fmt.Sprint(restarted.requests()[0]["messages"]), "first answer") || h.r.Agent.Ctx() != 8192 {
		t.Fatal("context was not carried over to the restarted engine")
	}
}

func TestFailedRestartDoesNotSendRequest(t *testing.T) {
	h := newHarness(t, "hello\n", perm.ModeAsk)
	h.r.Backend = &fakeBackend{stopped: true, failure: errors.New("out of memory")}
	has(t, h.run(), "could not restart", "out of memory")
	if len(h.srv.requests()) != 0 || len(h.r.Agent.History()) != 0 {
		t.Fatal("request sent or added to history despite failed restart")
	}
}

func (f *fakeBackend) Models() []ModelEntry {
	return []ModelEntry{
		{ID: "qwen3.5-4b", Label: "Qwen3.5-4B", Active: f.active == "qwen3.5-4b", Note: "2.7 GB"},
		{ID: "qwen4-35b", Label: "Qwen4-35B-A3B", Active: f.active == "qwen4-35b"},
	}
}

func (f *fakeBackend) Switch(_ context.Context, id string) (Engine, error) {
	f.switchd = id
	if f.failure != nil {
		return f.engine, f.failure
	}
	f.active = id
	return f.engine, nil
}

func TestFailedSwitchKeepsWorkingOnTheRestoredModel(t *testing.T) {
	h := newHarness(t, "/model qwen4-35b\nhello\n", perm.ModeAsk, step{text: "unused"})
	restored := newServer(t, step{text: "still the small model"})
	h.r.Backend = &fakeBackend{active: "qwen3.5-4b", failure: errors.New("out of memory"),
		engine: Engine{Client: restored.client(), Ctx: 32768, Label: "Qwen3.5-4B"}}
	out := h.run()
	has(t, out, "Could not switch: out of memory", "still the small model")
	if len(restored.requests()) != 1 || len(h.srv.requests()) != 0 {
		t.Errorf("requests restored=%d original=%d", len(restored.requests()), len(h.srv.requests()))
	}
	if h.r.Agent.Ctx() != 32768 {
		t.Errorf("ctx %d", h.r.Agent.Ctx())
	}
}

func TestModelSwitchMovesTheConversation(t *testing.T) {
	h := newHarness(t, "one\n/model\n/model qwen4-35b\n/model nope\ntwo\n", perm.ModeAsk, step{text: "a"})
	other := newServer(t, step{text: "from the big model"})
	fb := &fakeBackend{active: "qwen3.5-4b", engine: Engine{Client: other.client(), Ctx: 65536, Label: "Qwen4-35B-A3B"}}
	h.r.Backend = fb
	out := h.run()
	has(t, out, "● qwen3.5-4b", "✓ Now using Qwen4-35B-A3B", "ctx 64k", "No installed model called nope", "from the big model")
	if fb.switchd != "qwen4-35b" || len(other.requests()) != 1 || len(h.srv.requests()) != 1 {
		t.Errorf("switched %q; requests old=%d new=%d", fb.switchd, len(h.srv.requests()), len(other.requests()))
	}
	if h.r.Agent.Ctx() != 65536 {
		t.Errorf("ctx %d", h.r.Agent.Ctx())
	}
}

func TestCompletion(t *testing.T) {
	h := newHarness(t, "", perm.ModeAsk)
	h.file("alpha.go", "")
	h.file("src/main.go", "")
	h.file(".hidden", "")
	_ = os.MkdirAll(filepath.Join(h.root, ".git"), 0o755)
	_ = os.MkdirAll(filepath.Join(h.root, "alps"), 0o755)

	comp := func(s string) []string {
		buf := []rune(s)
		_, c := h.r.complete(buf, len(buf))
		return c
	}
	eq := func(got []string, want ...string) {
		t.Helper()
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("got %v want %v", got, want)
		}
	}
	eq(comp("/mo"), "/model", "/mode")
	eq(comp("/und"), "/undo")
	eq(comp("/mode e"), "edit")
	eq(comp("/effort "), "off", "low", "high", "xhigh")
	eq(comp("fix @al"), "@alpha.go", "@alps/")
	eq(comp("fix @s"), "@src/")
	eq(comp("fix @src/m"), "@src/main.go")
	eq(comp("fix @."), "@.hidden")
	eq(comp("fix @../"))
	eq(comp("hello wor"))
}

func TestCtrlCStopsARunningRequest(t *testing.T) {
	h := newHarness(t, "write an essay\n", perm.ModeAsk, step{slow: true})
	go func() {
		<-h.srv.seen
		time.Sleep(100 * time.Millisecond)
		h.r.interrupt()
	}()
	start := time.Now()
	out := h.run()
	if time.Since(start) > 5*time.Second {
		t.Error("the request kept running")
	}
	has(t, out, "Stopped. Changes already made are kept")
}

func TestSlowGenerationIsMentionedOnce(t *testing.T) {
	h := newHarness(t, "a\nb\n", perm.ModeAsk, step{text: "x", tps: 3}, step{text: "y", tps: 3})
	out := h.run()
	if n := strings.Count(out, "Generation is slow here (3 tok/s)"); n != 1 {
		t.Errorf("hint shown %d times:\n%s", n, out)
	}
}

func TestPrintMode(t *testing.T) {
	h := newHarness(t, "", perm.ModeAsk, step{text: "The answer is 4."})
	var stdout, stderr bytes.Buffer
	code := Print(context.Background(), h.r.Agent, h.r.Con, h.r.Env, &stdout, &stderr, "what is 2+2?")
	if code != ExitOK {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(h.out.String(), "The answer is 4.") {
		t.Errorf("the console output: %q", h.out.String())
	}
}

func TestEditDistance(t *testing.T) {
	for _, c := range []struct {
		a, b string
		d    int
	}{{"mode", "mode", 0}, {"mdoe", "mode", 2}, {"undo", "undoo", 1}, {"", "abc", 3}} {
		if got := editDistance(c.a, c.b); got != c.d {
			t.Errorf("%s/%s: %d want %d", c.a, c.b, got, c.d)
		}
	}
}
