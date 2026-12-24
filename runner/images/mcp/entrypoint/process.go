// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// child is a supervised process: done closes when it exits, after which err
// holds its exit status.
type child struct {
	name string
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func startChild(name string, argv []string) (*child, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	c := &child{name: name, cmd: cmd, done: make(chan struct{})}
	go func() {
		c.err = cmd.Wait()
		close(c.done)
	}()
	slog.Info("Started", "process", name, "pid", cmd.Process.Pid)
	return c, nil
}

func (c *child) exited() error {
	return fmt.Errorf("%s exited: %v", c.name, c.err)
}

// stop sends SIGTERM and escalates to SIGKILL after grace.
func (c *child) stop(grace time.Duration) {
	select {
	case <-c.done:
		return
	default:
	}
	c.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-c.done:
	case <-time.After(grace):
		slog.Warn("Did not stop in time, killing", "process", c.name)
		c.cmd.Process.Kill()
		<-c.done
	}
}

// waitDocker polls DockerCheckCmd until it succeeds, the budget runs out or
// dockerd's supervisor exits.
func waitDocker(ctx context.Context, cfg Config, dockerd *child) error {
	ctx, cancel := context.WithTimeout(ctx, cfg.DockerWait)
	defer cancel()
	for {
		check := exec.CommandContext(ctx, cfg.DockerCheckCmd[0], cfg.DockerCheckCmd[1:]...)
		if check.Run() == nil {
			slog.Info("Docker is ready")
			return nil
		}
		select {
		case <-dockerd.done:
			return dockerd.exited()
		case <-ctx.Done():
			return fmt.Errorf("%s did not succeed within %s", strings.Join(cfg.DockerCheckCmd, " "), cfg.DockerWait)
		case <-time.After(time.Second):
		}
	}
}

// waitListening dials addr until it accepts or proc exits.
func waitListening(ctx context.Context, addr string, proc *child, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		var d net.Dialer
		if c, err := d.DialContext(ctx, "tcp", addr); err == nil {
			c.Close()
			return nil
		}
		select {
		case <-proc.done:
			return proc.exited()
		case <-ctx.Done():
			return fmt.Errorf("%s did not accept on %s within %s", proc.name, addr, timeout)
		case <-time.After(100 * time.Millisecond):
		}
	}
}
