// SPDX-License-Identifier: MIT

// Command mcp is the allocation service of the MCP workload: a remote MCP
// server that hands RISC-V pods to AI agents, plus the key lookup API for
// the jumpbox and the readiness API for the pods.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// App carries the allocation service dependencies.
type App struct {
	Config Config
	DB     internal.MCPDB
	Kube   internal.KubeClient
	Login  IdentityProvider
	// Workflows identifies CI runs, which cannot sign in with a browser.
	Workflows WorkflowProvider
	Now       func() time.Time

	ReadyWait     time.Duration
	ReadyPoll     time.Duration
	ProgressEvery time.Duration

	capacityMu sync.Mutex

	counters counters
	// Reaper goroutine only.
	lastFleetStatus time.Time
	reaperFailures  int
}

func NewApp(cfg Config, db internal.MCPDB, kube internal.KubeClient, login IdentityProvider) *App {
	return &App{
		Config:        cfg,
		DB:            db,
		Kube:          kube,
		Login:         login,
		Now:           func() time.Time { return time.Now().UTC() },
		ReadyWait:     90 * time.Second,
		ReadyPoll:     time.Second,
		ProgressEvery: 10 * time.Second,
	}
}

func main() {
	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "init: "+err.Error())
		os.Exit(2)
	}
	internal.InitSlog(cfg.LogLevel, os.Stderr)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db, err := internal.OpenMCPDB(ctx, cfg.Config)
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

	app := NewApp(cfg, db, k, NewGitHubLogin(cfg.GitHubClientID, cfg.GitHubClientSecret))
	app.Workflows = NewGitHubActions(cfg.GitHubClientID, cfg.GitHubPrivateKey)
	// No WriteTimeout: allocate holds its response for up to 90 s.
	srv := &http.Server{
		Addr:              fmt.Sprintf("0.0.0.0:%d", internal.HTTPPort),
		Handler:           app.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelError),
	}

	go func() {
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
		sig := <-sigs
		slog.Info("Shutting down", "signal", sig.String())
		cancel()
		shutdownCtx, sCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer sCancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	go app.runReaper(ctx)

	var configs []string
	for _, c := range cfg.MachineConfigs() {
		configs = append(configs, c.Name)
	}
	slog.Info("Starting server", "addr", srv.Addr, "stage", cfg.Stage(), "public_url", cfg.PublicURL,
		"key_type", cfg.KeyType, "jb_addr", cfg.JBAddr(),
		"jb_host_keys", len(cfg.JBHostKeys),
		"image", cfg.RunnerImage, "schema", internal.MCPSchema(cfg.PostgresSchema),
		"namespace", k.Namespace, "configs", configs, "log_level", cfg.LogLevel)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("server error", "err", err)
		os.Exit(1)
	}
	slog.Info("Server stopped")
}
