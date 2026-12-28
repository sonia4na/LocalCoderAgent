package llm

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// Client talks to one llama-server instance.
type Client struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client
}

type wireRequest struct {
	Model              string         `json:"model"`
	Messages           []Message      `json:"messages"`
	Tools              []ToolDef      `json:"tools,omitempty"`
	ParallelToolCalls  bool           `json:"parallel_tool_calls,omitempty"`
	Stream             bool           `json:"stream"`
	StreamOptions      streamOptions  `json:"stream_options"`
	MaxTokens          int            `json:"max_tokens,omitempty"`
	Temperature        float64        `json:"temperature"`
	TopP               float64        `json:"top_p"`
	TopK               int            `json:"top_k"`
	MinP               float64        `json:"min_p"`
	PresencePenalty    float64        `json:"presence_penalty"`
	CachePrompt        bool           `json:"cache_prompt"`
	ChatTemplateKwargs map[string]any `json:"chat_template_kwargs,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireChunk struct {
	Choices []struct {
		FinishReason *string `json:"finish_reason"`
		Delta        struct {
			Content   string `json:"content"`
			Reasoning string `json:"reasoning_content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		Details          struct {
			Cached int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Timings *Timings        `json:"timings"`
	Error   json.RawMessage `json:"error"`
}

// Chat runs one streamed completion and returns the assembled assistant message.
// Cancelling ctx aborts the request; whatever arrived before that is returned with ctx.Err().
func (c *Client) Chat(ctx context.Context, req Request, h Handler) (Response, error) {
	msgs := req.Messages
	if req.DropReasoning {
		msgs = make([]Message, len(req.Messages))
		copy(msgs, req.Messages)
		for i := range msgs {
			msgs[i].Reasoning = ""
		}
	}
	w := wireRequest{
		Model:              cmp.Or(c.Model, "local"),
		Messages:           msgs,
		Tools:              req.Tools,
		ParallelToolCalls:  len(req.Tools) > 0,
		Stream:             true,
		StreamOptions:      streamOptions{IncludeUsage: true},
		MaxTokens:          req.MaxTokens,
		Temperature:        req.Sampling.Temperature,
		TopP:               req.Sampling.TopP,
		TopK:               req.Sampling.TopK,
		MinP:               req.Sampling.MinP,
		PresencePenalty:    req.Sampling.PresencePenalty,
		CachePrompt:        true,
		ChatTemplateKwargs: req.Template,
	}
	body, err := json.Marshal(w)
	if err != nil {
		return Response{}, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "text/event-stream")
	if c.APIKey != "" {
		hreq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	hc := c.HTTP
	if hc == nil {
		return Response{}, errors.New("llm: Client.HTTP is not set")
	}
	resp, err := hc.Do(hreq)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Response{}, parseAPIError(resp.StatusCode, resp.Body)
	}
	return readStream(ctx, resp.Body, h)
}

func parseAPIError(status int, r io.Reader) error {
	raw, _ := io.ReadAll(io.LimitReader(r, 1<<16))
	e := &APIError{Status: status}
	fillAPIError(e, raw)
	if e.Message == "" {
		e.Message = strings.TrimSpace(string(raw))
	}
	return e
}

func fillAPIError(e *APIError, raw []byte) {
	var env struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Type    string `json:"type"`
			N       int    `json:"n_prompt_tokens"`
			Ctx     int    `json:"n_ctx"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &env) == nil {
		e.Message, e.Type, e.PromptTokens, e.Ctx = env.Error.Message, env.Error.Type, env.Error.N, env.Error.Ctx
		if e.Status == 0 {
			e.Status = env.Error.Code
		}
		return
	}
	// A bare string error: {"error":"..."}
	var s struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &s) == nil {
		e.Message = s.Error
	}
}

type partialCall struct {
	id, typ, name string
	args          strings.Builder
	started       bool
}

func readStream(ctx context.Context, r io.Reader, h Handler) (Response, error) {
	var (
		out     Response
		text    strings.Builder
		reason  strings.Builder
		calls   = map[int]*partialCall{}
		sawDone bool
	)
	build := func() Response {
		out.Message = Message{Role: "assistant", Content: text.String(), Reasoning: reason.String()}
		idx := make([]int, 0, len(calls))
		for i := range calls {
			idx = append(idx, i)
		}
		sort.Ints(idx)
		for _, i := range idx {
			pc := calls[i]
			if pc.name == "" {
				continue
			}
			id := pc.id
			if id == "" {
				id = fmt.Sprintf("call_%d", i)
			}
			out.Message.ToolCalls = append(out.Message.ToolCalls, ToolCall{
				ID: id, Type: "function",
				Function: FuncCall{Name: pc.name, Arguments: pc.args.String()},
			})
		}
		return out
	}

	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if payload, ok := strings.CutPrefix(line, "data:"); ok {
			payload = strings.TrimSpace(payload)
			if payload == "[DONE]" {
				sawDone = true
				break
			}
			if payload != "" {
				var ck wireChunk
				if jerr := json.Unmarshal([]byte(payload), &ck); jerr != nil {
					return build(), fmt.Errorf("the engine sent an unreadable stream chunk: %w", jerr)
				}
				if len(ck.Error) > 0 && string(ck.Error) != "null" {
					e := &APIError{}
					fillAPIError(e, []byte(`{"error":`+string(ck.Error)+`}`))
					if e.Status == 0 {
						e.Status = 500
					}
					return build(), e
				}
				for _, ch := range ck.Choices {
					d := ch.Delta
					if d.Reasoning != "" {
						reason.WriteString(d.Reasoning)
						if h.OnReasoning != nil {
							h.OnReasoning(d.Reasoning)
						}
					}
					if d.Content != "" {
						text.WriteString(d.Content)
						if h.OnText != nil {
							h.OnText(d.Content)
						}
					}
					for _, tc := range d.ToolCalls {
						pc := calls[tc.Index]
						if pc == nil {
							pc = &partialCall{}
							calls[tc.Index] = pc
						}
						if tc.ID != "" {
							pc.id = tc.ID
						}
						if tc.Function.Name != "" {
							pc.name += tc.Function.Name
						}
						pc.args.WriteString(tc.Function.Arguments)
						if !pc.started && pc.name != "" {
							pc.started = true
							if h.OnToolStart != nil {
								h.OnToolStart(tc.Index, pc.name)
							}
						}
					}
					if ch.FinishReason != nil && *ch.FinishReason != "" {
						out.FinishReason = *ch.FinishReason
					}
				}
				if ck.Usage != nil {
					out.Usage = Usage{ck.Usage.PromptTokens, ck.Usage.CompletionTokens, ck.Usage.Details.Cached}
				}
				if ck.Timings != nil {
					out.Timings = *ck.Timings
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if ctx.Err() != nil {
				return build(), ctx.Err()
			}
			return build(), fmt.Errorf("the connection to the engine dropped: %w", err)
		}
	}
	if ctx.Err() != nil {
		return build(), ctx.Err()
	}
	if !sawDone && out.FinishReason == "" {
		return build(), errors.New("the engine closed the stream before the reply was finished (did it crash?)")
	}
	return build(), nil
}
