//go:build e2e

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/netguard"
	"github.com/sonia4na/LocalCoderAgent/internal/perm"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
	"github.com/sonia4na/LocalCoderAgent/internal/undo"
)

// Run against a real engine:  LCA_E2E_URL=http://127.0.0.1:PORT LCA_E2E_KEY=... go test -tags e2e -run E2E -v ./internal/agent/
type logUI struct {
	NopUI
	t *testing.T
}

func (u logUI) Text(d string)      { fmt.Fprint(os.Stderr, d) }
func (u logUI) Reasoning(d string) {}
func (u logUI) ReasoningDone(d time.Duration, n int) {
	fmt.Fprintf(os.Stderr, "\n[thought %s, ~%d tokens]\n", d.Round(100*time.Millisecond), n)
}
func (u logUI) ToolStart(n string) { fmt.Fprintf(os.Stderr, "\n⚙ %s ...", n) }
func (u logUI) ToolRun(c Call)     { fmt.Fprintf(os.Stderr, "\n▶ %s\n", c.Summary) }
func (u logUI) ToolResult(c Call, r tools.Result, d time.Duration) {
	out := r.Output
	if len(out) > 300 {
		out = out[:300] + "…"
	}
	fmt.Fprintf(os.Stderr, "  ↳ %s (%s) %q\n", map[bool]string{true: "ERR", false: "ok"}[r.IsError], d.Round(time.Millisecond), out)
}
func (u logUI) Notice(l int, m string) { fmt.Fprintf(os.Stderr, "[notice] %s\n", m) }
func (u logUI) Stats(s Stats) {
	fmt.Fprintf(os.Stderr, "[ctx %d/%d · cache hit %.0f%% · %.1f tok/s · prefill %.0f ms]\n", s.CtxUsed, s.CtxMax, s.CacheHit*100, s.DecodeTPS, s.PrefillMS)
}

func e2eAgent(t *testing.T, mode perm.Mode, effort string) (*Agent, string) {
	url, key := os.Getenv("LCA_E2E_URL"), os.Getenv("LCA_E2E_KEY")
	if url == "" {
		t.Skip("LCA_E2E_URL not set")
	}
	root := t.TempDir()
	env, _ := tools.NewEnv(root)
	st, _ := undo.Open(filepath.Join(t.TempDir(), "undo"))
	env.Recorder = st
	ag := New(Config{
		Client: &llm.Client{BaseURL: url, APIKey: key, HTTP: netguard.LoopbackClient()},
		Env:    env, Tools: tools.Default(), Policy: perm.New(env, mode), Undo: st, UI: logUI{t: t},
		Ctx: 16384, Effort: effort, Interactive: false,
	}, nil)
	return ag, env.Root
}

func TestE2EFixFailingTest(t *testing.T) {
	ag, root := e2eAgent(t, perm.ModeYolo, "low")
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module demo\n\ngo 1.22\n")
	write("calc.go", "package demo\n\n// Add returns the sum of a and b.\nfunc Add(a, b int) int {\n\treturn a - b\n}\n")
	write("calc_test.go", "package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif got := Add(2, 3); got != 5 {\n\t\tt.Fatalf(\"Add(2,3) = %d, want 5\", got)\n\t}\n}\n")

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	res, err := ag.Run(ctx, "The test in calc_test.go fails. Find the bug in calc.go and fix it, then run the tests with `go test ./...` to confirm.")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("result: %+v", res)
	b, _ := os.ReadFile(filepath.Join(root, "calc.go"))
	if !strings.Contains(string(b), "a + b") {
		t.Errorf("calc.go not fixed:\n%s", b)
	}
}

func TestE2EQuestionAboutCode(t *testing.T) {
	ag, root := e2eAgent(t, perm.ModeAsk, "off")
	os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nimport \"fmt\"\n\nfunc greet(name string) string {\n\treturn \"Hello, \" + name\n}\n\nfunc main() { fmt.Println(greet(\"world\")) }\n"), 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := ag.Run(ctx, "What does the greet function return for the name 'Bob'? Read main.go to be sure.")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "Hello, Bob") {
		t.Errorf("answer: %q", res.Text)
	}
	// a follow-up should reuse the cached prefix
	res, err = ag.Run(ctx, "And what does main print?")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(res.Text), "hello, world") {
		t.Errorf("answer: %q", res.Text)
	}
}
