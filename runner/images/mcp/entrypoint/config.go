// SPDX-License-Identifier: MIT

package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

var podNameRE = regexp.MustCompile(`^rise-riscv-runner-(staging-)?[a-z0-9]{9}$`)

type Config struct {
	PodName   string
	JBAddr    string
	ASURL     string
	SecretDir string

	// StateDir holds the runner-owned copies of the Secret files and the sshd config.
	StateDir string
	// Owner is the login user, which also owns StateDir and runs sshd.
	Owner string
	// Sudo prefixes commands that need root, such as reading the root-owned Secret.
	Sudo []string

	SSHDPath string
	SSHDAddr string

	DockerdCmd     []string
	DockerCheckCmd []string
	DockerWait     time.Duration

	PulseInterval     time.Duration
	KeepaliveInterval time.Duration
	KeepaliveMisses   int
	HandshakeTimeout  time.Duration
	Reconnect         Backoff
}

func defaultConfig() Config {
	return Config{
		Owner:             "runner",
		Sudo:              []string{"sudo"},
		SSHDPath:          "/usr/sbin/sshd",
		SSHDAddr:          "127.0.0.1:2222",
		DockerdCmd:        []string{"/usr/local/bin/start-dockerd.sh"},
		DockerCheckCmd:    []string{"docker", "info"},
		DockerWait:        60 * time.Second,
		PulseInterval:     60 * time.Second,
		KeepaliveInterval: 30 * time.Second,
		KeepaliveMisses:   3,
		HandshakeTimeout:  10 * time.Second,
		Reconnect:         Backoff{Min: time.Second, Max: 30 * time.Second, Jitter: 0.2},
	}
}

func configFromEnv(getenv func(string) string) (Config, error) {
	cfg := defaultConfig()
	cfg.PodName = getenv("RISE_RISCV_RUNNER_POD_NAME")
	cfg.JBAddr = getenv("RISE_RISCV_RUNNER_JB_ADDR")
	cfg.ASURL = getenv("RISE_RISCV_RUNNER_AS_URL")
	cfg.SecretDir = getenv("RISE_RISCV_RUNNER_SECRET_DIR")

	var errs []error
	if !podNameRE.MatchString(cfg.PodName) {
		errs = append(errs, fmt.Errorf("RISE_RISCV_RUNNER_POD_NAME %q is not a runner pod name", cfg.PodName))
	}
	if cfg.JBAddr == "" {
		errs = append(errs, errors.New("RISE_RISCV_RUNNER_JB_ADDR is not set"))
	}
	if u, err := url.Parse(cfg.ASURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		errs = append(errs, fmt.Errorf("RISE_RISCV_RUNNER_AS_URL %q is not an http(s) URL", cfg.ASURL))
	}
	if cfg.SecretDir == "" {
		errs = append(errs, errors.New("RISE_RISCV_RUNNER_SECRET_DIR is not set"))
	}
	home := getenv("HOME")
	if home == "" {
		errs = append(errs, errors.New("HOME is not set"))
	}
	cfg.StateDir = filepath.Join(home, ".rise-riscv-runner")
	return cfg, errors.Join(errs...)
}

func loadConfig() (Config, error) {
	return configFromEnv(os.Getenv)
}
