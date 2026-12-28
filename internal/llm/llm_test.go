package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/netguard"
)

func sse(w http.ResponseWriter, chunks ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	f := w.(http.Flusher)
	for _, c := range chunks {
		fmt.Fprintf(w, "data: %s\n\n", c)
		f.Flush()
	}
}

func newClient(ts *httptest.Server) *Client {
	return &Client{BaseURL: ts.URL, APIKey: "k", HTTP: netguard.LoopbackClient()}
}

func TestChatStreamsTextReasoningAndToolCalls(t *testing.T) {
	var gotReq map[string]any
	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		sse(w,
			`{"choices":[{"delta":{"role":"assistant","content":null}}]}`,
			`{"choices":[{"delta":{"reasoning_content":"hmm "}}]}`,
			`{"choices":[{"delta":{"reasoning_content":"ok"}}]}`,
			`{"choices":[{"delta":{"content":"Let me "}}]}`,
			`{"choices":[{"delta":{"content":"look."}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a1","type":"function","function":{"name":"read_file","arguments":"{\"pa"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"x.go\"}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"a2","type":"function","function":{"name":"grep","arguments":"{}"}}]}}]}`,
			`{"choices":[{"finish_reason":"tool_calls","delta":{}}]}`,
			`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":64}},"timings":{"prompt_n":36,"cache_n":64,"predicted_per_second":55.5}}`,
			`[DONE]`)
	}))
	defer ts.Close()

	var text, reason strings.Builder
	var started []string
	resp, err := newClient(ts).Chat(context.Background(), Request{
		Messages: []Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "", Reasoning: "secret"}},
		Tools:    []ToolDef{{Type: "function", Function: FuncDef{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}}},
		Sampling: Sampling{Temperature: 0.6, TopP: 0.95, TopK: 20},
		Template: map[string]any{"enable_thinking": false},
	}, Handler{
		OnText:      func(s string) { text.WriteString(s) },
		OnReasoning: func(s string) { reason.WriteString(s) },
		OnToolStart: func(i int, n string) { started = append(started, fmt.Sprintf("%d:%s", i, n)) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer k" {
		t.Errorf("auth header = %q", gotAuth)
	}
	if gotReq["stream"] != true || gotReq["top_k"].(float64) != 20 || gotReq["cache_prompt"] != true {
		t.Errorf("request fields: %v", gotReq)
	}
	if kw, _ := gotReq["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != false {
		t.Errorf("chat_template_kwargs = %v", gotReq["chat_template_kwargs"])
	}
	msgs := gotReq["messages"].([]any)
	if _, has := msgs[1].(map[string]any)["reasoning_content"]; !has {
		t.Errorf("reasoning_content should be sent by default")
	}
	if text.String() != "Let me look." || reason.String() != "hmm ok" {
		t.Errorf("text=%q reason=%q", text.String(), reason.String())
	}
	if strings.Join(started, ",") != "0:read_file,1:grep" {
		t.Errorf("started = %v", started)
	}
	m := resp.Message
	if m.Content != "Let me look." || m.Reasoning != "hmm ok" || len(m.ToolCalls) != 2 {
		t.Fatalf("message = %+v", m)
	}
	if tc := m.ToolCalls[0]; tc.ID != "a1" || tc.Function.Name != "read_file" || tc.Function.Arguments != `{"path":"x.go"}` {
		t.Errorf("call 0 = %+v", tc)
	}
	if resp.FinishReason != "tool_calls" || resp.Usage.PromptTokens != 100 || resp.Usage.CachedTokens != 64 || resp.Timings.PredictedPerSec != 55.5 {
		t.Errorf("finish/usage/timings = %q %+v %+v", resp.FinishReason, resp.Usage, resp.Timings)
	}
}

func TestChatDropReasoning(t *testing.T) {
	var got struct{ Messages []map[string]any }
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		sse(w, `{"choices":[{"finish_reason":"stop","delta":{"content":"ok"}}]}`, `[DONE]`)
	}))
	defer ts.Close()
	in := []Message{{Role: "assistant", Content: "a", Reasoning: "r"}}
	if _, err := newClient(ts).Chat(context.Background(), Request{Messages: in, DropReasoning: true}, Handler{}); err != nil {
		t.Fatal(err)
	}
	if _, has := got.Messages[0]["reasoning_content"]; has {
		t.Error("reasoning was sent")
	}
	if in[0].Reasoning != "r" {
		t.Error("caller's messages were modified")
	}
}

