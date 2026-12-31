// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/coder/websocket"
)

const (
	// maxWSConnsPerKey bounds what one agent key can hold open.
	maxWSConnsPerKey = 16
	// maxWSPendingPerKey bounds connections that have not proven the key yet,
	// so someone who only knows a fingerprint cannot take every slot.
	maxWSPendingPerKey = 3
	// maxWSListenerConns bounds the whole listener, upgraded or not.
	maxWSListenerConns = 1024
)

var fingerprintRe = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

// HandleWS carries an agent's SSH connection over a WebSocket, for networks
// that only let HTTPS out. The bearer fingerprint is not a secret: it only
// keeps strangers away from the SSH handshake, which still authenticates.
func (s *Server) HandleWS(w http.ResponseWriter, r *http.Request) {
	remote := remoteAddr(r)
	if !s.limiter.allow(remote) {
		s.Log.Debug("Rate limited", "remote", remote.String())
		http.Error(w, "too many connections", http.StatusTooManyRequests)
		return
	}
	fp, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !fingerprintRe.MatchString(fp) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	keys, err := s.Lookup.Lookup(ctx, []string{fp})
	cancel()
	if err != nil {
		s.Log.Warn("Key lookup failed, denying", "fp", fp, "remote", remote.String(), "err", err)
		http.Error(w, "key lookup failed, retry", http.StatusServiceUnavailable)
		return
	}
	if b := keys[fp]; !b.valid() || b.Role != RoleAgent {
		s.Log.Debug("Unknown key", "fp", fp, "remote", remote.String())
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !s.acquireWS(fp) {
		http.Error(w, "too many connections for this key", http.StatusTooManyRequests)
		return
	}
	var proven atomic.Bool
	defer func() { s.releaseWS(fp, proven.Load()) }()

	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.Log.Debug("WebSocket upgrade failed", "remote", remote.String(), "err", err)
		return
	}
	// The request context ends with the handler, the connection must not.
	nc := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	s.handleConn(&wsConn{Conn: nc, remote: remote}, &keyPin{fp: fp, proven: func() {
		if proven.CompareAndSwap(false, true) {
			s.provenWS(fp)
		}
	}})
}

// keyPin restricts a connection to the key its transport admitted.
type keyPin struct {
	fp     string
	proven func()
}

type wsCount struct{ total, pending int }

func (s *Server) acquireWS(fp string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.wsConns[fp]
	if c.total >= maxWSConnsPerKey || c.pending >= maxWSPendingPerKey {
		return false
	}
	s.wsConns[fp] = wsCount{c.total + 1, c.pending + 1}
	return true
}

func (s *Server) provenWS(fp string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.wsConns[fp]
	s.wsConns[fp] = wsCount{c.total, c.pending - 1}
}

func (s *Server) releaseWS(fp string, proven bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.wsConns[fp]
	c.total--
	if !proven {
		c.pending--
	}
	if c.total <= 0 {
		delete(s.wsConns, fp)
		return
	}
	s.wsConns[fp] = c
}

// limitedListener sheds connections before any HTTP is read, where the
// handler's own checks cannot: a client that never finishes its request
// would otherwise hold a connection for free.
type limitedListener struct {
	net.Listener
	limiter *ipLimiter
	slots   chan struct{}
}

func newLimitedListener(ln net.Listener, limiter *ipLimiter, maxConns int) *limitedListener {
	return &limitedListener{Listener: ln, limiter: limiter, slots: make(chan struct{}, maxConns)}
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if !l.limiter.allow(c.RemoteAddr()) {
			c.Close()
			continue
		}
		select {
		case l.slots <- struct{}{}:
			return &slotConn{Conn: c, release: sync.OnceFunc(func() { <-l.slots })}, nil
		default:
			c.Close()
		}
	}
}

type slotConn struct {
	net.Conn
	release func()
}

func (c *slotConn) Close() error {
	c.release()
	return c.Conn.Close()
}

// wsConn reports the HTTP peer, which websocket.NetConn does not know.
type wsConn struct {
	net.Conn
	remote net.Addr
}

func (c *wsConn) RemoteAddr() net.Addr { return c.remote }

func remoteAddr(r *http.Request) net.Addr {
	if ta, err := net.ResolveTCPAddr("tcp", r.RemoteAddr); err == nil {
		return ta
	}
	return &net.TCPAddr{}
}
