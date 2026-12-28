package agent

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/perm"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
)

// prepared is a tool call that has been looked up, validated and approved, or has already been answered.
type prepared struct {
	call  llm.ToolCall
	info  Call
	tool  tools.Tool
	args  json.RawMessage
	notes []string
	res   *tools.Result // set when the call must not run (invalid, declined, denied)
}

func (a *Agent) isReadOnly(c llm.ToolCall) bool {
	t, ok := a.cfg.Tools.Get(c.Function.Name)
	return ok && t.ReadOnly()
}

// execute runs the calls of one assistant message in order and appends exactly one result for each.
// Consecutive read-only calls run concurrently. It returns true if the user interrupted.
func (a *Agent) execute(ctx context.Context, calls []llm.ToolCall) (interrupted bool) {
	i := 0
	for i < len(calls) {
		if ctx.Err() != nil {
			a.answerRemaining(calls[i:], "Interrupted by the user before this ran.")
			return true
		}
		if a.stop != "" {
			a.answerRemaining(calls[i:], "Not run: "+a.stop+".")
			return false
		}
		j := i
		for j < len(calls) && a.isReadOnly(calls[j]) {
			j++
		}
		if j-i >= 2 {
			if a.runBatch(ctx, calls[i:j]) {
				a.answerRemaining(calls[j:], "Interrupted by the user before this ran.")
				return true
			}
			i = j
			continue
		}
		if a.runOne(ctx, calls[i]) {
			a.answerRemaining(calls[i+1:], "Interrupted by the user before this ran.")
			return true
		}
		i++
	}
	return false
}

func (a *Agent) answerRemaining(calls []llm.ToolCall, text string) {
	for _, c := range calls {
		a.add(llm.Message{Role: "tool", ToolCallID: c.ID, Name: c.Function.Name, Content: "ERROR: " + text})
	}
}

func (a *Agent) runOne(ctx context.Context, c llm.ToolCall) (interrupted bool) {
	p := a.prepare(ctx, c)
	if p.res != nil {
		a.finish(p, *p.res, 0)
		return ctx.Err() != nil
	}
	a.ui.ToolRun(p.info)
	start := time.Now()
	r := p.tool.Run(ctx, a.cfg.Env, p.args)
	took := time.Since(start)
	if ctx.Err() != nil {
		r.Output += "\n[interrupted by the user]"
		a.finish(p, r, took)
		return true
	}
	a.finish(p, r, took)
	return false
}

func (a *Agent) runBatch(ctx context.Context, calls []llm.ToolCall) (interrupted bool) {
	ps := make([]*prepared, len(calls))
	for i, c := range calls {
		ps[i] = a.prepare(ctx, c)
	}
	type outcome struct {
		r    tools.Result
		took time.Duration
	}
	out := make([]outcome, len(ps))
	var wg sync.WaitGroup
	for i, p := range ps {
		if p.res != nil {
			out[i] = outcome{r: *p.res}
			continue
		}
		a.ui.ToolRun(p.info)
		wg.Add(1)
		go func(i int, p *prepared) {
			defer wg.Done()
			start := time.Now()
			out[i] = outcome{r: p.tool.Run(ctx, a.cfg.Env, p.args), took: time.Since(start)}
		}(i, p)
	}
	wg.Wait()
	for i, p := range ps {
		a.finish(p, out[i].r, out[i].took)
	}
	return ctx.Err() != nil
}

// prepare finds the tool, validates the arguments and gets the call approved.
func (a *Agent) prepare(ctx context.Context, c llm.ToolCall) *prepared {
	p := &prepared{call: c, info: Call{ID: c.ID, Name: c.Function.Name, Args: c.Function.Arguments, Summary: c.Function.Name}}
	fail := func(format string, args ...any) *prepared {
		r := tools.Result{Output: "ERROR: " + fmt.Sprintf(format, args...), IsError: true}
		r.Summary = firstLine(r.Output[len("ERROR: "):])
		p.res = &r
		return p
	}

	t, ok := a.cfg.Tools.Get(c.Function.Name)
	if !ok {
		a.repairs++
		return fail("unknown tool %q. Available tools: %s.", c.Function.Name, strings.Join(a.cfg.Tools.Names(), ", "))
	}
	p.tool = t
	args, notes, err := tools.Validate(t.Def(), c.Function.Arguments)
	if err != nil {
		a.repairs++
		if a.repairs > maxRepairs && a.stop == "" {
			a.stop = "the model keeps sending malformed tool calls"
		}
		return fail("%v", err)
	}
	p.args, p.notes = args, notes
	p.info.Args = string(args)
	p.info.Summary = Summarize(c.Function.Name, args)
	a.calls++

	v := a.cfg.Policy.Check(t, args)
	switch v.Action {
	case perm.Deny:
		return fail("not allowed: %s", v.Reason)
	case perm.Ask:
		if !a.askUser(ctx, p, v) {
			return p
		}
	}
	return p
}

