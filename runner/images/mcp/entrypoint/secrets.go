// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
)

// Secret file names (C4) and the runner-owned names they are copied to.
var secretFiles = []struct{ src, dst string }{
	{"pod_key", "pod_key"},
	{"pod_token", "pod_token"},
	{"sshd_host_key", "sshd_host_key"},
	{"agent_authorized_key", "authorized_keys"},
	{"jb_host_keys", "jb_host_keys"},
}

type Secrets struct {
	PodSigner  ssh.Signer
	PodToken   string
	JBHostKeys []ssh.PublicKey

	HostKeyPath        string
	AuthorizedKeysPath string
}

// installSecrets copies the root-owned Secret into StateDir as Owner-owned
// 0600 files, because sshd's StrictModes rejects keys it does not own.
func installSecrets(ctx context.Context, cfg Config) (*Secrets, error) {
	if err := runSudo(ctx, cfg, "install", "-d", "-o", cfg.Owner, "-m", "0700", cfg.StateDir); err != nil {
		return nil, err
	}
	for _, f := range secretFiles {
		src := filepath.Join(cfg.SecretDir, f.src)
		dst := filepath.Join(cfg.StateDir, f.dst)
		if err := runSudo(ctx, cfg, "install", "-o", cfg.Owner, "-m", "0600", src, dst); err != nil {
			return nil, err
		}
	}
	return readSecrets(cfg.StateDir)
}

func runSudo(ctx context.Context, cfg Config, args ...string) error {
	argv := append(append([]string{}, cfg.Sudo...), args...)
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", strings.Join(argv, " "), err, bytes.TrimSpace(out))
	}
	return nil
}

func readSecrets(dir string) (*Secrets, error) {
	files := map[string][]byte{}
	for _, f := range secretFiles {
		b, err := os.ReadFile(filepath.Join(dir, f.dst))
		if err != nil {
			return nil, err
		}
		files[f.src] = b
	}
	s := &Secrets{
		HostKeyPath:        filepath.Join(dir, "sshd_host_key"),
		AuthorizedKeysPath: filepath.Join(dir, "authorized_keys"),
	}
	var err error
	if s.PodSigner, err = ssh.ParsePrivateKey(files["pod_key"]); err != nil {
		return nil, fmt.Errorf("pod_key: %w", err)
	}
	if s.PodToken, err = parseToken(files["pod_token"]); err != nil {
		return nil, fmt.Errorf("pod_token: %w", err)
	}
	if s.JBHostKeys, err = parseAuthorizedKeys(files["jb_host_keys"]); err != nil {
		return nil, fmt.Errorf("jb_host_keys: %w", err)
	}
	// sshd reads these two itself; parse them so a bad Secret fails here
	// with a clear message rather than as an sshd that rejects everyone.
	if _, err = ssh.ParsePrivateKey(files["sshd_host_key"]); err != nil {
		return nil, fmt.Errorf("sshd_host_key: %w", err)
	}
	if _, err = parseAuthorizedKeys(files["agent_authorized_key"]); err != nil {
		return nil, fmt.Errorf("agent_authorized_key: %w", err)
	}
	return s, nil
}

func parseToken(b []byte) (string, error) {
	tok := strings.TrimSpace(string(b))
	if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
		return "", errors.New("want a single non-empty token")
	}
	return tok, nil
}

// parseAuthorizedKeys requires every non-blank, non-comment line to be a key,
// so a corrupt line fails instead of being skipped.
func parseAuthorizedKeys(b []byte) ([]ssh.PublicKey, error) {
	var keys []ssh.PublicKey
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, errors.New("no keys")
	}
	return keys, nil
}
