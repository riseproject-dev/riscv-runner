// SPDX-License-Identifier: MIT

// Command jumpbox is the SSH jumpbox of the MCP workload. Pods register a
// reverse tunnel, agents open direct-tcpip channels to their own pod, and
// the jumpbox splices the two. Key decisions come from the mcp service; the
// jumpbox keeps no state beyond live connections. One process serves every
// configured stage, each on its own listener.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
	"golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"
)

func main() {
	cfg, err := LoadConfig(os.Getenv, os.ReadFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "init: "+err.Error())
		os.Exit(2)
	}
	internal.InitSlog(cfg.LogLevel, os.Stderr)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	var fps []string
	for _, k := range cfg.HostKeys {
		fps = append(fps, ssh.FingerprintSHA256(k.PublicKey()))
	}

	listeners := make([]net.Listener, len(cfg.Stages))
	for i, st := range cfg.Stages {
		if listeners[i], err = net.Listen("tcp", st.ListenAddr); err != nil {
			fmt.Fprintf(os.Stderr, "listen %s: %v\n", st.Name, err)
			os.Exit(2)
		}
	}

	var wsListener net.Listener
	if cfg.WSListenAddr != "" {
		if wsListener, err = net.Listen("tcp", cfg.WSListenAddr); err != nil {
			fmt.Fprintf(os.Stderr, "listen websocket: %v\n", err)
			os.Exit(2)
		}
	}

	mux := http.NewServeMux()
	errs := make(chan error, len(cfg.Stages)+1)
	for i, st := range cfg.Stages {
		srv := NewServer(cfg.HostKeys, NewMCPClient(st.MCPURL, st.Name, cfg.HostKeys))
		srv.Log = slog.With("stage", st.Name)
		srv.Log.Info("Starting jumpbox", "addr", listeners[i].Addr().String(), "mcp_url", st.MCPURL, "host_keys", fps)
		mux.HandleFunc("GET /ssh/"+st.Name, srv.HandleWS)
		go func() {
			if err := srv.Serve(ctx, listeners[i]); err != nil {
				errs <- fmt.Errorf("%s: %w", st.Name, err)
				return
			}
			errs <- nil
		}()
	}

	if wsListener != nil {
		slog.Info("Starting WebSocket listener", "addr", wsListener.Addr().String())
		hs := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 8 << 10}
		// One request per connection, so the accept limit covers every request.
		hs.SetKeepAlivesEnabled(false)
		limiter := newIPLimiter(rate.Limit(2), 30)
		go func() {
			t := time.NewTicker(time.Minute)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					hs.Close()
					return
				case <-t.C:
					limiter.prune(10 * time.Minute)
				}
			}
		}()
		go func() {
			ln := newLimitedListener(wsListener, limiter, maxWSListenerConns)
			if err := hs.Serve(ln); err != nil && ctx.Err() == nil {
				errs <- fmt.Errorf("websocket: %w", err)
			}
		}()
	}

	// One stage failing takes the process down so systemd restarts it whole.
	for range cfg.Stages {
		if err := <-errs; err != nil {
			slog.Error("server error", "err", err)
			os.Exit(1)
		}
	}
}
