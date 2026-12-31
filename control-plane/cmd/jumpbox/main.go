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
	"os"
	"os/signal"
	"syscall"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
	"golang.org/x/crypto/ssh"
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

	errs := make(chan error, len(cfg.Stages))
	for i, st := range cfg.Stages {
		srv := NewServer(cfg.HostKeys, NewMCPClient(st.MCPURL, st.Name, cfg.HostKeys))
		srv.Log = slog.With("stage", st.Name)
		srv.Log.Info("Starting jumpbox", "addr", listeners[i].Addr().String(), "mcp_url", st.MCPURL, "host_keys", fps)
		go func() {
			if err := srv.Serve(ctx, listeners[i]); err != nil {
				errs <- fmt.Errorf("%s: %w", st.Name, err)
				return
			}
			errs <- nil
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
