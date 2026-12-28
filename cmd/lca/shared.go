package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/dl"
	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/netguard"
	"github.com/sonia4na/LocalCoderAgent/internal/repl"
)

// Only LCA processes in this data folder share the per-run control token.
// Editors get a separate persistent key that cannot stop the server.
type providerRun struct {
	Port  int
	ID    string
	Token string
}

func providerDir(a *app) string { return filepath.Join(a.paths.Home, "provider") }

func (p providerRun) url() string { return fmt.Sprintf("http://127.0.0.1:%d", p.Port) }

func providerHTTP() *http.Client {
	client := netguard.LoopbackClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

func (p providerRun) call(ctx context.Context, method, path, model string, out any) error {
	body, _ := json.Marshal(map[string]string{"model": model})
	req, err := http.NewRequestWithContext(ctx, method, p.url()+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if path != "/health" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
	}
	req.Header.Set("Content-Type", "application/json")
	client := providerHTTP()
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var failure struct{ Error struct{ Message string } }
		if dec.Decode(&failure) == nil && failure.Error.Message != "" {
			return errors.New(failure.Error.Message)
		}
		return fmt.Errorf("local provider returned %s", resp.Status)
	}
	if out == nil {
		return nil
	}
	return dec.Decode(out)
}

func findProvider(ctx context.Context, a *app) (*providerRun, error) {
	dir := providerDir(a)
	data, err := os.ReadFile(filepath.Join(dir, "running.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// A hard shutdown can leave a stale file. Never send a credential to a
	// process that happens to have claimed the old port.
	unlock, err := dl.LockFile(filepath.Join(dir, "server.lock"))
	if err == nil {
		unlock()
		return nil, nil
	}
	if !errors.Is(err, dl.ErrBusy) {
		return nil, err
	}
	var run providerRun
	if json.Unmarshal(data, &run) != nil || run.ID == "" || run.Token == "" || run.Port < 1 || run.Port > 65535 {
		return nil, errors.New("invalid local provider state; restart lca serve")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var health struct{ Instance string }
	if err := run.call(ctx, "GET", "/health", "", &health); err != nil {
		return nil, fmt.Errorf("local provider is not responding: %w", err)
	}
	if health.Instance != run.ID {
		return nil, errors.New("the local endpoint is not this LCA server")
	}
	return &run, nil
}

func (p providerRun) status(ctx context.Context) (providerStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var s providerStatus
	err := p.call(ctx, "GET", "/lca/status", "", &s)
	return s, err
}

// Each chat pins its own requested ID, even when another client switches models.
type sharedChat struct {
	run providerRun
	s   providerStatus
}

func (c *sharedChat) Models() []repl.ModelEntry { return c.s.Models }
func (c *sharedChat) Stopped() bool             { return false } // gateway reloads a crashed engine on demand
func (c *sharedChat) Restart(ctx context.Context) (repl.Engine, error) {
	return c.Switch(ctx, c.s.Model)
}

func (c *sharedChat) Switch(ctx context.Context, id string) (repl.Engine, error) {
	var s providerStatus
	if err := c.run.call(ctx, "POST", "/lca/load", id, &s); err != nil {
		return repl.Engine{}, err
	}
	c.s = s
	client := &llm.Client{BaseURL: c.run.url(), APIKey: c.run.Token, Model: s.Model, HTTP: providerHTTP()}
	return repl.Engine{Client: client, Ctx: s.Context, Label: s.Label}, nil
}

func (c *sharedChat) connect(ctx context.Context, a *app) (repl.Engine, error) {
	s, err := c.run.status(ctx)
	if err != nil {
		return repl.Engine{}, err
	}
	if (a.cfg.Engine != "auto" && a.cfg.Engine != s.Engine) || (a.cfg.Ctx > 0 && s.Context > 0 && a.cfg.Ctx != s.Context) {
		return repl.Engine{}, errors.New("the running provider has different engine or context settings; use lca serve stop before changing them")
	}
	id := a.cfg.Model
	if isAuto(id) {
		id = "local"
	}
	return c.Switch(ctx, id)
}
