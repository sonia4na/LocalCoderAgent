package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/repl"
)

// The engine has one slot. Hold it through the last streamed byte so a second
// client cannot unload the model under an active completion.
type gateway struct {
	backend repl.Backend
	key     string
	run     providerRun
	cancel  context.CancelFunc
	slot    chan struct{}
	active  repl.Engine

	mu     sync.Mutex
	status providerStatus
}

type providerStatus struct {
	Model        string
	Label        string
	Context      int
	RequestedCtx int
	Engine       string
	Models       []repl.ModelEntry
}

func publicModelID(id string) string {
	if m, ok := catalog.Find(id); ok && m.Default {
		return m.Family
	}
	return id
}

func matchInstalled(models []repl.ModelEntry, name string) string {
	m, known := catalog.Find(name)
	for _, entry := range models {
		if strings.EqualFold(entry.ID, name) || (known && entry.ID == m.ID) {
			return entry.ID
		}
	}
	return ""
}

func sendJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func apiError(w http.ResponseWriter, status int, kind, message string) {
	sendJSON(w, status, map[string]any{"error": map[string]string{"type": kind, "message": message}})
}

func (g *gateway) snapshot() providerStatus {
	g.mu.Lock()
	s := g.status
	g.mu.Unlock()
	s.Models = g.backend.Models()
	if g.backend.Stopped() {
		s.Context = 0
	}
	return s
}

func (g *gateway) activate(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	current := g.status.Model
	g.mu.Unlock()
	if current == id && !g.backend.Stopped() {
		return nil
	}
	var eng repl.Engine
	var err error
	if current == id {
		eng, err = g.backend.Restart(ctx)
	} else {
		eng, err = g.backend.Switch(ctx, id)
	}
	// A failed switch can restore the previous model on a different private port.
	if eng.Client != nil {
		g.active = eng
		g.mu.Lock()
		if err == nil {
			g.status.Model = id
		}
		g.status.Context, g.status.Label = eng.Ctx, eng.Label
		g.mu.Unlock()
	}
	return err
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet && r.URL.Path == "/health" {
		sendJSON(w, 200, map[string]string{"instance": g.run.ID})
		return
	}
	auth := []byte(r.Header.Get("Authorization"))
	control := subtle.ConstantTimeCompare(auth, []byte("Bearer "+g.run.Token)) == 1
	if !control && (strings.HasPrefix(r.URL.Path, "/lca/") || subtle.ConstantTimeCompare(auth, []byte("Bearer "+g.key)) != 1) {
		apiError(w, 401, "authentication_error", "Use the local API key from lca serve key.")
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /lca/status":
		sendJSON(w, 200, g.snapshot())
	case "POST /lca/stop":
		sendJSON(w, 200, map[string]bool{"stopping": true})
		g.cancel()
	case "GET /v1/models":
		data := []map[string]any{}
		for _, m := range g.backend.Models() {
			data = append(data, map[string]any{"id": publicModelID(m.ID), "object": "model", "created": 0, "owned_by": "lca"})
		}
		sendJSON(w, 200, map[string]any{"object": "list", "data": data})
	case "POST /lca/load", "POST /v1/chat/completions":
		g.complete(w, r)
	default:
		apiError(w, 404, "invalid_request_error", "Use GET /v1/models or POST /v1/chat/completions.")
	}
}

func (g *gateway) complete(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
	if err != nil {
		apiError(w, 413, "invalid_request_error", "Cannot read request (16 MiB limit).")
		return
	}
	var fields map[string]json.RawMessage
	var model string
	if json.Unmarshal(body, &fields) != nil || json.Unmarshal(fields["model"], &model) != nil || model == "" {
		apiError(w, 400, "invalid_request_error", "Expected a JSON object with a model ID.")
		return
	}
	load := r.URL.Path == "/lca/load"
	if !load && !textMessages(fields["messages"]) {
		apiError(w, 400, "invalid_request_error", "Provide messages with text or tool calls only.")
		return
	}
	select {
	case g.slot <- struct{}{}:
		defer func() { <-g.slot }()
	case <-r.Context().Done():
		return
	}
	s := g.snapshot()
	id := matchInstalled(s.Models, model)
	if model == "local" || model == "auto" {
		id = s.Model
	}
	if id == "" {
		apiError(w, 404, "model_not_found", "Model not installed. Check /v1/models or run lca pull.")
		return
	}
	if err := g.activate(r.Context(), id); err != nil {
		apiError(w, 503, "server_error", err.Error())
		return
	}
	if load {
		sendJSON(w, 200, g.snapshot())
		return
	}
	fields["model"], _ = json.Marshal(publicModelID(id))
	payload, err := json.Marshal(fields)
	if err != nil {
		apiError(w, 400, "invalid_request_error", err.Error())
		return
	}
	c := g.active.Client
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, c.BaseURL+"/v1/chat/completions", bytes.NewReader(payload))
	if err != nil {
		apiError(w, 500, "server_error", err.Error())
		return
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		apiError(w, 502, "server_error", "Local engine unavailable: "+err.Error())
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(streamWriter{w}, resp.Body); err != nil && !errors.Is(err, context.Canceled) {
		// Do not turn an interrupted stream into a successful, truncated JSON response.
		panic(http.ErrAbortHandler)
	}
}

func textMessages(data json.RawMessage) bool {
	var msgs []struct{ Content json.RawMessage }
	if json.Unmarshal(data, &msgs) != nil || len(msgs) == 0 {
		return false
	}
	for _, m := range msgs {
		if len(m.Content) == 0 || m.Content[0] == '"' {
			continue
		}
		var parts []struct{ Type string }
		if json.Unmarshal(m.Content, &parts) != nil {
			return false
		}
		for _, p := range parts {
			if p.Type != "text" {
				return false
			}
		}
	}
	return true
}

type streamWriter struct{ http.ResponseWriter }

func (w streamWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err == nil {
		err = http.NewResponseController(w.ResponseWriter).Flush()
	}
	return n, err
}
