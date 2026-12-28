package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// TodoItem is one entry of the checklist the model keeps for itself.
type TodoItem struct {
	Text   string `json:"text"`
	Status string `json:"status"` // pending | in_progress | done
}

// TodoList is the model-maintained checklist shown to the user.
type TodoList struct {
	mu    sync.Mutex
	items []TodoItem
}

func (t *TodoList) Set(items []TodoItem) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.items = append([]TodoItem(nil), items...)
}

func (t *TodoList) Items() []TodoItem {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]TodoItem(nil), t.items...)
}

type todoTool struct{}

func (todoTool) Name() string   { return "todo" }
func (todoTool) ReadOnly() bool { return false }
func (todoTool) Def() llmDef {
	return def("todo",
		"Keep a short checklist for a multi-step task. Send the whole list each time; mark steps pending, in_progress or done.",
		`{"type":"object","properties":{"items":{"type":"array","items":{"type":"object","properties":{"text":{"type":"string"},"status":{"type":"string","enum":["pending","in_progress","done"]}},"required":["text","status"]}}},"required":["items"]}`)
}

func (todoTool) Run(ctx context.Context, env *Env, raw json.RawMessage) Result {
	var a struct {
		Items []TodoItem `json:"items"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return errorf("bad arguments: %v", err)
	}
	if len(a.Items) > 30 {
		return errorf("too many items (%d); keep the list to 30 or fewer", len(a.Items))
	}
	for i := range a.Items {
		a.Items[i].Text = strings.TrimSpace(a.Items[i].Text)
	}
	env.Todos.Set(a.Items)
	var done, active int
	for _, it := range a.Items {
		switch it.Status {
		case "done":
			done++
		case "in_progress":
			active++
		}
	}
	msg := fmt.Sprintf("Todo list updated: %d done, %d in progress, %d pending.", done, active, len(a.Items)-done-active)
	return Result{Output: msg, Summary: fmt.Sprintf("%d/%d done", done, len(a.Items))}
}
