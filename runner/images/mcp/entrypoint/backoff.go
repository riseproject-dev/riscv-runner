// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"math/rand/v2"
	"time"
)

// Backoff doubles from Min to Max, each delay scaled by a random factor in
// [1-Jitter, 1+Jitter]. The zero value of the unexported state starts at Min.
type Backoff struct {
	Min    time.Duration
	Max    time.Duration
	Jitter float64

	cur  time.Duration
	rand func() float64
}

func (b *Backoff) Next() time.Duration {
	if b.cur == 0 {
		b.cur = b.Min
	} else {
		b.cur = min(b.cur*2, b.Max)
	}
	r := rand.Float64
	if b.rand != nil {
		r = b.rand
	}
	return time.Duration(float64(b.cur) * (1 + b.Jitter*(2*r()-1)))
}

func (b *Backoff) Reset() {
	b.cur = 0
}

// sleep waits d or until ctx is done, reporting whether the full wait elapsed.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
