// SPDX-License-Identifier: MIT

package main

import (
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// Stage is one listener and the mcp service that authorizes its keys.
// Stages never share tunnels, so a staging pod is unreachable from prod.
type Stage struct {
	Name       string
	ListenAddr string
	MCPURL     string
	MCPToken   string
}

type Config struct {
	HostKeys []ssh.Signer
	Stages   []Stage
	LogLevel string
}

var stageDefaults = []struct{ name, listen string }{
	{"prod", net.JoinHostPort("0.0.0.0", strconv.Itoa(internal.MCPJumpboxProdPort))},
	{"staging", net.JoinHostPort("0.0.0.0", strconv.Itoa(internal.MCPJumpboxStagingPort))},
}

// LoadConfig reads the environment. A stage is enabled when its
// JUMPBOX_<STAGE>_MCP_URL is set. Secrets can also come from files named by
// <VAR>_FILE, such as systemd credentials mounted into the container.
func LoadConfig(getenv func(string) string, readFile func(string) ([]byte, error)) (Config, error) {
	cfg := Config{LogLevel: getenv("LOGLEVEL")}
	for _, d := range stageDefaults {
		prefix := "JUMPBOX_" + strings.ToUpper(d.name) + "_"
		st := Stage{
			Name:       d.name,
			ListenAddr: getenv(prefix + "LISTEN_ADDR"),
			MCPURL:     strings.TrimRight(getenv(prefix+"MCP_URL"), "/"),
		}
		token, err := secret(getenv, readFile, prefix+"MCP_TOKEN")
		if err != nil {
			return Config{}, err
		}
		st.MCPToken = strings.TrimSpace(token)
		if st.MCPURL == "" && st.MCPToken == "" {
			continue
		}
		u, err := url.Parse(st.MCPURL)
		if st.MCPURL == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return Config{}, fmt.Errorf("%sMCP_URL must be an http(s) URL", prefix)
		}
		if st.MCPToken == "" {
			return Config{}, fmt.Errorf("%sMCP_TOKEN is required", prefix)
		}
		if st.ListenAddr == "" {
			st.ListenAddr = d.listen
		}
		cfg.Stages = append(cfg.Stages, st)
	}
	if len(cfg.Stages) == 0 {
		return Config{}, errors.New("no stage configured; set JUMPBOX_PROD_MCP_URL or JUMPBOX_STAGING_MCP_URL")
	}
	hostKeys, err := secret(getenv, readFile, "JUMPBOX_HOST_KEYS_PEM")
	if err != nil {
		return Config{}, err
	}
	cfg.HostKeys, err = ParseHostKeys([]byte(hostKeys))
	if err != nil {
		return Config{}, fmt.Errorf("JUMPBOX_HOST_KEYS_PEM: %w", err)
	}
	return cfg, nil
}

func secret(getenv func(string) string, readFile func(string) ([]byte, error), name string) (string, error) {
	path := getenv(name + "_FILE")
	if path == "" {
		return getenv(name), nil
	}
	if getenv(name) != "" {
		return "", fmt.Errorf("set only one of %s and %s_FILE", name, name)
	}
	b, err := readFile(path)
	if err != nil {
		return "", fmt.Errorf("%s_FILE: %w", name, err)
	}
	return string(b), nil
}

// ParseHostKeys parses concatenated PEM private keys of any type. Each signer
// is restricted to the secure algorithms for its key type, which drops SHA-1
// ssh-rsa.
func ParseHostKeys(data []byte) ([]ssh.Signer, error) {
	var signers []ssh.Signer
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		key, err := ssh.ParsePrivateKey(pem.EncodeToMemory(block))
		if err != nil {
			return nil, fmt.Errorf("key %d: %w", len(signers)+1, err)
		}
		s, err := restrictAlgorithms(key, ssh.SupportedAlgorithms().HostKeys)
		if err != nil {
			return nil, fmt.Errorf("key %d: %w", len(signers)+1, err)
		}
		signers = append(signers, s)
	}
	if strings.TrimSpace(string(data)) != "" {
		return nil, errors.New("trailing data that is not a PEM block")
	}
	if len(signers) == 0 {
		return nil, errors.New("no PEM private key found")
	}
	return signers, nil
}

func restrictAlgorithms(key ssh.Signer, allowed []string) (ssh.Signer, error) {
	as, ok := key.(ssh.AlgorithmSigner)
	if !ok {
		return nil, fmt.Errorf("key type %s cannot select signature algorithms", key.PublicKey().Type())
	}
	// Probing one algorithm at a time keeps this free of a per-type table.
	var algos []string
	for _, a := range allowed {
		if _, err := ssh.NewSignerWithAlgorithms(as, []string{a}); err == nil {
			algos = append(algos, a)
		}
	}
	if len(algos) == 0 {
		return nil, fmt.Errorf("key type %s has no supported signature algorithm", key.PublicKey().Type())
	}
	return ssh.NewSignerWithAlgorithms(as, algos)
}
