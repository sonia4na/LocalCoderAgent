package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/repl"
)

type testProvider struct {
	eng     repl.Engine
	loads   []string
	stopped bool
}

func (b *testProvider) Models() []repl.ModelEntry {
	var entries []repl.ModelEntry
	for _, alias := range []string{"starter", "flagship"} {
		m, _ := catalog.Find(alias)
		entries = append(entries, repl.ModelEntry{ID: m.ID, Label: m.Label()})
	}
	return entries
}

func (b *testProvider) Stopped() bool { return b.stopped }

func (b *testProvider) Restart(ctx context.Context) (repl.Engine, error) {
	return b.Switch(ctx, "restart")
}

func (b *testProvider) Switch(ctx context.Context, id string) (repl.Engine, error) {
	b.loads = append(b.loads, id)
	b.stopped = false
	return b.eng, nil
}

func fakeGateway(t *testing.T, upstream http.HandlerFunc) (*gateway, *testProvider) {
	t.Helper()
	s := httptest.NewServer(upstream)
	t.Cleanup(s.Close)
	b := &testProvider{eng: repl.Engine{Client: &llm.Client{BaseURL: s.URL, HTTP: s.Client(), APIKey: "internal"}, Ctx: 8192}}
	return &gateway{backend: b, slot: make(chan struct{}, 1), key: "editor", run: providerRun{Token: "control"}}, b
}

func apiRequest(path, body, key string) *http.Request {
	method := "POST"
	if body == "" {
		method = "GET"
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	return req
}

func TestProviderLimitsEditorAccess(t *testing.T) {
	g, b := fakeGateway(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected completion") })
	for _, tc := range []struct {
		path, body, key string
		code            int
	}{
		{"/v1/models", "", "wrong", 401},
		{"/lca/stop", "{}", "editor", 401},
		{"/v1/chat/completions", `{"model":"C:\\user.gguf","messages":[{"role":"user","content":"hello"}]}`, "editor", 404},
		{"/v1/chat/completions", `{"model":"starter","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`, "editor", 400},
		{"/v1/chat/completions", `{}`, "editor", 400},
		{"/v1/models", "", "editor", 200},
	} {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, apiRequest(tc.path, tc.body, tc.key))
		if rec.Code != tc.code || !json.Valid(rec.Body.Bytes()) {
			t.Errorf("%s: %d %s", tc.path, rec.Code, rec.Body)
		}
		if tc.code == 200 && (!strings.Contains(rec.Body.String(), `"id":"qwen3.5-4b"`) || !strings.Contains(rec.Body.String(), `"id":"qwen4-35b-a3b"`)) {
			t.Errorf("missing public model names: %s", rec.Body)
		}
	}
	if len(b.loads) > 0 {
		t.Fatal("invalid requests must not load a model")
	}
}

func TestProviderReusesSwitchesAndRecovers(t *testing.T) {
	g, b := fakeGateway(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Authorization") != "Bearer internal" || r.URL.Path != "/v1/chat/completions" ||
			!strings.Contains(string(body), `"tools":[`) || !strings.Contains(string(body), `"model":"qwen`) {
			t.Errorf("bad upstream request: %s %v", body, err)
		}
		sendJSON(w, 200, map[string]string{"object": "chat.completion"})
	})
	for i, model := range []string{"starter", "qwen3.5-4b", "flagship", "local"} {
		if i == 3 {
			b.stopped = true
		}
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function"}]}`, model)
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, apiRequest("/v1/chat/completions", body, "editor"))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"chat.completion"`) {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	first, _ := catalog.Find("starter")
	second, _ := catalog.Find("flagship")
	if got := strings.Join(b.loads, ","); got != first.ID+","+second.ID+",restart" {
		t.Fatal(got)
	}
}

func TestProviderStreamsBeforeSwitching(t *testing.T) {
	release := make(chan struct{})
	g, _ := fakeGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, "data: first")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprintln(w, "data: [DONE]")
	})
	s := httptest.NewServer(g)
	defer s.Close()
	defer close(release)
	c := s.Client()
	c.Timeout = 3 * time.Second
	req, _ := http.NewRequest("POST", s.URL+"/v1/chat/completions", strings.NewReader(`{"model":"starter","messages":[{"content":"hi"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer editor")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "data: first\n" {
		t.Fatal(line, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	g.ServeHTTP(httptest.NewRecorder(), apiRequest("/lca/load", `{"model":"flagship"}`, "control").WithContext(ctx))
	if ctx.Err() == nil {
		t.Fatal("switched before the stream finished")
	}
	release <- struct{}{}
	if line, err := reader.ReadString('\n'); err != nil || line != "data: [DONE]\n" {
		t.Fatal(line, err)
	}
}
