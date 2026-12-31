// SPDX-License-Identifier: MIT

// Command dashboard serves the public, read-only pages about both workloads.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// App carries dashboard runtime dependencies.
type App struct {
	Config internal.Config
	DB     internal.DashboardDB
	K8s    internal.DashboardKube
	Now    func() time.Time
}

func main() {
	cfg, err := internal.LoadDashboardConfig(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "init: "+err.Error())
		os.Exit(2)
	}
	internal.InitSlog(cfg.LogLevel, os.Stderr)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := internal.OpenDashboardDB(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "init db: "+err.Error())
		os.Exit(2)
	}
	defer db.Close()

	k, err := internal.NewK8sClient(cfg.K8sKubeYAML)
	if err != nil {
		fmt.Fprintln(os.Stderr, "init k8s: "+err.Error())
		os.Exit(2)
	}

	app := &App{Config: cfg, DB: db, K8s: k, Now: time.Now}
	srv := &http.Server{
		Addr:              fmt.Sprintf("0.0.0.0:%d", internal.HTTPPort),
		Handler:           app.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	slog.Info("Starting server", "addr", srv.Addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server error", "err", err)
		os.Exit(1)
	}
}
