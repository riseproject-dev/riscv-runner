// SPDX-License-Identifier: MIT

package main

import (
	"net"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// ipLimiter rate-limits new connections per source. IPv6 sources are keyed
// by /64, since a single host usually controls a whole /64.
type ipLimiter struct {
	limit rate.Limit
	burst int
	now   func() time.Time

	mu      sync.Mutex
	sources map[string]*ipSource
}

type ipSource struct {
	lim  *rate.Limiter
	seen time.Time
}

func newIPLimiter(limit rate.Limit, burst int) *ipLimiter {
	return &ipLimiter{limit: limit, burst: burst, now: time.Now, sources: map[string]*ipSource{}}
}

func sourceKey(addr net.Addr) string {
	ta, ok := addr.(*net.TCPAddr)
	if !ok {
		return addr.String()
	}
	if v4 := ta.IP.To4(); v4 != nil {
		return v4.String()
	}
	return ta.IP.Mask(net.CIDRMask(64, 128)).String()
}

func (l *ipLimiter) allow(addr net.Addr) bool {
	key := sourceKey(addr)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	src := l.sources[key]
	if src == nil {
		src = &ipSource{lim: rate.NewLimiter(l.limit, l.burst)}
		l.sources[key] = src
	}
	src.seen = now
	return src.lim.AllowN(now, 1)
}

func (l *ipLimiter) prune(idle time.Duration) {
	cutoff := l.now().Add(-idle)
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, src := range l.sources {
		if src.seen.Before(cutoff) {
			delete(l.sources, k)
		}
	}
}
