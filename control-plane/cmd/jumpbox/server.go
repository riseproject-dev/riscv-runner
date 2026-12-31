// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"
)

const (
	forwardPort = 22

	extRole    = "role"
	extPodName = "pod_name"
	extFP      = "fp"
)

var errKeyNotAllowed = errors.New("key not allowed")

// Server is the jumpbox. It holds pod tunnels in memory and splices agent
// channels onto them; every authorization decision comes from KeyLookup.
type Server struct {
	Lookup           KeyLookup
	Log              *slog.Logger
	HandshakeTimeout time.Duration
	SweepEvery       time.Duration

	sshConfig *ssh.ServerConfig
	limiter   *ipLimiter

	mu      sync.Mutex
	tunnels map[string]*ssh.ServerConn
	live    map[*ssh.ServerConn]liveConn
	wsConns map[string]wsCount
}

type liveConn struct {
	fp      string
	binding Binding
}

func NewServer(hostKeys []ssh.Signer, lookup KeyLookup) *Server {
	s := &Server{
		Lookup:           lookup,
		Log:              slog.Default(),
		HandshakeTimeout: 10 * time.Second,
		SweepEvery:       60 * time.Second,
		limiter:          newIPLimiter(rate.Limit(2), 30),
		tunnels:          map[string]*ssh.ServerConn{},
		live:             map[*ssh.ServerConn]liveConn{},
		wsConns:          map[string]wsCount{},
	}
	s.sshConfig = &ssh.ServerConfig{
		MaxAuthTries:              3,
		PublicKeyAuthAlgorithms:   ssh.SupportedAlgorithms().PublicKeyAuths,
		PublicKeyCallback:         s.checkKey,
		VerifiedPublicKeyCallback: s.keyVerified,
	}
	// The first key of each type is the one served: AddHostKey would replace
	// it with a later one. The others only sign key lookups.
	served := map[string]bool{}
	for _, k := range hostKeys {
		if t := k.PublicKey().Type(); !served[t] {
			served[t] = true
			s.sshConfig.AddHostKey(k)
		}
	}
	return s
}

// checkKey runs for unsigned queries too, so it only pre-approves a key.
// Possession is proven by the time keyVerified runs.
func (s *Server) checkKey(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	fp := ssh.FingerprintSHA256(key)
	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	defer cancel()
	keys, err := s.Lookup.Lookup(ctx, []string{fp})
	if err != nil {
		s.Log.Warn("Key lookup failed, denying", "fp", fp, "remote", meta.RemoteAddr().String(), "err", err)
		return nil, errKeyNotAllowed
	}
	b, ok := keys[fp]
	if !ok || !b.valid() {
		s.Log.Debug("Unknown key", "fp", fp, "remote", meta.RemoteAddr().String())
		return nil, errKeyNotAllowed
	}
	return &ssh.Permissions{Extensions: map[string]string{
		extRole:    b.Role,
		extPodName: b.PodName,
		extFP:      fp,
	}}, nil
}

func (s *Server) keyVerified(meta ssh.ConnMetadata, _ ssh.PublicKey, perms *ssh.Permissions, _ string) (*ssh.Permissions, error) {
	s.Log.Info("Authenticated", "fp", perms.Extensions[extFP], "role", perms.Extensions[extRole],
		"pod_name", perms.Extensions[extPodName], "remote", meta.RemoteAddr().String())
	return perms, nil
}

// Serve accepts connections until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	go s.runSweep(ctx)
	for {
		nc, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			s.Log.Warn("Accept failed", "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if !s.limiter.allow(nc.RemoteAddr()) {
			s.Log.Debug("Rate limited", "remote", nc.RemoteAddr().String())
			nc.Close()
			continue
		}
		go s.handleConn(nc, nil)
	}
}

