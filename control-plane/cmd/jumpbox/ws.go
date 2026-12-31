// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"net"
	"net/http"
	"regexp"
	"strings"

	"github.com/coder/websocket"
)

// maxWSConnsPerKey bounds what one known fingerprint can hold open.
const maxWSConnsPerKey = 16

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
	defer s.releaseWS(fp)

	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		s.Log.Debug("WebSocket upgrade failed", "remote", remote.String(), "err", err)
		return
	}
	// The request context ends with the handler, the connection must not.
	nc := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	s.handleConn(&wsConn{Conn: nc, remote: remote}, fp)
}

func (s *Server) acquireWS(fp string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wsConns[fp] >= maxWSConnsPerKey {
		return false
	}
	s.wsConns[fp]++
	return true
}

func (s *Server) releaseWS(fp string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wsConns[fp]--; s.wsConns[fp] <= 0 {
		delete(s.wsConns, fp)
	}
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
