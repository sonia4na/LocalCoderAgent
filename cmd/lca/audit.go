package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/netguard"
)

func auditOffline(a *app) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	m, err := installedModel(a, nil)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "\nOffline audit: loading %s without downloads...\n", m.Label())
	h, err := localHost(ctx, a)
	if err != nil {
		return err
	}
	defer h.stop()
	eng, err := h.start(ctx, m, h.fitCtx(m, a.cfg.Ctx), nil, func(s string) { fmt.Fprintln(a.out, s) })
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	check := func() error {
		if err := h.srv.Healthy(ctx); err != nil {
			return err
		}
		return netguard.CheckLocalTCP(ctx, h.srv.PID())
	}
	if err := check(); err != nil {
		return err
	}
	resp, err := eng.Client.Chat(ctx, llm.Request{
		Messages: []llm.Message{{Role: "user", Content: "Reply with OK."}},
		Template: map[string]any{"enable_thinking": false}, MaxTokens: 16,
		Sampling: llm.Sampling{TopK: 1, TopP: 1},
	}, llm.Handler{})
	if err != nil {
		return err
	}
	if resp.Message.Content == "" && resp.Message.Reasoning == "" {
		return errors.New("offline inference returned no tokens")
	}
	for i := 0; i < 3; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(750 * time.Millisecond):
		}
		if err := check(); err != nil {
			return err
		}
	}
	fmt.Fprintln(a.out, "Offline inference passed. Only loopback TCP sockets observed for lca and its engine (4 samples, not continuous monitoring).")
	return nil
}