// handleConn serves one SSH connection. A non-nil pin names the only key
// the connection may use.
func (s *Server) handleConn(nc net.Conn, pin *keyPin) {
	// x/crypto/ssh has no handshake timeout of its own.
	nc.SetDeadline(time.Now().Add(s.HandshakeTimeout))
	cfg := s.sshConfig
	if pin != nil {
		pinned := *cfg
		pinned.PublicKeyCallback = func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if ssh.FingerprintSHA256(key) != pin.fp {
				return nil, errKeyNotAllowed
			}
			return s.checkKey(meta, key)
		}
		pinned.VerifiedPublicKeyCallback = func(meta ssh.ConnMetadata, key ssh.PublicKey, perms *ssh.Permissions, algo string) (*ssh.Permissions, error) {
			pin.proven()
			return s.keyVerified(meta, key, perms, algo)
		}
		cfg = &pinned
	}
	sconn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		s.Log.Debug("Handshake failed", "remote", nc.RemoteAddr().String(), "err", err)
		nc.Close()
		return
	}
	nc.SetDeadline(time.Time{})

	// Identity comes only from the verified Permissions, never from a key
	// seen in checkKey (CVE-2024-45337).
	var lc liveConn
	if sconn.Permissions != nil {
		ext := sconn.Permissions.Extensions
		lc = liveConn{fp: ext[extFP], binding: Binding{Role: ext[extRole], PodName: ext[extPodName]}}
	}
	if lc.fp == "" || !lc.binding.valid() {
		sconn.Close()
		return
	}

	s.mu.Lock()
	s.live[sconn] = lc
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.live, sconn)
		s.mu.Unlock()
		sconn.Close()
		s.Log.Info("Disconnected", "fp", lc.fp, "role", lc.binding.Role, "pod_name", lc.binding.PodName,
			"remote", sconn.RemoteAddr().String())
	}()

	switch lc.binding.Role {
	case RolePod:
		s.servePod(sconn, chans, reqs, lc.binding.PodName)
	case RoleAgent:
		s.serveAgent(sconn, chans, reqs, lc.binding.PodName)
	}
}

func (s *Server) servePod(sconn *ssh.ServerConn, chans <-chan ssh.NewChannel, reqs <-chan *ssh.Request, podName string) {
	go func() {
		for nc := range chans {
			nc.Reject(ssh.Prohibited, "pods may not open channels")
		}
	}()
	registered := false
	for req := range reqs {
		ok := false
		if req.Type == "tcpip-forward" && !registered {
			var m struct {
				Addr string
				Port uint32
			}
			if ssh.Unmarshal(req.Payload, &m) == nil && m.Addr == podName && m.Port == forwardPort {
				s.register(podName, sconn)
				registered = true
				ok = true
			}
		}
		if req.WantReply {
			req.Reply(ok, nil)
		}
	}
	if registered {
		s.unregister(podName, sconn)
	}
}

func (s *Server) register(podName string, sconn *ssh.ServerConn) {
	s.mu.Lock()
	old := s.tunnels[podName]
	s.tunnels[podName] = sconn
	s.mu.Unlock()
	if old != nil && old != sconn {
		old.Close()
	}
	s.Log.Info("Tunnel registered", "pod_name", podName, "remote", sconn.RemoteAddr().String(), "replaced", old != nil)
}

func (s *Server) unregister(podName string, sconn *ssh.ServerConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tunnels[podName] == sconn {
		delete(s.tunnels, podName)
	}
}

func (s *Server) tunnel(podName string) *ssh.ServerConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tunnels[podName]
}

func (s *Server) serveAgent(sconn *ssh.ServerConn, chans <-chan ssh.NewChannel, reqs <-chan *ssh.Request, podName string) {
	// Failure replies keep OpenSSH ServerAliveInterval working.
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		go s.forward(sconn, nc, podName)
	}
}

