// Package tools implements the small set of tools the agent can call: reading, searching, editing files
// and running commands. Every result is size-capped when it is created and errors are returned as results
// (with a hint), never as Go errors, so the model can react to them.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/llm"
)

// Result is what a tool returns to the model.
type Result struct {
	Output  string // text sent back to the model
	IsError bool
	Summary string // one short line for the UI, e.g. "7 matches"
}

func errorf(format string, a ...any) Result {
	msg := fmt.Sprintf(format, a...)
	return Result{Output: "ERROR: " + msg, IsError: true, Summary: firstLine(msg)}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// Tool is one capability exposed to the model.
type Tool interface {
	Name() string
	Def() llm.ToolDef
	// ReadOnly tools never change anything and may run concurrently with each other.
	ReadOnly() bool
	Run(ctx context.Context, env *Env, args json.RawMessage) Result
}

// Targeter is implemented by tools that touch the filesystem. It lists the paths (as the model wrote them)
// a call would touch so the permission layer can check them before the tool runs.
type Targeter interface {
	Targets(args json.RawMessage) []string
}

// Preview describes what a mutating call would do, for showing the user before approval.
type Preview struct {
	Path    string // absolute
	Create  bool
	Diff    string
	Added   int
	Removed int
}

// Previewer is implemented by tools whose effect can be shown as a diff before they run.
type Previewer interface {
	Preview(env *Env, args json.RawMessage) (Preview, error)
}

// Registry holds the available tools in a stable order.
type Registry struct {
	byName map[string]Tool
	order  []string
}

// Default returns the standard tool set.
func Default() *Registry {
	return WithRunner(runCommand{})
}

// WithRunner replaces the shell, so evaluations can offer a built-in check instead of executing code.
func WithRunner(runner Tool) *Registry {
	r := &Registry{byName: map[string]Tool{}}
	for _, t := range []Tool{
		readFile{}, listDir{}, findFiles{}, grepTool{}, editFile{}, writeFile{}, runner, todoTool{},
	} {
		r.byName[t.Name()] = t
		r.order = append(r.order, t.Name())
	}
	return r
}

func (r *Registry) Get(name string) (Tool, bool) { t, ok := r.byName[name]; return t, ok }
func (r *Registry) Known(name string) bool       { _, ok := r.byName[name]; return ok }

func (r *Registry) Names() []string { return append([]string(nil), r.order...) }

// Defs returns the tool definitions to send to the model.
func (r *Registry) Defs() []llm.ToolDef {
	out := make([]llm.ToolDef, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.byName[n].Def())
	}
	return out
}

func def(name, desc, params string) llm.ToolDef {
	return llm.ToolDef{Type: "function", Function: llm.FuncDef{Name: name, Description: desc, Parameters: json.RawMessage(params)}}
}

// Validate checks model-produced arguments against a tool's schema. It repairs the common small-model slips:
// numbers and booleans sent as strings, a missing "{}", stray unknown keys (dropped, reported in notes).
// The returned JSON contains only known keys with the right types.
func Validate(d llm.ToolDef, raw string) (json.RawMessage, []string, error) {
	var schema schemaNode
	if err := json.Unmarshal(d.Function.Parameters, &schema); err != nil {
		return nil, nil, fmt.Errorf("internal: bad schema for %s: %w", d.Function.Name, err)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "{}"
	}
	var in map[string]any
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		if obj, ok := firstJSONObject(raw); ok && json.Unmarshal([]byte(obj), &in) == nil {
			// fall through with the recovered object
		} else {
			return nil, nil, fmt.Errorf("the arguments are not a valid JSON object (%v). %s", err, usage(d.Function.Name, schema))
		}
	}
	out := map[string]any{}
	var notes []string
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ps, ok := schema.Properties[k]
		if !ok {
			notes = append(notes, fmt.Sprintf("ignored unknown argument %q", k))
			continue
		}
		v, err := ps.coerce(in[k])
		if err != nil {
			return nil, nil, fmt.Errorf("argument %q: %v. %s", k, err, usage(d.Function.Name, schema))
		}
		out[k] = v
	}
	var missing []string
	for _, k := range schema.Required {
		if _, ok := out[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, nil, fmt.Errorf("missing required argument(s): %s. %s", strings.Join(missing, ", "), usage(d.Function.Name, schema))
	}
	b, err := json.Marshal(out)
	return b, notes, err
}

