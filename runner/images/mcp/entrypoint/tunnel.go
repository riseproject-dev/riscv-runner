// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// forwardPort is the port in the jumpbox registration, whatever sshd listens on.
const forwardPort = "22"

var errKeepaliveTimeout = errors.New("jumpbox stopped answering keepalives")

type readier interface {
	Ready(ctx context.Context) error
}

// Tunnel keeps the reverse tunnel to the jumpbox up and splices every
// forwarded connection to the local sshd.
type Tunnel struct {
	Cfg      Config
	Secrets  *Secrets
	API      readier
	Counters *Counters
}

// Run reconnects until ctx is done or the allocation service returns a fatal status.
func (t *Tunnel) Run(ctx context.Context) error {
	b := t.Cfg.Reconnect
	for {
		registered, err := t.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if isFatal(err) {
			return err
		}
		if registered {
			b.Reset()
		}
		d := b.Next()
		slog.Warn("Tunnel down, reconnecting", "err", err, "in", d.Round(time.Millisecond))
		if !sleep(ctx, d) {
			return nil
		}
	}
}

func (t *Tunnel) clientConfig() *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User:              "pod",
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(t.Secrets.PodSigner)},
		HostKeyCallback:   pinnedHostKeys(t.Secrets.JBHostKeys),
		HostKeyAlgorithms: ssh.SupportedAlgorithms().HostKeys,
		Timeout:           t.Cfg.HandshakeTimeout,
	}
}

func pinnedHostKeys(keys []ssh.PublicKey) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		for _, k := range keys {
			if bytes.Equal(k.Marshal(), key.Marshal()) {
				return nil
			}
		}
		return fmt.Errorf("jumpbox host key %s is not in jb_host_keys", ssh.FingerprintSHA256(key))
	}
}

// session runs one connection. registered reports whether the jumpbox
// accepted the forward, which resets the reconnect backoff.
func (t *Tunnel) session(ctx context.Context) (registered bool, err error) {
	d := net.Dialer{Timeout: t.Cfg.HandshakeTimeout}
	nc, err := d.DialContext(ctx, "tcp", t.Cfg.JBAddr)
	if err != nil {
		return false, err
	}
	// x/crypto/ssh has no handshake timeout of its own.
	nc.SetDeadline(time.Now().Add(t.Cfg.HandshakeTimeout))
	cc, chans, reqs, err := ssh.NewClientConn(nc, t.Cfg.JBAddr, t.clientConfig())
	if err != nil {
		nc.Close()
		return false, err
	}
	nc.SetDeadline(time.Time{})
	client := ssh.NewClient(cc, chans, reqs)
	defer client.Close()

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-sctx.Done()
		client.Close()
	}()

	ln, err := client.Listen("tcp", net.JoinHostPort(t.Cfg.PodName, forwardPort))
	if err != nil {
		return false, fmt.Errorf("register tunnel: %w", err)
	}
	slog.Info("Tunnel registered", "jumpbox", t.Cfg.JBAddr, "pod_name", t.Cfg.PodName)

	errc := make(chan error, 3)
	go func() { errc <- t.markReady(sctx) }()
	go func() { errc <- keepalive(sctx, client, t.Cfg.KeepaliveInterval, t.Cfg.KeepaliveMisses) }()
	go func() { errc <- t.accept(ln) }()
	for {
		select {
		case <-ctx.Done():
			return true, nil
		case err := <-errc:
			if err != nil {
				return true, err
			}
		}
	}
}

// markReady calls ready until it succeeds, retrying failures without
// touching the tunnel. It returns nil on success or when ctx is done.
func (t *Tunnel) markReady(ctx context.Context) error {
	b := t.Cfg.Reconnect
	for {
		err := t.API.Ready(ctx)
		if err == nil {
			slog.Info("Machine marked ready")
			return nil
		}
		if isFatal(err) {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		d := b.Next()
		slog.Warn("Ready call failed, retrying", "err", err, "in", d.Round(time.Millisecond))
		if !sleep(ctx, d) {
			return nil
		}
	}
}

// keepalive fails after misses intervals in a row without a reply. Any
// reply counts, as the jumpbox answers keepalives with a failure.
func keepalive(ctx context.Context, conn ssh.Conn, interval time.Duration, misses int) error {
	replies := make(chan error, 1)
	inflight, missed := false, 0
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-replies:
			inflight = false
			if err != nil {
				return fmt.Errorf("keepalive: %w", err)
			}
			missed = 0
		case <-t.C:
			if inflight {
				if missed++; missed >= misses {
					return errKeepaliveTimeout
				}
				continue
			}
			inflight = true
			go func() {
				_, _, err := conn.SendRequest("keepalive@openssh.com", true, nil)
				replies <- err
			}()
		}
	}
}

func (t *Tunnel) accept(ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			return fmt.Errorf("accept: %w", err)
		}
		go t.serve(c)
	}
}

func (t *Tunnel) serve(c net.Conn) {
	defer c.Close()
	local, err := net.DialTimeout("tcp", t.Cfg.SSHDAddr, 5*time.Second)
	if err != nil {
		slog.Error("Connect to sshd failed", "err", err)
		return
	}
	defer local.Close()
	slog.Info("Agent connected", "from", c.RemoteAddr().String())
	splice(c, local, t.Counters)
	slog.Info("Agent disconnected", "from", c.RemoteAddr().String())
}

type closeWriter interface {
	CloseWrite() error
}

// splice copies both ways between the tunnelled channel and sshd, counting
// bytes as they move so long transfers keep pulsing.
func splice(remote, local net.Conn, c *Counters) {
	var wg sync.WaitGroup
	cp := func(dst, src net.Conn, n *atomic.Int64) {
		defer wg.Done()
		if _, err := io.Copy(&countingWriter{dst, n}, src); err != nil {
			// One side is gone: unblock the opposite copy too.
			remote.Close()
			local.Close()
			return
		}
		if cw, ok := dst.(closeWriter); ok {
			cw.CloseWrite()
		}
	}
	wg.Add(2)
	go cp(local, remote, &c.In)
	go cp(remote, local, &c.Out)
	wg.Wait()
}

type countingWriter struct {
	w io.Writer
	n *atomic.Int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n.Add(int64(n))
	return n, err
}
