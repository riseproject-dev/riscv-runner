// SPDX-License-Identifier: MIT

// wsbridge carries agents' SSH connections to the jumpbox over a WebSocket,
// for networks that only let HTTPS out. It runs next to the jumpbox and
// forwards each WebSocket, byte for byte, to a stage's SSH port on localhost.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

const (
	maxConns       = 1024
	maxConnsPerIP  = 32
	dialTimeout    = 5 * time.Second
	maxMessageSize = 1 << 20
	certCacheDir   = "/var/cache/wsbridge"
)

var stageTargets = map[string]string{
	"prod":    net.JoinHostPort("127.0.0.1", strconv.Itoa(internal.MCPJumpboxProdPort)),
	"staging": net.JoinHostPort("127.0.0.1", strconv.Itoa(internal.MCPJumpboxStagingPort)),
}

// bridge authenticates nobody: the jumpbox's SSH handshake does. The caps
// only bound what strangers can hold open.
type bridge struct {
	mu    sync.Mutex
	total int
	perIP map[string]int
}

func newHandler(targets map[string]string) http.Handler {
	b := &bridge{perIP: map[string]int{}}
	mux := http.NewServeMux()
	for stage, target := range targets {
		mux.HandleFunc("GET /ssh/"+stage, func(w http.ResponseWriter, r *http.Request) { b.serve(w, r, target) })
	}
	return mux
}

func (b *bridge) acquire(ip string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.total >= maxConns || b.perIP[ip] >= maxConnsPerIP {
		return false
	}
	b.total++
	b.perIP[ip]++
	return true
}

func (b *bridge) release(ip string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total--
	if b.perIP[ip]--; b.perIP[ip] == 0 {
		delete(b.perIP, ip)
	}
}

func (b *bridge) serve(w http.ResponseWriter, r *http.Request, target string) {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	if !b.acquire(ip) {
		http.Error(w, "too many connections", http.StatusTooManyRequests)
		return
	}
	defer b.release(ip)

	up, err := net.DialTimeout("tcp", target, dialTimeout)
	if err != nil {
		slog.Error("Dial jumpbox", "target", target, "err", err)
		http.Error(w, "jumpbox unreachable", http.StatusBadGateway)
		return
	}
	defer up.Close()

	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	c.SetReadLimit(maxMessageSize)
	down := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	defer down.Close()
	slog.Info("Bridging", "remote", r.RemoteAddr, "target", target)

	done := make(chan struct{}, 2)
	go func() { io.Copy(up, down); done <- struct{}{} }()
	go func() { io.Copy(down, up); done <- struct{}{} }()
	<-done
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	certs := &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		HostPolicy: autocert.HostWhitelist(internal.MCPJumpboxHost),
		Cache:      autocert.DirCache(certCacheDir),
	}
	// The certificate is proven over TLS-ALPN-01, so port 443 is the only one needed.
	// A WebSocket upgrade needs HTTP/1.1, so HTTP/2 is not offered.
	tlsCfg := certs.TLSConfig()
	tlsCfg.NextProtos = []string{"http/1.1", acme.ALPNProto}
	ln, err := tls.Listen("tcp", ":443", tlsCfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen: %v\n", err)
		os.Exit(2)
	}
	srv := &http.Server{Handler: newHandler(stageTargets), ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 8 << 10}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	slog.Info("Starting WebSocket bridge", "addr", ln.Addr().String(), "host", internal.MCPJumpboxHost)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		os.Exit(1)
	}
}
