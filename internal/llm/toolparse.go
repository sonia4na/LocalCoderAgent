package llm

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

var (
	toolBlockRE = regexp.MustCompile(`(?s)<tool_call>(.*?)</tool_call>`)
	funcRE      = regexp.MustCompile(`(?s)<function=([^>\s]+)>(.*?)</function>`)
	paramRE     = regexp.MustCompile(`(?s)<parameter=([^>\s]+)>(.*?)</parameter>`)
	fenceRE     = regexp.MustCompile("(?s)^```(?:json)?\\s*(\\{.*\\})\\s*```$")
)

// ExtractToolCalls is the fallback for replies where the server did not turn a tool call into structured
// tool_calls and it is still sitting in the text. It understands the two formats Qwen models emit
// (JSON inside <tool_call>, and <function=name><parameter=key>value</parameter></function>) and a reply that
// consists of nothing but one JSON object naming a known tool. Calls to unknown tools are left in the text.
// Parameter values from the XML-like format are always strings; the caller coerces them using the tool schema.
func ExtractToolCalls(content string, known func(name string) bool) (clean string, calls []ToolCall) {
	n := 0
	add := func(name, args string) {
		n++
		calls = append(calls, ToolCall{
			ID: fmt.Sprintf("call_fb_%d", n), Type: "function",
			Function: FuncCall{Name: name, Arguments: args},
		})
	}
	clean = toolBlockRE.ReplaceAllStringFunc(content, func(block string) string {
		inner := toolBlockRE.FindStringSubmatch(block)[1]
		before := len(calls)
		parseBlock(strings.TrimSpace(inner), known, add)
		if len(calls) == before {
			return block
		}
		return ""
	})
	if len(calls) == 0 {
		trimmed := strings.TrimSpace(content)
		if m := fenceRE.FindStringSubmatch(trimmed); m != nil {
			trimmed = m[1]
		}
		if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
			if parseJSONCall(trimmed, known, add) {
				return "", calls
			}
		}
		return content, nil
	}
	return strings.TrimSpace(clean), calls
}

func parseBlock(inner string, known func(string) bool, add func(name, args string)) {
	if strings.HasPrefix(inner, "{") {
		parseJSONCall(inner, known, add)
		return
	}
	for _, fm := range funcRE.FindAllStringSubmatch(inner, -1) {
		name := fm[1]
		if !known(name) {
			continue
		}
		args := map[string]string{}
		for _, pm := range paramRE.FindAllStringSubmatch(fm[2], -1) {
			v := strings.TrimPrefix(pm[2], "\r\n")
			v = strings.TrimPrefix(v, "\n")
			v = strings.TrimSuffix(v, "\n")
			v = strings.TrimSuffix(v, "\r")
			args[pm[1]] = v
		}
		keys := make([]string, 0, len(args))
		for k := range args {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			kj, _ := json.Marshal(k)
			vj, _ := json.Marshal(args[k])
			b.Write(kj)
			b.WriteByte(':')
			b.Write(vj)
		}
		b.WriteByte('}')
		add(name, b.String())
	}
}

func parseJSONCall(s string, known func(string) bool, add func(name, args string)) bool {
	var v struct {
		Name       string          `json:"name"`
		Arguments  json.RawMessage `json:"arguments"`
		Parameters json.RawMessage `json:"parameters"`
	}
	if err := json.Unmarshal([]byte(s), &v); err != nil || v.Name == "" || !known(v.Name) {
		return false
	}
	raw := v.Arguments
	if len(raw) == 0 {
		raw = v.Parameters
	}
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	// Some models double-encode the arguments as a JSON string.
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		raw = json.RawMessage(asStr)
	}
	if !json.Valid(raw) {
		return false
	}
	add(v.Name, string(raw))
	return true
}
