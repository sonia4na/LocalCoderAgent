package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"

	"github.com/sonia4na/LocalCoderAgent/internal/bench"
)

func cmdEval(args []string) error {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New("usage: lca eval [model] [--effort off|low|high|xhigh]")
	}
	a, err := newApp(c, fs, true)
	if err != nil {
		return err
	}
	defer a.close()
	m, err := installedModel(a, pos)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	h, err := localHost(ctx, a)
	if err != nil {
		return err
	}
	defer h.stop()
	fmt.Fprintf(a.out, "Testing %s on %s, effort %s. Temporary projects only; no shell commands.\n", m.Label(), h.device, a.cfg.Effort)
	eng, err := h.start(ctx, m, h.fitCtx(m, a.cfg.Ctx), nil, func(s string) { fmt.Fprintln(a.out, s) })
	if err != nil {
		return err
	}
	return bench.Eval(ctx, a.out, eng.Client, eng.Ctx, a.cfg.Effort)
}
