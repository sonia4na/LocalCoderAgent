// Package bench exercises the real agent against small, isolated coding tasks.
package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/agent"
	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/perm"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
	"github.com/sonia4na/LocalCoderAgent/internal/undo"
)

type task struct {
	name, prompt string
	files        map[string]string
	want         map[string]string
	keywords     []string
	recheck      bool
}

var tasks = []task{
	{
		name:   "create",
		prompt: `Create even.go in package demo with func IsEven(n int) bool returning n%2 == 0. Add cases.json containing exactly these test cases as a map from input to expected boolean: 0, 3, -2.`,
		want: map[string]string{
			"even.go":    "package demo\nfunc IsEven(n int) bool { return n%2 == 0 }",
			"cases.json": `{"0":true,"3":false,"-2":true}`,
		},
	},
	{
		name:   "fix",
		prompt: "The addition test fails. Fix the operator in calc.go without changing the test.",
		files: map[string]string{
			"calc.go":   "package demo\r\nfunc Add(a, b int) int { return a - b }\r\n",
			"test.json": `{"Add(7, 2)":9}`,
		},
		want: map[string]string{"calc.go": "package demo\nfunc Add(a, b int) int { return a + b }"},
	},
	{
		name:   "rename",
		prompt: "Rename Square to Area everywhere without any other changes.",
		files: map[string]string{
			"area.go": "package demo\nfunc Square(n int) int { return n * n }\n",
			"cost.go": "package demo\nfunc Cost(n int) int { return 3 * Square(n) }\n",
		},
		want: map[string]string{
			"area.go": "package demo\nfunc Area(n int) int { return n * n }",
			"cost.go": "package demo\nfunc Cost(n int) int { return 3 * Area(n) }",
		},
	},
	{
		name:   "search",
		prompt: "Read the project. Which file sets a different HTTP port from the service? Name the file and explain the mismatch with both port numbers. Do not change files.",
		files: map[string]string{
			"service.json": `{"http":8136,"metrics":9211}`,
			"proxy.json":   `{"upstream":"http://localhost:8163"}`,
			"metrics.json": `{"port":9211}`,
		},
		keywords: []string{"proxy.json", "8136", "8163"},
	},
	{
		name:   "multi-file",
		prompt: "Add a retries field to every JSON profile: 2 for dev and 5 for prod. Preserve all existing settings.",
		files: map[string]string{
			"dev.json":  `{"debug":true,"port":8000}`,
			"prod.json": `{"debug":false,"port":8080}`,
		},
		want: map[string]string{
			"dev.json":  `{"debug":true,"port":8000,"retries":2}`,
			"prod.json": `{"debug":false,"port":8080,"retries":5}`,
		},
	},
	{
		name:    "check-fix-check",
		prompt:  "First run check_project to locate the syntax error. Fix only that error and run check_project again to verify.",
		files:   map[string]string{"point.go": "package demo\ntype Point struct { X int; Y int }\nfunc Origin() Point { return Point{X: 0 Y: 0} }\n"},
		want:    map[string]string{"point.go": "package demo\ntype Point struct { X int; Y int }\nfunc Origin() Point { return Point{X: 0, Y: 0} }\n"},
		recheck: true,
	},
}

// Compare parsed fixtures rather than executing model-written code on the user's computer.
func canonical(name string, data []byte) ([]byte, error) {
	if filepath.Ext(name) == ".json" {
		var v any
		if err := json.Unmarshal(data, &v); err != nil {
			return nil, err
		}
		return json.Marshal(v)
	}
	file, err := parser.ParseFile(token.NewFileSet(), name, data, 0)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	// A fresh FileSet prevents the printer from preserving the original line breaks.
	err = format.Node(&buf, token.NewFileSet(), file)
	return buf.Bytes(), err
}

