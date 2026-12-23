// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestMain(m *testing.M) {
	if os.Getenv("JUMPBOX_TEST_LOGS") == "" {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	}
	os.Exit(m.Run())
}

// TestOpenSSHInterop drives the real OpenSSH client through the ssh_config
// shape that allocate returns (ProxyCommand ssh -W), with an RSA agent key as
// allocated in production.
func TestOpenSSHInterop(t *testing.T) {
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH client not installed")
	}
	h := newHarness(t)
	a := h.newMachine(podA)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	a.agentKey, err = ssh.NewSignerFromKey(rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	h.lookup.set(a.agentKey.PublicKey(), RoleAgent, podA)

	dir := t.TempDir()
	keyPath := filepath.Join(dir, podA)
	khPath := filepath.Join(dir, "known_hosts")
	cfgPath := filepath.Join(dir, "config")
	if err := os.WriteFile(keyPath, marshalPEM(t, rsaKey), 0o600); err != nil {
		t.Fatal(err)
	}
	knownHosts := knownhosts.Line([]string{h.addr}, h.host.PublicKey()) + "\n" +
		knownhosts.Line([]string{podA}, a.hostKey.PublicKey()) + "\n"
	if err := os.WriteFile(khPath, []byte(knownHosts), 0o600); err != nil {
		t.Fatal(err)
	}
	jbHost, jbPort, _ := net.SplitHostPort(h.addr)
	common := fmt.Sprintf("-F /dev/null -o IdentityAgent=none -o BatchMode=yes -o IdentitiesOnly=yes "+
		"-o UserKnownHostsFile=%s -o StrictHostKeyChecking=yes", khPath)
	cfg := fmt.Sprintf(`Host %[1]s
  User runner
  IdentityFile %[2]s
  IdentitiesOnly yes
  IdentityAgent none
  BatchMode yes
  UserKnownHostsFile %[3]s
  StrictHostKeyChecking yes
  ServerAliveInterval 60
  ProxyCommand %[4]s %[5]s -i %[2]s -p %[6]s -W %%h:%%p jump@%[7]s
`, podA, keyPath, khPath, sshBin, common, jbPort, jbHost)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func() (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, sshBin, "-F", cfgPath, podA, "hostname").CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	if out, err := run(); err == nil {
		t.Fatalf("succeeded before the pod connected: %q", out)
	}

	h.connectPod(a)
	out, err := run()
	if err != nil || out != podA {
		t.Fatalf("ssh through jumpbox: %v\n%s", err, out)
	}

	// The jump hop alone gives no shell.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	shell := exec.CommandContext(ctx, sshBin, append(strings.Fields(common),
		"-i", keyPath, "-p", jbPort, "jump@"+jbHost, "true")...)
	if out, err := shell.CombinedOutput(); err == nil {
		t.Fatalf("got a shell on the jumpbox: %s", out)
	}
}