type schemaNode struct {
	Type       string                `json:"type"`
	Properties map[string]schemaNode `json:"properties"`
	Required   []string              `json:"required"`
	Items      *schemaNode           `json:"items"`
	Enum       []string              `json:"enum"`
}

func (s schemaNode) coerce(v any) (any, error) {
	switch s.Type {
	case "string":
		switch x := v.(type) {
		case string:
			if len(s.Enum) > 0 && !contains(s.Enum, x) {
				return nil, fmt.Errorf("must be one of %s", strings.Join(s.Enum, ", "))
			}
			return x, nil
		case float64, bool:
			return fmt.Sprint(x), nil
		}
		return nil, fmt.Errorf("must be a string")
	case "integer":
		switch x := v.(type) {
		case float64:
			return int64(x), nil
		case string:
			var n int64
			if _, err := fmt.Sscanf(strings.TrimSpace(x), "%d", &n); err == nil {
				return n, nil
			}
		}
		return nil, fmt.Errorf("must be an integer")
	case "number":
		switch x := v.(type) {
		case float64:
			return x, nil
		case string:
			var n float64
			if _, err := fmt.Sscanf(strings.TrimSpace(x), "%g", &n); err == nil {
				return n, nil
			}
		}
		return nil, fmt.Errorf("must be a number")
	case "boolean":
		switch x := v.(type) {
		case bool:
			return x, nil
		case string:
			switch strings.ToLower(strings.TrimSpace(x)) {
			case "true", "yes", "1":
				return true, nil
			case "false", "no", "0":
				return false, nil
			}
		}
		return nil, fmt.Errorf("must be true or false")
	case "array":
		// A model may send an array as a JSON string.
		if str, ok := v.(string); ok {
			var arr []any
			if json.Unmarshal([]byte(str), &arr) == nil {
				v = arr
			}
		}
		arr, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("must be an array")
		}
		if s.Items == nil {
			return arr, nil
		}
		out := make([]any, 0, len(arr))
		for i, el := range arr {
			c, err := s.Items.coerce(el)
			if err != nil {
				return nil, fmt.Errorf("item %d: %v", i+1, err)
			}
			out = append(out, c)
		}
		return out, nil
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("must be an object")
		}
		out := map[string]any{}
		for k, ps := range s.Properties {
			if val, ok := m[k]; ok {
				c, err := ps.coerce(val)
				if err != nil {
					return nil, fmt.Errorf("%s: %v", k, err)
				}
				out[k] = c
			}
		}
		for _, k := range s.Required {
			if _, ok := out[k]; !ok {
				return nil, fmt.Errorf("missing %q", k)
			}
		}
		return out, nil
	}
	return v, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// usage renders a one-line reminder of a tool's arguments, e.g. `read_file(path: string, start?: integer)`.
func usage(name string, s schemaNode) string {
	keys := make([]string, 0, len(s.Properties))
	for k := range s.Properties {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ri, rj := contains(s.Required, keys[i]), contains(s.Required, keys[j])
		if ri != rj {
			return ri
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		opt := "?"
		if contains(s.Required, k) {
			opt = ""
		}
		parts = append(parts, fmt.Sprintf("%s%s: %s", k, opt, s.Properties[k].Type))
	}
	return fmt.Sprintf("Usage: %s(%s)", name, strings.Join(parts, ", "))
}

// firstJSONObject extracts the first balanced {...} from s (models sometimes wrap arguments in prose).
func firstJSONObject(s string) (string, bool) {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return "", false
	}
	depth, inStr, esc := 0, false, false
	for i := start; i < len(s); i++ {
		c := s[i]
		switch {
		case esc:
			esc = false
		case inStr && c == '\\':
			esc = true
		case c == '"':
			inStr = !inStr
		case inStr:
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				return s[start : i+1], true
			}
		}
	}
	return "", false
}

// truncateLine shortens an over-long line, saying how much was cut.
func truncateLine(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%s… [+%d chars]", s[:cut], len(s)-cut)
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
