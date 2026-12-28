// Package llm is a small client for llama-server's OpenAI-compatible chat API.
// It talks to the local engine only (see netguard.LoopbackClient).
package llm

import (
	"encoding/json"
	"fmt"
)

// Message is one chat message in OpenAI wire format, so it can be stored and replayed as-is.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	Reasoning  string     `json:"reasoning_content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// ToolCall is a model request to run one tool. Arguments is the raw JSON text the model produced.
type ToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function FuncCall `json:"function"`
}

type FuncCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolDef describes a tool to the model (JSON-schema parameters).
type ToolDef struct {
	Type     string  `json:"type"`
	Function FuncDef `json:"function"`
}

type FuncDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// Sampling holds the decoding parameters; the recommended values differ for thinking and instant modes.
type Sampling struct {
	Temperature     float64
	TopP            float64
	TopK            int
	MinP            float64
	PresencePenalty float64
}

// Request is one chat completion call.
type Request struct {
	Messages  []Message
	Tools     []ToolDef
	Sampling  Sampling
	MaxTokens int
	// Template is passed to the chat template as chat_template_kwargs (e.g. enable_thinking).
	Template map[string]any
	// DropReasoning leaves reasoning_content out of the assistant messages that are sent.
	DropReasoning bool
}

// Handler receives streaming events. Every field is optional.
type Handler struct {
	OnText      func(delta string)
	OnReasoning func(delta string)
	// OnToolStart fires once per tool call, as soon as its name is known.
	OnToolStart func(index int, name string)
}

type Usage struct {
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
}

// Timings are the engine's own measurements for the request.
type Timings struct {
	CacheN          int     `json:"cache_n"`
	PromptN         int     `json:"prompt_n"`
	PromptMS        float64 `json:"prompt_ms"`
	PromptPerSecond float64 `json:"prompt_per_second"`
	PredictedN      int     `json:"predicted_n"`
	PredictedMS     float64 `json:"predicted_ms"`
	PredictedPerSec float64 `json:"predicted_per_second"`
}

// Response is the assembled result of a streamed completion.
type Response struct {
	Message      Message
	FinishReason string
	Usage        Usage
	Timings      Timings
}

// APIError is an error reported by the server.
type APIError struct {
	Status       int
	Type         string
	Message      string
	PromptTokens int
	Ctx          int
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("the engine returned HTTP %d", e.Status)
	}
	return fmt.Sprintf("the engine returned HTTP %d: %s", e.Status, e.Message)
}

// IsContextExceeded reports whether the prompt did not fit in the engine's context window.
func (e *APIError) IsContextExceeded() bool {
	return e.Type == "exceed_context_size_error"
}
