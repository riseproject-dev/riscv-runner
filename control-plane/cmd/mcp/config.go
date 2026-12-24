// SPDX-License-Identifier: MIT

package main

import (
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// Config is the MCP workload configuration: the shared internal.Config plus
// the jumpbox, key and image settings.
type Config struct {
	internal.Config

	KeyType string
	// Several hashes are accepted at once during a rotation.
	JBTokenHashes [][]byte
	// JBHostKeys are authorized_keys lines without comment.
	JBHostKeys  []string
	JBHost      string
	JBPort      int
	PublicURL   string
	RunnerImage string
	// MachineConfigs is what agents may allocate.
	MachineConfigs []internal.MCPMachineConfig
}

// JBAddr is the jumpbox host:port the MCP pods dial.
func (c Config) JBAddr() string { return net.JoinHostPort(c.JBHost, strconv.Itoa(c.JBPort)) }

// DefaultJBAddr is this stage's listener on the jumpbox. Each listener looks
// keys up in its own stage's mcp service, so stages never share one.
func (c Config) DefaultJBAddr() string {
	port := internal.MCPJumpboxStagingPort
	if c.Prod {
		port = internal.MCPJumpboxProdPort
	}
	return net.JoinHostPort(internal.MCPJumpboxHost, strconv.Itoa(port))
}

// DefaultRunnerImage is the image the device plugin pre-caches on every node.
func (c Config) DefaultRunnerImage() string {
	return fmt.Sprintf("%s/mcp/ubuntu-24.04:%s", internal.RunnerRegistry, c.Stage())
}

func LoadConfig(getenv func(string) string) (Config, error) {
	env := internal.NewEnv(getenv)
	cfg := Config{
		Config:         internal.LoadConfig(env),
		KeyType:        env.Optional("MCP_SSH_KEY_TYPE", "rsa-4096"),
		PublicURL:      strings.TrimRight(env.Required("MCP_PUBLIC_URL"), "/"),
		MachineConfigs: internal.MCPMachineConfigs,
	}
	jbTokenHashes := env.RequiredLines("MCP_JB_TOKEN_SHA256")
	jbHostKeys := env.Required("MCP_JB_HOST_KEYS")
	jbAddr := env.Optional("MCP_JB_ADDR", cfg.DefaultJBAddr())
	runnerImage := env.Optional("MCP_RUNNER_IMAGE", cfg.DefaultRunnerImage())
	if err := env.Err(); err != nil {
		return Config{}, err
	}
	if err := validateKeyType(cfg.KeyType); err != nil {
		return Config{}, fmt.Errorf("MCP_SSH_KEY_TYPE: %w", err)
	}
	for _, line := range jbTokenHashes {
		h, err := hex.DecodeString(line)
		if err != nil || len(h) != 32 {
			return Config{}, fmt.Errorf("MCP_JB_TOKEN_SHA256: want 64 hex characters per line")
		}
		cfg.JBTokenHashes = append(cfg.JBTokenHashes, h)
	}
	var err error
	if cfg.JBHostKeys, err = parseHostKeys(jbHostKeys); err != nil {
		return Config{}, fmt.Errorf("MCP_JB_HOST_KEYS: %w", err)
	}
	host, port, err := net.SplitHostPort(jbAddr)
	if err != nil {
		return Config{}, fmt.Errorf("MCP_JB_ADDR: %w", err)
	}
	cfg.JBHost = host
	if cfg.JBPort, err = strconv.Atoi(port); err != nil || cfg.JBPort <= 0 || cfg.JBPort > 65535 {
		return Config{}, fmt.Errorf("MCP_JB_ADDR: bad port %q", port)
	}
	cfg.RunnerImage = runnerImage
	return cfg, nil
}

// acceptsJBToken compares against every hash, so timing does not reveal
// which one matched.
func (c Config) acceptsJBToken(tok string) bool {
	h := hashToken(tok)
	ok := 0
	for _, want := range c.JBTokenHashes {
		ok |= subtle.ConstantTimeCompare(h, want)
	}
	return ok == 1
}

// parseHostKeys accepts one authorized_keys line per key and normalises
// each to "<type> <base64>" so the comment never reaches known_hosts.
func parseHostKeys(raw string) ([]string, error) {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			return nil, fmt.Errorf("parse %q: %w", line, err)
		}
		out = append(out, authorizedKey(pub))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no host key")
	}
	return out, nil
}