func (t task) check(dir string) error {
	files := make(map[string]string)
	for name, text := range t.files {
		files[name] = text
	}
	for name, text := range t.want {
		files[name] = text
	}
	for name, text := range files {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		got, err := canonical(name, data)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		want, err := canonical(name, []byte(text))
		if err != nil {
			return err
		}
		if !bytes.Equal(got, want) {
			return fmt.Errorf("%s does not match the requested change", name)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != len(files) {
		return errors.New("unexpected files in project")
	}
	return nil
}

type checker struct{ task }

func (checker) Name() string   { return "check_project" }
func (checker) ReadOnly() bool { return true }
func (c checker) Def() llm.ToolDef {
	return llm.ToolDef{Type: "function", Function: llm.FuncDef{
		Name: c.Name(), Description: "Check project syntax and expected changes. No arguments.",
		Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
	}}
}
func (c checker) Run(_ context.Context, env *tools.Env, _ json.RawMessage) tools.Result {
	if err := c.check(env.Root); err != nil {
		return tools.Result{Output: "FAIL: " + err.Error(), IsError: true}
	}
	return tools.Result{Output: "PASS"}
}

type metrics struct {
	agent.NopUI
	tokens, calls, failed int
	sawFailure, verified  bool
}

func (m *metrics) Stats(s agent.Stats) { m.tokens += s.Output }
func (m *metrics) ToolResult(c agent.Call, r tools.Result, _ time.Duration) {
	m.calls++
	if r.IsError {
		m.failed++
	}
	if c.Name == "check_project" {
		m.verified = m.sawFailure && !r.IsError
		m.sawFailure = m.sawFailure || r.IsError
	}
}

func (t task) run(ctx context.Context, client *llm.Client, window int, effort string, stats *metrics) (res agent.TurnResult, err error) {
	dir, err := os.MkdirTemp("", "lca-eval-")
	if err != nil {
		return res, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	root := filepath.Join(dir, "project")
	if err := os.Mkdir(root, 0o700); err != nil {
		return res, err
	}
	for name, text := range t.files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			return res, err
		}
	}
	env, err := tools.NewEnv(root)
	if err != nil {
		return res, err
	}
	un, err := undo.Open(filepath.Join(dir, "undo"))
	if err != nil {
		return res, err
	}
	env.Recorder = un
	mode := perm.ModeEdit
	if len(t.keywords) > 0 {
		mode = perm.ModeAsk
	}
	ag := agent.New(agent.Config{
		Client: client, Env: env, Tools: tools.WithRunner(checker{t}), Policy: perm.New(env, mode),
		Undo: un, Ctx: window, Effort: effort, MaxCalls: 16, UI: stats,
	}, nil)
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	res, err = ag.Run(ctx, t.prompt+" Use check_project instead of shell commands for verification.")
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if err != nil {
		return res, err
	}
	if res.Reason != "" {
		return res, errors.New(res.Reason)
	}
	for _, word := range t.keywords {
		if !strings.Contains(strings.ToLower(res.Text), word) {
			return res, fmt.Errorf("answer omitted %s", word)
		}
	}
	if t.recheck && !stats.verified {
		return res, errors.New("did not reproduce and recheck the failure")
	}
	if err := t.check(root); err != nil {
		return res, err
	}
	if len(t.want) > 0 {
		if _, err := un.Undo(); err != nil {
			return res, fmt.Errorf("undo: %w", err)
		}
		if err := t.checkOriginal(root); err != nil {
			return res, err
		}
	}
	return res, nil
}

func (t task) checkOriginal(dir string) error {
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(files) != len(t.files) {
		return errors.New("undo did not restore the original file set")
	}
	for name, text := range t.files {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if string(b) != text {
			return fmt.Errorf("undo did not restore %s byte for byte", name)
		}
	}
	return nil
}

func Eval(ctx context.Context, out io.Writer, client *llm.Client, window int, effort string) error {
	passed := 0
	for i, t := range tasks {
		fmt.Fprintf(out, "%d/%d %-16s ", i+1, len(tasks), t.name)
		start := time.Now()
		var stats metrics
		res, err := t.run(ctx, client, window, effort, &stats)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		status := "PASS"
		if err == nil {
			passed++
		} else {
			status = "FAIL: " + err.Error()
		}
		fmt.Fprintf(out, "%d steps, %d output tokens, %d/%d tool errors, %d repairs, %.1fs  %s\n",
			res.Steps, stats.tokens, stats.failed, stats.calls, res.Repairs, time.Since(start).Seconds(), status)
	}
	fmt.Fprintf(out, "%d/%d passed\n", passed, len(tasks))
	if passed != len(tasks) {
		return errors.New("not all coding tasks passed")
	}
	return nil
}
