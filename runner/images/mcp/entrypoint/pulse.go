// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// Counters accumulate tunnelled bytes: In flows from the agent to sshd, Out
// from sshd to the agent.
type Counters struct {
	In, Out atomic.Int64
}

// pulseGate turns running totals into per-pulse deltas.
type pulseGate struct {
	c               *Counters
	lastIn, lastOut int64
}

// take returns the bytes moved since the previous take, and false if none
// moved: an idle tunnel must not renew the lease.
func (g *pulseGate) take() (in, out int64, ok bool) {
	curIn, curOut := g.c.In.Load(), g.c.Out.Load()
	in, out = curIn-g.lastIn, curOut-g.lastOut
	g.lastIn, g.lastOut = curIn, curOut
	return in, out, in != 0 || out != 0
}

type pulser interface {
	Pulse(ctx context.Context, bytesIn, bytesOut int64) error
}

// runPulse returns only a fatal allocation service error, or nil once ctx is done. Other
// failures drop that pulse; the next one carries on.
func runPulse(ctx context.Context, interval time.Duration, c *Counters, api pulser) error {
	gate := &pulseGate{c: c}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		in, out, ok := gate.take()
		if !ok {
			continue
		}
		err := api.Pulse(ctx, in, out)
		switch {
		case err == nil:
			slog.Debug("Pulse sent", "bytes_in", in, "bytes_out", out)
		case isFatal(err):
			return err
		case ctx.Err() != nil:
			return nil
		default:
			slog.Warn("Pulse dropped", "err", err)
		}
	}
}