// askUser shows the approval prompt. It returns true when the call may run; otherwise p.res is set.
func (a *Agent) askUser(ctx context.Context, p *prepared, v perm.Verdict) bool {
	declined := func(reason string) bool {
		msg := "the user declined this action"
		if reason != "" {
			msg += ": " + reason
		}
		r := tools.Result{Output: "ERROR: " + msg + ". Do not retry the same action; ask the user what they want instead.", IsError: true, Summary: "declined"}
		p.res = &r
		return false
	}
	if !a.cfg.Interactive {
		return declined("approval is required (" + v.Reason + ") but this run cannot ask; run with --yolo or --mode edit, or in the interactive app")
	}

	req := Approval{Call: p.info, Reason: v.Reason, Dangerous: v.Dangerous, CanAlways: v.Key != "", Outside: v.Outside}
	if pv, ok := p.tool.(tools.Previewer); ok {
		preview, err := pv.Preview(a.cfg.Env, p.args)
		if err != nil {
			// The edit cannot be applied as written; tell the model instead of asking the user.
			r := tools.Result{Output: "ERROR: " + err.Error(), IsError: true, Summary: firstLine(err.Error())}
			p.res = &r
			return false
		}
		req.Preview = &preview
	}
	if p.call.Function.Name == "run_command" {
		var ca struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(p.args, &ca)
		req.Command = ca.Command
	}

	d := a.ui.Approve(ctx, req)
	if ctx.Err() != nil {
		return declined("interrupted")
	}
	if !d.Allow {
		return declined(d.Reason)
	}
	if d.Command != "" && req.Command != "" && d.Command != req.Command {
		var m map[string]any
		if json.Unmarshal(p.args, &m) == nil {
			m["command"] = d.Command
			if b, err := json.Marshal(m); err == nil {
				p.args = b
				p.info.Args = string(b)
				p.info.Summary = Summarize(p.call.Function.Name, b)
				p.notes = append(p.notes, "the user changed the command to: "+d.Command)
			}
		}
	}
	a.cfg.Policy.Approve(v, d.Always)
	return true
}

// finish records the result of a call: loop guard, UI, history.
func (a *Agent) finish(p *prepared, r tools.Result, took time.Duration) {
	out := r.Output
	if strings.TrimSpace(out) == "" {
		out = "(no output)"
	}
	if len(p.notes) > 0 {
		out += "\nNote: " + strings.Join(p.notes, "; ") + "."
	}
	if p.res == nil && p.tool != nil {
		out += a.guardNote(p, r)
	}
	r.Output = out
	a.ui.ToolResult(p.info, r, took)
	a.add(llm.Message{Role: "tool", ToolCallID: p.call.ID, Name: p.call.Function.Name, Content: out})
}

// guardNote counts identical calls that give identical results. The third time the model is nudged, the
// fifth time the turn is stopped so the user can step in.
func (a *Agent) guardNote(p *prepared, r tools.Result) string {
	sum := sha1.Sum([]byte(r.Output))
	rh := hex.EncodeToString(sum[:8])
	sig := p.call.Function.Name + "\x00" + string(p.args)
	g := a.guard[sig]
	if g == nil || g.result != rh {
		a.guard[sig] = &loopGuard{result: rh, count: 1}
		return ""
	}
	g.count++
	switch {
	case g.count >= stopAfter:
		a.stop = "the model repeated the same call with the same result five times"
		a.ui.Notice(Warn, "The model is going in circles (same call, same result, five times). Stopping so you can steer it.")
		return ""
	case g.count == nudgeAfter:
		return "\nNOTE: you have made this exact call three times with the same result. Repeating it will not help. Try a different approach, or tell the user what is blocking you."
	}
	return ""
}

// Summarize gives a one-line description of a call for the UI.
func Summarize(name string, args json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(args, &m) != nil {
		return name
	}
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k]; ok {
				if s, ok := v.(string); ok && s != "" {
					return s
				}
			}
		}
		return ""
	}
	var detail string
	switch name {
	case "read_file", "edit_file", "write_file":
		detail = pick("path")
		if name == "read_file" {
			s, e := intOf(m["start"]), intOf(m["end"])
			switch {
			case s > 0 && e > 0:
				detail += fmt.Sprintf(":%d-%d", s, e)
			case s > 0:
				detail += fmt.Sprintf(":%d-", s)
			}
		}
	case "list_dir":
		detail = pick("path")
		if detail == "" {
			detail = "."
		}
	case "find_files":
		detail = pick("pattern")
		if p := pick("path"); p != "" {
			detail += " in " + p
		}
	case "grep":
		detail = "/" + pick("pattern") + "/"
		if p := pick("path"); p != "" {
			detail += " in " + p
		} else if g := pick("glob"); g != "" {
			detail += " in " + g
		}
	case "run_command":
		detail = oneLine(pick("command"), 100)
	case "todo":
		if items, ok := m["items"].([]any); ok {
			detail = fmt.Sprintf("%d items", len(items))
		}
	default:
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > 0 {
			detail = oneLine(fmt.Sprint(m[keys[0]]), 80)
		}
	}
	if detail == "" {
		return name
	}
	return name + " " + detail
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func intOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}
