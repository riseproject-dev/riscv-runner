// SPDX-License-Identifier: MIT

package main

import (
	"crypto/rsa"
	"fmt"
	"net"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/golang-jwt/jwt/v5"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// Config is the MCP workload configuration: the shared internal.Config plus
// the jumpbox, key and image settings.
type Config struct {
	internal.Config

	KeyType string
	// JBHostKeys are authorized_keys lines without comment.
	JBHostKeys []string
	JBHost     string
	JBPort     int
	// JBWSURL is the jumpbox's WebSocket endpoint for this stage. Empty when
	// the jumpbox does not serve one.
	JBWSURL     string
	PublicURL   string
	RunnerImage string
	// GitHubClientID and GitHubClientSecret are those of the App users sign in with.
	GitHubClientID     string
	GitHubClientSecret string
	// GitHubPrivateKey authenticates as the App, to see where it is installed.
	GitHubPrivateKey *rsa.PrivateKey
	// OAuthRedirectURIs are the non-loopback callbacks agents may register.
	OAuthRedirectURIs []string
	// UserConfigs is who may allocate what.
	UserConfigs []internal.MCPUserConfig
}

// MachineConfigs is every board of UserConfigs, whoever may allocate it.
func (c Config) MachineConfigs() []internal.MCPMachineConfig {
	var out []internal.MCPMachineConfig
	for _, b := range internal.MCPBoards(c.UserConfigs) {
		out = append(out, internal.MCPMachineConfigFor(b))
	}
	return out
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
		Config:            internal.LoadConfig(env),
		KeyType:           env.Optional("MCP_SSH_KEY_TYPE", "rsa-4096"),
		PublicURL:         strings.TrimRight(env.Required("MCP_PUBLIC_URL"), "/"),
		OAuthRedirectURIs: oauthRedirectURIs,
		UserConfigs:       internal.MCPUserConfigs,
	}
	cfg.LoadKube(env)
	cfg.GitHubClientID = env.Required("MCP_GITHUB_CLIENT_ID")
	cfg.GitHubClientSecret = env.Secret("MCP_GITHUB_CLIENT_SECRET")
	githubPrivateKey := env.Secret("MCP_GITHUB_PRIVATE_KEY")
	jbHostKeys := env.Required("MCP_JB_HOST_KEYS")
	jbAddr := env.Optional("MCP_JB_ADDR", cfg.DefaultJBAddr())
	cfg.JBWSURL = env.Optional("MCP_JB_WS_URL", "")
	runnerImage := env.Optional("MCP_RUNNER_IMAGE", cfg.DefaultRunnerImage())
	if err := env.Err(); err != nil {
		return Config{}, err
	}
	if err := validateKeyType(cfg.KeyType); err != nil {
		return Config{}, fmt.Errorf("MCP_SSH_KEY_TYPE: %w", err)
	}
	if !strings.HasPrefix(cfg.PublicURL, "https://") {
		return Config{}, fmt.Errorf("MCP_PUBLIC_URL: sign-in needs an https URL, got %q", cfg.PublicURL)
	}
	if cfg.JBWSURL != "" && !strings.HasPrefix(cfg.JBWSURL, "wss://") {
		return Config{}, fmt.Errorf("MCP_JB_WS_URL: want a wss URL, got %q", cfg.JBWSURL)
	}
	var err error
	if cfg.GitHubPrivateKey, err = jwt.ParseRSAPrivateKeyFromPEM([]byte(githubPrivateKey)); err != nil {
		return Config{}, fmt.Errorf("MCP_GITHUB_PRIVATE_KEY: %w", err)
	}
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
