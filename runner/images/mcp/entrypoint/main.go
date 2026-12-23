// SPDX-License-Identifier: MIT

// rise-riscv-runner-entrypoint runs in an MCP runner pod: it starts Docker
// and a loopback sshd, then offers sshd to the jumpbox over a reverse
// tunnel and reports readiness and activity to the allocation service.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	cfg, err := loadConfig()
	if err != nil {
		slog.Error("Invalid configuration", "err", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	err = run(ctx, cfg)
	if ctx.Err() != nil {
		slog.Info("Terminated by signal")
		err = nil
	}
	if err != nil {
		slog.Error("Exiting", "err", err)
	} else {
		slog.Info("Exiting")
	}
	stop()
	os.Exit(exitCode(err))
}

// run returns once the machine is over, a supervised process dies, or ctx is
// done; children are stopped on the way out.
func run(ctx context.Context, cfg Config) error {
	secrets, err := installSecrets(ctx, cfg)
	if err != nil {
		return err
	}

	dockerd, err := startChild("start-dockerd.sh", cfg.DockerdCmd)
	if err != nil {
		return err
	}
	defer dockerd.stop(7 * time.Second)
	if err := waitDocker(ctx, cfg, dockerd); err != nil {
		return err
	}

	conf, err := sshdConfig(cfg, secrets, sessionEnv(os.Environ()))
	if err != nil {
		return err
	}
	confPath := filepath.Join(cfg.StateDir, "sshd_config")
	if err := os.WriteFile(confPath, []byte(conf), 0o600); err != nil {
		return err
	}
	sshd, err := startChild("sshd", []string{cfg.SSHDPath, "-D", "-e", "-f", confPath})
	if err != nil {
		return err
	}
	defer sshd.stop(2 * time.Second)
	if err := waitListening(ctx, cfg.SSHDAddr, sshd, 30*time.Second); err != nil {
		return err
	}

	api := newAPI(cfg, secrets.PodToken)
	counters := &Counters{}
	tunnel := &Tunnel{Cfg: cfg, Secrets: secrets, API: api, Counters: counters}

	rctx, cancel := context.WithCancel(ctx)
	tunnelDone := make(chan error, 1)
	pulseDone := make(chan error, 1)
	go func() { tunnelDone <- tunnel.Run(rctx) }()
	go func() { pulseDone <- runPulse(rctx, cfg.PulseInterval, counters, api) }()
	// Close the tunnel before the deferred sshd and dockerd stops run.
	defer func() {
		cancel()
		<-tunnelDone
	}()

	select {
	case <-ctx.Done():
		return nil
	case <-dockerd.done:
		return dockerd.exited()
	case <-sshd.done:
		return sshd.exited()
	case err := <-tunnelDone:
		tunnelDone <- err
		return orStopped(err, "tunnel")
	case err := <-pulseDone:
		return orStopped(err, "pulse loop")
	}
}

// orStopped turns a nil from a loop that should only end on ctx into an error.
func orStopped(err error, what string) error {
	if err == nil {
		return errors.New(what + " stopped unexpectedly")
	}
	return err
}