func (s *Server) forward(agent *ssh.ServerConn, nc ssh.NewChannel, podName string) {
	if nc.ChannelType() != "direct-tcpip" {
		nc.Reject(ssh.UnknownChannelType, "only direct-tcpip is allowed")
		return
	}
	var d struct {
		DestHost string
		DestPort uint32
		SrcHost  string
		SrcPort  uint32
	}
	if err := ssh.Unmarshal(nc.ExtraData(), &d); err != nil {
		nc.Reject(ssh.Prohibited, "malformed direct-tcpip request")
		return
	}
	if d.DestHost != podName || d.DestPort != forwardPort {
		nc.Reject(ssh.Prohibited, "destination not authorized for this key")
		return
	}
	pod := s.tunnel(podName)
	if pod == nil {
		nc.Reject(ssh.ConnectionFailed, "machine not connected, retry")
		return
	}
	origIP, origPort := originator(agent.RemoteAddr())
	pch, preqs, err := pod.OpenChannel("forwarded-tcpip", ssh.Marshal(struct {
		Addr     string
		Port     uint32
		OrigAddr string
		OrigPort uint32
	}{podName, forwardPort, origIP, origPort}))
	if err != nil {
		nc.Reject(ssh.ConnectionFailed, "machine not connected, retry")
		return
	}
	go ssh.DiscardRequests(preqs)
	ach, areqs, err := nc.Accept()
	if err != nil {
		pch.Close()
		return
	}
	go ssh.DiscardRequests(areqs)
	splice(ach, pch)
}

// originator returns an IP literal and a non-zero port, as the Go SSH
// client rejects forwarded-tcpip channels otherwise.
func originator(addr net.Addr) (string, uint32) {
	if ta, ok := addr.(*net.TCPAddr); ok && ta.Port > 0 {
		return ta.IP.String(), uint32(ta.Port)
	}
	return "0.0.0.0", 1
}

func splice(a, b ssh.Channel) {
	var wg sync.WaitGroup
	cp := func(dst, src ssh.Channel) {
		defer wg.Done()
		if _, err := io.Copy(dst, src); err != nil {
			// The writer's peer is gone: unblock the opposite copy too.
			dst.Close()
			src.Close()
			return
		}
		dst.CloseWrite()
	}
	wg.Add(2)
	go cp(a, b)
	go cp(b, a)
	wg.Wait()
	a.Close()
	b.Close()
}

func (s *Server) runSweep(ctx context.Context) {
	t := time.NewTicker(s.SweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sweep(ctx)
			s.limiter.prune(10 * time.Minute)
		}
	}
}

// Sweep closes every connection whose key the MCP service no longer returns. On a
// lookup error it closes nothing: pod deletion is the primary teardown.
func (s *Server) Sweep(ctx context.Context) {
	s.mu.Lock()
	snapshot := make(map[*ssh.ServerConn]liveConn, len(s.live))
	for c, lc := range s.live {
		snapshot[c] = lc
	}
	s.mu.Unlock()
	if len(snapshot) == 0 {
		return
	}

	seen := map[string]bool{}
	var fps []string
	for _, lc := range snapshot {
		if !seen[lc.fp] {
			seen[lc.fp] = true
			fps = append(fps, lc.fp)
		}
	}
	allowed := map[string]Binding{}
	for start := 0; start < len(fps); start += maxLookupBatch {
		batch := fps[start:min(start+maxLookupBatch, len(fps))]
		lctx, cancel := context.WithTimeout(ctx, lookupTimeout)
		keys, err := s.Lookup.Lookup(lctx, batch)
		cancel()
		if err != nil {
			s.Log.Warn("Revocation sweep lookup failed, closing nothing", "err", err)
			return
		}
		for fp, b := range keys {
			allowed[fp] = b
		}
	}

	for c, lc := range snapshot {
		if b, ok := allowed[lc.fp]; !ok || b != lc.binding {
			s.Log.Info("Revoked", "fp", lc.fp, "role", lc.binding.Role, "pod_name", lc.binding.PodName,
				"remote", c.RemoteAddr().String())
			c.Close()
		}
	}
}