func TestContextExceededError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":{"code":400,"message":"request (40000 tokens) exceeds the available context size (32768 tokens)","type":"exceed_context_size_error","n_prompt_tokens":40000,"n_ctx":32768}}`)
	}))
	defer ts.Close()
	_, err := newClient(ts).Chat(context.Background(), Request{}, Handler{})
	ae, ok := err.(*APIError)
	if !ok || !ae.IsContextExceeded() || ae.PromptTokens != 40000 || ae.Ctx != 32768 {
		t.Fatalf("err = %#v", err)
	}
}

func TestMidStreamErrorAndTruncation(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, `{"choices":[{"delta":{"content":"par"}}]}`, `{"error":{"code":500,"message":"boom","type":"server_error"}}`)
	}))
	defer ts.Close()
	resp, err := newClient(ts).Chat(context.Background(), Request{}, Handler{})
	if err == nil || !strings.Contains(err.Error(), "boom") || resp.Message.Content != "par" {
		t.Fatalf("resp=%+v err=%v", resp.Message, err)
	}

	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, `{"choices":[{"delta":{"content":"par"}}]}`)
	}))
	defer ts2.Close()
	if _, err := newClient(ts2).Chat(context.Background(), Request{}, Handler{}); err == nil || !strings.Contains(err.Error(), "closed the stream") {
		t.Fatalf("expected truncated-stream error, got %v", err)
	}
}

func TestCancelKeepsPartialText(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, `{"choices":[{"delta":{"content":"partial"}}]}`)
		<-r.Context().Done()
	}))
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	resp, err := newClient(ts).Chat(ctx, Request{}, Handler{OnText: func(string) { go func() { time.Sleep(20 * time.Millisecond); cancel() }() }})
	if err != context.Canceled || resp.Message.Content != "partial" {
		t.Fatalf("resp=%q err=%v", resp.Message.Content, err)
	}
}

func TestRemoteHostIsBlocked(t *testing.T) {
	c := &Client{BaseURL: "http://93.184.216.34:80", HTTP: netguard.LoopbackClient()}
	if _, err := c.Chat(context.Background(), Request{}, Handler{}); err == nil || !strings.Contains(err.Error(), "not a loopback") {
		t.Fatalf("expected loopback block, got %v", err)
	}
}

func known(names ...string) func(string) bool {
	return func(n string) bool {
		for _, k := range names {
			if k == n {
				return true
			}
		}
		return false
	}
}

func TestExtractToolCalls(t *testing.T) {
	xml := "Sure.\n<tool_call>\n<function=edit_file>\n<parameter=path>\nmain.go\n</parameter>\n<parameter=new_string>\nline1\nline2\n</parameter>\n</function>\n</tool_call>"
	clean, calls := ExtractToolCalls(xml, known("edit_file"))
	if clean != "Sure." || len(calls) != 1 || calls[0].Function.Name != "edit_file" {
		t.Fatalf("xml: clean=%q calls=%+v", clean, calls)
	}
	var args map[string]string
	_ = json.Unmarshal([]byte(calls[0].Function.Arguments), &args)
	if args["path"] != "main.go" || args["new_string"] != "line1\nline2" {
		t.Errorf("args = %v", args)
	}

	js := `<tool_call>{"name":"read_file","arguments":{"path":"a.go","start":3}}</tool_call>`
	clean, calls = ExtractToolCalls(js, known("read_file"))
	if clean != "" || len(calls) != 1 || calls[0].Function.Arguments != `{"path":"a.go","start":3}` {
		t.Fatalf("json: clean=%q calls=%+v", clean, calls)
	}

	bare := "```json\n{\"name\":\"grep\",\"parameters\":{\"pattern\":\"x\"}}\n```"
	if _, calls = ExtractToolCalls(bare, known("grep")); len(calls) != 1 || calls[0].Function.Arguments != `{"pattern":"x"}` {
		t.Errorf("fenced: %+v", calls)
	}

	// Things that must NOT become tool calls.
	for name, s := range map[string]string{
		"unknown tool":     `<tool_call>{"name":"rm_rf","arguments":{}}</tool_call>`,
		"unterminated":     `<tool_call>{"name":"grep","arguments":{"pattern":"x"}}`,
		"code sample":      "Use it like:\n```json\n{\"name\":\"grep\",\"arguments\":{}}\n```\nand then run.",
		"plain":            "nothing to see",
		"invalid json arg": `<tool_call>{"name":"grep","arguments":{"pattern":}}</tool_call>`,
	} {
		if clean, calls := ExtractToolCalls(s, known("grep")); len(calls) != 0 || clean != s {
			t.Errorf("%s: got clean=%q calls=%+v", name, clean, calls)
		}
	}
}
