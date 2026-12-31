// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"golang.org/x/time/rate"
)

func (h *harness) wsURL() string {
	h.t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(h.srv.HandleWS))
	h.t.Cleanup(ts.Close)
	return "ws" + strings.TrimPrefix(ts.URL, "http")
}

// dialWS runs the SSH handshake with key over a WebSocket opened with bearer.
func (h *harness) dialWS(url, bearer string, key ssh.Signer) (*ssh.Client, *http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{}
	if bearer != "" {
		hdr.Set("Authorization", "Bearer "+bearer)
	}
	c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		return nil, resp, err
	}
	nc := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	cc, chans, reqs, err := ssh.NewClientConn(nc, "jumpbox", &ssh.ClientConfig{
		User:            "jump",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(h.host.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		nc.Close()
		return nil, resp, err
	}
	client := ssh.NewClient(cc, chans, reqs)
	h.t.Cleanup(func() { client.Close() })
	return client, resp, nil
}

func TestWSAgentReachesItsPod(t *testing.T) {
	h := newHarness(t)
	a, b := h.newMachine(podA), h.newMachine(podB)
	h.connectPod(a)
	h.connectPod(b)

	agent, _, err := h.dialWS(h.wsURL(), ssh.FingerprintSHA256(a.agentKey.PublicKey()), a.agentKey)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := runOnPod(agent, a); err != nil || got != podA {
		t.Fatalf("got %q, %v", got, err)
	}
	_, err = agent.Dial("tcp", podB+":22")
	wantOpenChannelError(t, err, ssh.Prohibited)

	h.lookup.revoke(a.agentKey.PublicKey())
	h.srv.Sweep(context.Background())
	waitClosed(t, agent)
}

func TestWSRejectsBeforeUpgrade(t *testing.T) {
	h := newHarness(t)
	a := h.newMachine(podA)
	url := h.wsURL()
	agentFP := ssh.FingerprintSHA256(a.agentKey.PublicKey())

	for name, bearer := range map[string]string{
		"no bearer":   "",
		"malformed":   "SHA256:short",
		"unknown key": ssh.FingerprintSHA256(newSigner(t).PublicKey()),
		"pod key":     ssh.FingerprintSHA256(a.podKey.PublicKey()),
	} {
		_, resp, err := h.dialWS(url, bearer, a.agentKey)
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: got %v, %v, want 401", name, resp, err)
		}
	}

	h.lookup.setErr(errors.New("mcp down"))
	_, resp, err := h.dialWS(url, agentFP, a.agentKey)
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("lookup error: got %v, %v, want 503", resp, err)
	}
}

func TestWSKeyMustMatchBearer(t *testing.T) {
	h := newHarness(t)
	a, b := h.newMachine(podA), h.newMachine(podB)
	_, _, err := h.dialWS(h.wsURL(), ssh.FingerprintSHA256(a.agentKey.PublicKey()), b.agentKey)
	if err == nil {
		t.Fatal("authenticated with a key other than the admitted one")
	}
}

func TestWSLimits(t *testing.T) {
	h := newHarness(t)
	a := h.newMachine(podA)
	url := h.wsURL()
	fp := ssh.FingerprintSHA256(a.agentKey.PublicKey())

	for range maxWSConnsPerKey {
		if _, _, err := h.dialWS(url, fp, a.agentKey); err != nil {
			t.Fatal(err)
		}
	}
	_, resp, err := h.dialWS(url, fp, a.agentKey)
	if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over the per-key cap: got %v, %v, want 429", resp, err)
	}

	h.srv.limiter = newIPLimiter(rate.Limit(0.001), 1)
	b := h.newMachine(podB)
	bfp := ssh.FingerprintSHA256(b.agentKey.PublicKey())
	if _, _, err := h.dialWS(url, bfp, b.agentKey); err != nil {
		t.Fatal(err)
	}
	_, resp, err = h.dialWS(url, bfp, b.agentKey)
	if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate limit: got %v, %v, want 429", resp, err)
	}
}

func TestWSPendingCap(t *testing.T) {
	h := newHarness(t)
	a := h.newMachine(podA)
	url := h.wsURL()
	hdr := http.Header{"Authorization": {"Bearer " + ssh.FingerprintSHA256(a.agentKey.PublicKey())}}
	ctx := context.Background()

	var idle []*websocket.Conn
	for range maxWSPendingPerKey {
		c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: hdr})
		if err != nil {
			t.Fatal(err)
		}
		idle = append(idle, c)
	}
	_, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: hdr})
	if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over the pending cap: got %v, %v, want 429", resp, err)
	}

	for _, c := range idle {
		c.CloseNow()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, err = h.dialWS(url, hdr.Get("Authorization")[len("Bearer "):], a.agentKey); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slots not released: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestLimitedListener(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := newLimitedListener(inner, newIPLimiter(rate.Inf, 1), 1)
	defer ln.Close()
	accepted := make(chan net.Conn, 2)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()

	dial := func() net.Conn {
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	dial()
	first := <-accepted

	// Over the cap, the listener closes the connection itself.
	second := dial()
	second.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := second.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("second connection: got %v, want EOF", err)
	}

	first.Close()
	dial()
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("slot not released by Close")
	}
}

// TestWebsocatInterop drives OpenSSH through the ssh_config_websocket shape
// that allocate returns, with websocat under the jump hop.
func TestWebsocatInterop(t *testing.T) {
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH client not installed")
	}
	wsBin, err := exec.LookPath("websocat")
	if err != nil {
		t.Skip("websocat not installed")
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
	h.connectPod(a)

	dir := t.TempDir()
	keyPath := filepath.Join(dir, podA)
	khPath := filepath.Join(dir, "known_hosts")
	cfgPath := filepath.Join(dir, "config")
	if err := os.WriteFile(keyPath, marshalPEM(t, rsaKey), 0o600); err != nil {
		t.Fatal(err)
	}
	knownHosts := knownhosts.Line([]string{"jb.example"}, h.host.PublicKey()) + "\n" +
		knownhosts.Line([]string{podA}, a.hostKey.PublicKey()) + "\n"
	if err := os.WriteFile(khPath, []byte(knownHosts), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`Host %[1]s
  User runner
  IdentityFile %[2]s
  IdentitiesOnly yes
  IdentityAgent none
  BatchMode yes
  UserKnownHostsFile %[3]s
  StrictHostKeyChecking yes
  ProxyCommand %[4]s -F /dev/null -i %[2]s -o IdentityAgent=none -o BatchMode=yes -o IdentitiesOnly=yes -o UserKnownHostsFile=%[3]s -o StrictHostKeyChecking=yes -o 'ProxyCommand=%[5]s --binary -H="Authorization: Bearer %[6]s" - %[7]s' -W %%h:%%p jump@jb.example
`, podA, keyPath, khPath, sshBin, wsBin, ssh.FingerprintSHA256(a.agentKey.PublicKey()), h.wsURL())
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, sshBin, "-F", cfgPath, podA, "hostname").CombinedOutput()
	if got := strings.TrimSpace(string(out)); err != nil || got != podA {
		t.Fatalf("ssh over websocat: %v\n%s", err, got)
	}
}
