package ui

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/agent"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
)

func plainConsole(answers string) (*Console, *bytes.Buffer) {
	var out bytes.Buffer
	in := &Input{out: &out, br: bufio.NewReader(strings.NewReader(answers))}
	return NewConsole(Options{Out: &out, In: in}), &out
}

func TestConsoleTurn(t *testing.T) {
	c, out := plainConsole("")
	c.BeginTurn()
	c.Reasoning("hmm")
	c.ReasoningDone(3*time.Second, 120)
	c.Text("Looking at it.")
	call := agent.Call{ID: "c1", Name: "read_file", Summary: "read_file a.go"}
	c.ToolRun(call)
	c.ToolResult(call, tools.Result{Output: "x", Summary: "a.go (12 lines)"}, 5*time.Millisecond)
	run := agent.Call{ID: "c2", Name: "run_command", Summary: "run_command go test ./..."}
	c.ToolResult(run, tools.Result{Output: "line1\nFAIL x\n[exit code 1; 2.0s]", IsError: false, Summary: "exit 1 (2.0s)"}, 2*time.Second)
	c.Stats(agent.Stats{CtxUsed: 18200, CtxMax: 131072, DecodeTPS: 27.4, Prompt: 18000, CacheHit: 0.94})
	c.Text("All done.")
	c.TurnEnd()
	c.Footer("2 files +24 −2")

	want := []string{
		"  ✓ thought for 3s · ~120 tok",
		"Looking at it.",
		"  ⚙ read_file a.go  → a.go (12 lines)",
		"  ⚙ run_command go test ./...  → exit 1 (2.0s) · 2.0s",
		"    line1",
		"    FAIL x",
		"All done.",
		"  ─ 2 files +24 −2 · ctx 18k/131k · 27 tok/s · cache hit 94% ─",
	}
	got := out.String()
	pos := 0
	for _, w := range want {
		i := strings.Index(got[pos:], w)
		if i < 0 {
			t.Fatalf("missing %q (in order) in:\n%s", w, got)
		}
		pos += i + len(w)
	}
	if strings.Contains(got, "\x1b") {
		t.Errorf("no colours were requested: %q", got)
	}
}

func TestConsoleShowsEditDiffOnlyOnce(t *testing.T) {
	c, out := plainConsole("y\n")
	call := agent.Call{ID: "e1", Name: "edit_file", Summary: "edit_file calc.go"}
	d := c.Approve(context.Background(), agent.Approval{Call: call, Reason: "edits need approval", CanAlways: true,
		Preview: &tools.Preview{Diff: "@@ -1 +1 @@\n-a - b\n+a + b"}})
	if !d.Allow || d.Always {
		t.Fatalf("%+v", d)
	}
	diffBlock := out.String()
	if !strings.Contains(diffBlock, "-a - b") || !strings.Contains(diffBlock, "Allow? ") {
		t.Fatalf("approval output:\n%s", diffBlock)
	}
	out.Reset()
	c.ToolResult(call, tools.Result{Output: "Edited calc.go at line 1 (+1 -1).\n@@ -1 +1 @@\n-a - b\n+a + b\n", Summary: "calc.go +1 -1"}, time.Millisecond)
	if strings.Contains(out.String(), "-a - b") {
		t.Errorf("the diff was already shown at approval:\n%s", out.String())
	}
	// without an approval the diff is shown with the result
	out.Reset()
	other := agent.Call{ID: "e2", Name: "edit_file", Summary: "edit_file b.go"}
	c.ToolResult(other, tools.Result{Output: "Edited b.go at line 1 (+1 -1).\n@@ -1 +1 @@\n-x\n+y\n", Summary: "b.go +1 -1"}, time.Millisecond)
	if !strings.Contains(out.String(), "+y") {
		t.Errorf("auto-approved edits show their diff:\n%s", out.String())
	}
}

func TestConsoleApprovalAnswers(t *testing.T) {
	call := agent.Call{ID: "r1", Name: "run_command", Summary: "run_command go test"}
	cases := []struct {
		name, answers string
		req           agent.Approval
		allow, always bool
	}{
		{"yes", "y\n", agent.Approval{Call: call, Command: "go test", CanAlways: true}, true, false},
		{"always", "a\n", agent.Approval{Call: call, Command: "go test", CanAlways: true}, true, true},
		{"always not offered", "a\n", agent.Approval{Call: call, Command: "go test"}, false, false},
		{"no", "n\n", agent.Approval{Call: call, Command: "go test", CanAlways: true}, false, false},
		{"blank is never yes from a pipe", "\n", agent.Approval{Call: call, Command: "go test"}, false, false},
		{"garbage", "maybe\n", agent.Approval{Call: call, Command: "go test"}, false, false},
		{"end of input", "", agent.Approval{Call: call, Command: "go test"}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := plainConsole(tc.answers)
			d := c.Approve(context.Background(), tc.req)
			if d.Allow != tc.allow || d.Always != tc.always {
				t.Errorf("%+v", d)
			}
		})
	}
}

func TestConsoleDangerousShowsWarning(t *testing.T) {
	c, out := plainConsole("y\n")
	d := c.Approve(context.Background(), agent.Approval{Call: agent.Call{ID: "d", Name: "run_command", Summary: "run_command rm -rf ."},
		Command: "rm -rf .", Reason: "deletes a whole folder", Dangerous: true})
	if !d.Allow {
		t.Error("an explicit y allows even a dangerous command")
	}
	if s := out.String(); !strings.Contains(s, "This looks dangerous: deletes a whole folder") || strings.Contains(s, "[a]lways") {
		t.Errorf("%s", s)
	}
}

func TestKfmt(t *testing.T) {
	for in, want := range map[int]string{0: "0", 950: "950", 1900: "1.9k", 18200: "18k", 131072: "131k"} {
		if got := kfmt(in); got != want {
			t.Errorf("%d: %s want %s", in, got, want)
		}
	}
}
