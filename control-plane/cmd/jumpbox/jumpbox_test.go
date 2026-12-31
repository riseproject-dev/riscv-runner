// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"
)

const (
	podA = "riscv-runner-mcp-aaaaaaaaa"
	podB = "riscv-runner-mcp-staging-bbbbbbbbb"
)

type fakeLookup struct {
	mu    sync.Mutex
	keys  map[string]Binding
	err   error
	calls int
}

func (f *fakeLookup) Lookup(_ context.Context, fps []string) (map[string]Binding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]Binding{}
	for _, fp := range fps {
		if b, ok := f.keys[fp]; ok {
			out[fp] = b
		}
	}
	return out, nil
}

func (f *fakeLookup) set(key ssh.PublicKey, role, podName string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[ssh.FingerprintSHA256(key)] = Binding{Role: role, PodName: podName}
}

func (f *fakeLookup) revoke(key ssh.PublicKey) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.keys, ssh.FingerprintSHA256(key))
}

func (f *fakeLookup) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type harness struct {
	t      *testing.T
	srv    *Server
	lookup *fakeLookup
	addr   string
	host   ssh.Signer
}

func newHarness(t *testing.T, opts ...func(*Server)) *harness {
	t.Helper()
	h := &harness{t: t, lookup: &fakeLookup{keys: map[string]Binding{}}, host: newSigner(t)}
	h.srv = NewServer([]ssh.Signer{h.host}, h.lookup)
	h.srv.SweepEvery = time.Hour
	for _, o := range opts {
		o(h.srv)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.srv.Serve(ctx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return h
}

func TestServesFirstHostKeyOfEachType(t *testing.T) {
	first, second := newSigner(t), newSigner(t)
	srv := NewServer([]ssh.Signer{first, second}, &fakeLookup{keys: map[string]Binding{}})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Serve(ctx, ln)

	var served ssh.PublicKey
	ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			served = key
			return errors.New("stop after the host key")
		},
		Timeout: 5 * time.Second,
	})
	if served == nil || ssh.FingerprintSHA256(served) != ssh.FingerprintSHA256(first.PublicKey()) {
		t.Fatalf("served %v, want the first key", served)
	}
}

func (h *harness) dial(user string, key ssh.Signer) (*ssh.Client, error) {
	return ssh.Dial("tcp", h.addr, &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(h.host.PublicKey()),
		Timeout:         5 * time.Second,
	})
}

func (h *harness) mustDial(user string, key ssh.Signer) *ssh.Client {
	h.t.Helper()
	c, err := h.dial(user, key)
	if err != nil {
		h.t.Fatalf("dial as %s: %v", user, err)
	}
	h.t.Cleanup(func() { c.Close() })
	return c
}

type machine struct {
	name     string
	agentKey ssh.Signer
	podKey   ssh.Signer
	hostKey  ssh.Signer
}

func (h *harness) newMachine(name string) *machine {
	m := &machine{name: name, agentKey: newSigner(h.t), podKey: newSigner(h.t), hostKey: newSigner(h.t)}
	h.lookup.set(m.agentKey.PublicKey(), RoleAgent, name)
	h.lookup.set(m.podKey.PublicKey(), RolePod, name)
	return m
}

// connectPod registers the tunnel and serves a tiny sshd behind it that
// answers every exec with the pod name.
func (h *harness) connectPod(m *machine) *ssh.Client {
	h.t.Helper()
	c := h.mustDial("pod", m.podKey)
	ln, err := c.Listen("tcp", m.name+":22")
	if err != nil {
		h.t.Fatalf("register %s: %v", m.name, err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveInnerSSH(conn, m)
		}
	}()
	return c
}

func serveInnerSSH(conn net.Conn, m *machine) {
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(m.hostKey)
	sconn, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		conn.Close()
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			nc.Reject(ssh.UnknownChannelType, "")
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			for req := range creqs {
				if req.Type != "exec" {
					req.Reply(false, nil)
					continue
				}
				req.Reply(true, nil)
				io.WriteString(ch, m.name+"\n")
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				ch.Close()
			}
		}()
	}
}

// runOnPod opens the inner session through the agent's jumpbox connection.
func runOnPod(agent *ssh.Client, m *machine) (string, error) {
	conn, err := agent.Dial("tcp", m.name+":22")
	if err != nil {
		return "", err
	}
	defer conn.Close()
	cc, chans, reqs, err := ssh.NewClientConn(conn, m.name+":22", &ssh.ClientConfig{
		User:            "runner",
		HostKeyCallback: ssh.FixedHostKey(m.hostKey.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		return "", err
	}
	client := ssh.NewClient(cc, chans, reqs)
	defer client.Close()
	sess, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()
	out, err := sess.Output("hostname")
	return strings.TrimSpace(string(out)), err
}

func wantOpenChannelError(t *testing.T, err error, reason ssh.RejectionReason) {
	t.Helper()
	var oce *ssh.OpenChannelError
	if !errors.As(err, &oce) {
		t.Fatalf("got %v, want OpenChannelError %v", err, reason)
	}
	if oce.Reason != reason {
		t.Fatalf("got reason %v (%q), want %v", oce.Reason, oce.Message, reason)
	}
}

func waitClosed(t *testing.T, c *ssh.Client) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		c.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connection still open")
	}
}

func assertOpen(t *testing.T, c *ssh.Client) {
	t.Helper()
	// Any reply, even a failure, proves the connection is alive.
	if _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); err != nil {
		t.Fatalf("connection closed: %v", err)
	}
}

func TestAgentReachesOnlyItsOwnPod(t *testing.T) {
	h := newHarness(t)
	a, b := h.newMachine(podA), h.newMachine(podB)
	h.connectPod(a)
	h.connectPod(b)

	agentA := h.mustDial("jump", a.agentKey)
	got, err := runOnPod(agentA, a)
	if err != nil || got != podA {
		t.Fatalf("agent A on pod A: got %q, %v", got, err)
	}
	_, err = agentA.Dial("tcp", podB+":22")
	wantOpenChannelError(t, err, ssh.Prohibited)

	agentB := h.mustDial("jump", b.agentKey)
	if got, err := runOnPod(agentB, b); err != nil || got != podB {
		t.Fatalf("agent B on pod B: got %q, %v", got, err)
	}
}

func TestAgentWrongDestinationRejected(t *testing.T) {
	h := newHarness(t)
	a := h.newMachine(podA)
	h.connectPod(a)
	agent := h.mustDial("jump", a.agentKey)

	for _, dest := range []string{podA + ":2222", "127.0.0.1:22", "localhost:22", strings.ToUpper(podA) + ":22"} {
		_, err := agent.Dial("tcp", dest)
		wantOpenChannelError(t, err, ssh.Prohibited)
	}
	if _, err := agent.NewSession(); err == nil {
		t.Fatal("agent got a session channel")
	}
	if _, err := agent.Listen("tcp", "0.0.0.0:8080"); err == nil {
		t.Fatal("agent got a remote forward")
	}
	assertOpen(t, agent)
}

func TestAgentBeforePodConnected(t *testing.T) {
	h := newHarness(t)
	a := h.newMachine(podA)
	agent := h.mustDial("jump", a.agentKey)
	_, err := agent.Dial("tcp", podA+":22")
	wantOpenChannelError(t, err, ssh.ConnectionFailed)

	h.connectPod(a)
	if got, err := runOnPod(agent, a); err != nil || got != podA {
		t.Fatalf("after registration: got %q, %v", got, err)
	}
}

func TestStagesDoNotShareTunnels(t *testing.T) {
	prod, staging := newHarness(t), newHarness(t)
	a := staging.newMachine(podB)
	staging.connectPod(a)
	// Even with the agent key known to prod, prod has no tunnel for the pod.
	prod.lookup.set(a.agentKey.PublicKey(), RoleAgent, podB)
	agent := prod.mustDial("jump", a.agentKey)
	_, err := agent.Dial("tcp", podB+":22")
	wantOpenChannelError(t, err, ssh.ConnectionFailed)
}

func TestPodCannotRegisterAnotherName(t *testing.T) {
	h := newHarness(t)
	a := h.newMachine(podA)
	h.newMachine(podB)
	pod := h.mustDial("pod", a.podKey)

	for _, addr := range []string{podB + ":22", podA + ":2222", "0.0.0.0:22", "127.0.0.1:0"} {
		if _, err := pod.Listen("tcp", addr); err == nil {
			t.Fatalf("pod A registered %s", addr)
		}
	}
	if h.srv.tunnel(podB) != nil {
		t.Fatal("pod B tunnel registered by pod A")
	}
	if _, err := pod.Listen("tcp", podA+":22"); err != nil {
		t.Fatalf("own registration: %v", err)
	}
	ok, _, err := pod.SendRequest("tcpip-forward", true, ssh.Marshal(struct {
		Addr string
		Port uint32
	}{podA, 22}))
	if err != nil || ok {
		t.Fatalf("second tcpip-forward: ok=%v err=%v, want failure reply", ok, err)
	}
}

func TestPodCannotOpenChannels(t *testing.T) {
	h := newHarness(t)
	a := h.newMachine(podA)
	pod := h.connectPod(a)

	_, err := pod.Dial("tcp", podA+":22")
	wantOpenChannelError(t, err, ssh.Prohibited)
	_, _, err = pod.OpenChannel("session", nil)
	wantOpenChannelError(t, err, ssh.Prohibited)
	assertOpen(t, pod)
}

func TestKeepalivesGetFailureReply(t *testing.T) {
	h := newHarness(t)
	a := h.newMachine(podA)
	for _, c := range []*ssh.Client{h.connectPod(a), h.mustDial("jump", a.agentKey)} {
		ok, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
		if err != nil || ok {
			t.Fatalf("keepalive: ok=%v err=%v, want failure reply", ok, err)
		}
	}
}

func TestReplacedRegistrationClosesOld(t *testing.T) {
	h := newHarness(t)
	a := h.newMachine(podA)
	first := h.connectPod(a)
	second := h.connectPod(a)
	waitClosed(t, first)
	assertOpen(t, second)

	agent := h.mustDial("jump", a.agentKey)
	if got, err := runOnPod(agent, a); err != nil || got != podA {
		t.Fatalf("through replacement: got %q, %v", got, err)
	}
	// The old conn's teardown must not drop the new registration.
	if h.srv.tunnel(podA) == nil {
		t.Fatal("replacement tunnel unregistered")
	}
}

func TestDisconnectUnregisters(t *testing.T) {
	h := newHarness(t)
	a := h.newMachine(podA)
	pod := h.connectPod(a)
	pod.Close()
	deadline := time.Now().Add(5 * time.Second)
	for h.srv.tunnel(podA) != nil {
		if time.Now().After(deadline) {
			t.Fatal("tunnel still registered after disconnect")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUnknownKeyRejected(t *testing.T) {
	h := newHarness(t)
	if _, err := h.dial("jump", newSigner(t)); err == nil {
		t.Fatal("unknown key authenticated")
	}
}

func TestLookupErrorFailsClosed(t *testing.T) {
	h := newHarness(t)
	a := h.newMachine(podA)
	h.lookup.setErr(errors.New("MCP down"))
	if _, err := h.dial("jump", a.agentKey); err == nil {
		t.Fatal("agent authenticated while the MCP service was failing")
	}
	if _, err := h.dial("pod", a.podKey); err == nil {
		t.Fatal("pod authenticated while the MCP service was failing")
	}
}

func TestInvalidBindingRejected(t *testing.T) {
	h := newHarness(t)
	key := newSigner(t)
	for _, b := range []Binding{{Role: "admin", PodName: podA}, {Role: RoleAgent, PodName: "evil"}} {
		h.lookup.set(key.PublicKey(), b.Role, b.PodName)
		if _, err := h.dial("jump", key); err == nil {
			t.Fatalf("binding %+v authenticated", b)
		}
	}
}

func TestSweepClosesRevokedConnections(t *testing.T) {
	h := newHarness(t)
	a, b := h.newMachine(podA), h.newMachine(podB)
	podConnA := h.connectPod(a)
	agentA := h.mustDial("jump", a.agentKey)
	podConnB := h.connectPod(b)
	agentB := h.mustDial("jump", b.agentKey)

	h.lookup.revoke(a.agentKey.PublicKey())
	h.lookup.revoke(a.podKey.PublicKey())
	h.srv.Sweep(context.Background())
	waitClosed(t, agentA)
	waitClosed(t, podConnA)
	assertOpen(t, agentB)
	assertOpen(t, podConnB)

	// A lookup error closes nothing, even for revoked keys.
	h.lookup.revoke(b.agentKey.PublicKey())
	h.lookup.setErr(errors.New("MCP down"))
	h.srv.Sweep(context.Background())
	assertOpen(t, agentB)
	assertOpen(t, podConnB)
}

func TestSweepBatchesLookups(t *testing.T) {
	h := newHarness(t, func(s *Server) { s.limiter = newIPLimiter(rate.Inf, 0) })
	var clients []*ssh.Client
	for range maxLookupBatch + 5 {
		key := newSigner(t)
		h.lookup.set(key.PublicKey(), RoleAgent, podA)
		clients = append(clients, h.mustDial("jump", key))
	}
	h.lookup.mu.Lock()
	h.lookup.calls = 0
	h.lookup.mu.Unlock()
	h.srv.Sweep(context.Background())
	if h.lookup.calls != 2 {
		t.Fatalf("sweep made %d lookups, want 2", h.lookup.calls)
	}
	assertOpen(t, clients[0])
	assertOpen(t, clients[len(clients)-1])
}

func TestRSAKeys(t *testing.T) {
	h := newHarness(t)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	agentKey, err := ssh.NewSignerFromKey(rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	a := h.newMachine(podA)
	a.agentKey = agentKey
	h.lookup.set(agentKey.PublicKey(), RoleAgent, podA)
	h.connectPod(a)
	agent := h.mustDial("jump", agentKey)
	if got, err := runOnPod(agent, a); err != nil || got != podA {
		t.Fatalf("RSA agent: got %q, %v", got, err)
	}

	// SHA-1 ssh-rsa signatures are refused.
	sha1Only, err := ssh.NewSignerWithAlgorithms(agentKey.(ssh.AlgorithmSigner), []string{ssh.KeyAlgoRSA})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.dial("jump", sha1Only); err == nil {
		t.Fatal("ssh-rsa (SHA-1) signature accepted")
	}
}

func TestOriginator(t *testing.T) {
	ip, port := originator(&net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 4242})
	if ip != "2001:db8::1" || port != 4242 {
		t.Fatalf("got %s %d", ip, port)
	}
	if ip, port := originator(&net.UnixAddr{Name: "x"}); net.ParseIP(ip) == nil || port == 0 {
		t.Fatalf("fallback got %s %d", ip, port)
	}
}

func TestRateLimitBeforeHandshake(t *testing.T) {
	h := newHarness(t, func(s *Server) { s.limiter = newIPLimiter(rate.Limit(0.001), 1) })
	a := h.newMachine(podA)
	h.mustDial("jump", a.agentKey)
	if _, err := h.dial("jump", a.agentKey); err == nil {
		t.Fatal("second connection not rate limited")
	}
}

func TestIPLimiter(t *testing.T) {
	now := time.Unix(1000, 0)
	l := newIPLimiter(rate.Limit(1), 2)
	l.now = func() time.Time { return now }
	a := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 1}
	b := &net.TCPAddr{IP: net.ParseIP("192.0.2.2"), Port: 1}
	if !l.allow(a) || !l.allow(a) || l.allow(a) {
		t.Fatal("burst of 2 not enforced")
	}
	if !l.allow(b) {
		t.Fatal("other source limited")
	}
	now = now.Add(time.Second)
	if !l.allow(a) {
		t.Fatal("token not refilled")
	}

	v6a := &net.TCPAddr{IP: net.ParseIP("2001:db8:1:2::1"), Port: 1}
	v6b := &net.TCPAddr{IP: net.ParseIP("2001:db8:1:2::ffff"), Port: 1}
	if !l.allow(v6a) || !l.allow(v6b) || l.allow(v6a) {
		t.Fatal("IPv6 /64 not shared")
	}

	now = now.Add(time.Hour)
	l.prune(10 * time.Minute)
	if len(l.sources) != 0 {
		t.Fatalf("prune left %d sources", len(l.sources))
	}
}

func parsedHostKey(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := ParseHostKeys(marshalPEM(t, priv))
	if err != nil {
		t.Fatal(err)
	}
	return keys[0]
}

func TestMCPClient(t *testing.T) {
	var status int
	hostKeys := []ssh.Signer{parsedHostKey(t), parsedHostKey(t)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/jb/v1/lookup" {
			http.Error(w, "bad route", http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		ts := r.Header.Get("X-Jumpbox-Timestamp")
		unix, err := strconv.ParseInt(ts, 10, 64)
		sigs := r.Header.Values("X-Jumpbox-Signature")
		ok := err == nil && time.Since(time.Unix(unix, 0)).Abs() <= time.Minute && len(sigs) == len(hostKeys)
		for i, encoded := range sigs {
			raw, _ := base64.StdEncoding.DecodeString(encoded)
			var sig ssh.Signature
			ok = ok && ssh.Unmarshal(raw, &sig) == nil && sig.Format != ssh.KeyAlgoRSA &&
				hostKeys[i].PublicKey().Verify(lookupSigningInput("staging", ts, body), &sig) == nil
		}
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Fingerprints []string `json:"fingerprints"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if status != http.StatusOK {
			http.Error(w, "boom", status)
			return
		}
		w.Write([]byte(`{"keys": {
			"SHA256:agent": {"role": "agent", "pod_name": "` + podA + `", "extra": 1},
			"SHA256:pod":   {"role": "pod",   "pod_name": "` + podA + `"},
			"SHA256:admin": {"role": "admin", "pod_name": "` + podA + `"},
			"SHA256:bad":   {"role": "agent", "pod_name": "../etc"},
			"SHA256:unasked": {"role": "agent", "pod_name": "` + podA + `"}
		}, "future": true}`))
	}))
	defer srv.Close()

	status = http.StatusOK
	c := NewMCPClient(srv.URL, "staging", hostKeys)
	got, err := c.Lookup(context.Background(), []string{"SHA256:agent", "SHA256:pod", "SHA256:admin", "SHA256:bad", "SHA256:missing"})
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"SHA256:agent", "SHA256:pod"}) {
		t.Fatalf("got keys %v", keys)
	}
	if got["SHA256:pod"] != (Binding{Role: RolePod, PodName: podA}) {
		t.Fatalf("pod binding %+v", got["SHA256:pod"])
	}

	for _, s := range []int{http.StatusInternalServerError, http.StatusBadRequest} {
		status = s
		if _, err := c.Lookup(context.Background(), []string{"SHA256:agent"}); err == nil {
			t.Fatalf("HTTP %d: no error", s)
		}
	}
	status = http.StatusOK
	if _, err := NewMCPClient(srv.URL, "prod", hostKeys).Lookup(context.Background(), []string{"SHA256:agent"}); err == nil {
		t.Fatal("401: no error")
	}
	if _, err := c.Lookup(context.Background(), nil); err == nil {
		t.Fatal("empty batch: no error")
	}
}

func TestMCPClientTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)
	c := NewMCPClient(srv.URL, "staging", []ssh.Signer{parsedHostKey(t)})
	c.HTTP.Timeout = 50 * time.Millisecond
	if _, err := c.Lookup(context.Background(), []string{"SHA256:x"}); err == nil {
		t.Fatal("no timeout error")
	}
}

func marshalPEM(t *testing.T, key any) []byte {
	t.Helper()
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block)
}

func TestParseHostKeys(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	nextKey, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	data := append(marshalPEM(t, rsaKey), marshalPEM(t, nextKey)...)
	signers, err := ParseHostKeys(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(signers) != 2 {
		t.Fatalf("got %d signers", len(signers))
	}
	for i, s := range signers {
		algos := s.(ssh.MultiAlgorithmSigner).Algorithms()
		if slices.Contains(algos, ssh.KeyAlgoRSA) || !slices.Contains(algos, ssh.KeyAlgoRSASHA512) {
			t.Fatalf("key %d: RSA host key algorithms %v", i+1, algos)
		}
	}

	for name, bad := range map[string][]byte{
		"empty":     nil,
		"garbage":   []byte("not a key"),
		"trailing":  append(marshalPEM(t, rsaKey), []byte("junk")...),
		"not a key": pem.EncodeToMemory(&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: []byte("x")}),
	} {
		if _, err := ParseHostKeys(bad); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	hostKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"JUMPBOX_HOST_KEYS_PEM":   string(marshalPEM(t, hostKey)),
		"JUMPBOX_PROD_MCP_URL":    "https://mcp.example/",
		"JUMPBOX_STAGING_MCP_URL": "https://mcp-staging.example",
	}
	files := map[string]string{}
	getenv := func(k string) string { return env[k] }
	readFile := func(p string) ([]byte, error) {
		if v, ok := files[p]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	}
	load := func() (Config, error) { return LoadConfig(getenv, readFile) }

	cfg, err := load()
	if err != nil {
		t.Fatal(err)
	}
	want := []Stage{
		{Name: "prod", ListenAddr: "0.0.0.0:2022", MCPURL: "https://mcp.example"},
		{Name: "staging", ListenAddr: "0.0.0.0:2222", MCPURL: "https://mcp-staging.example"},
	}
	if !slices.Equal(cfg.Stages, want) || len(cfg.HostKeys) != 1 || cfg.WSListenAddr != "" {
		t.Fatalf("got %+v", cfg)
	}
	env["JUMPBOX_WS_LISTEN_ADDR"] = "127.0.0.1:8080"
	if cfg, err := load(); err != nil || cfg.WSListenAddr != "127.0.0.1:8080" {
		t.Fatalf("websocket listener: %+v, %v", cfg, err)
	}

	// A stage without URL and token is disabled; a half-configured one is an error.
	delete(env, "JUMPBOX_STAGING_MCP_URL")
	env["JUMPBOX_PROD_LISTEN_ADDR"] = "127.0.0.1:2122"
	if cfg, err := load(); err != nil || len(cfg.Stages) != 1 || cfg.Stages[0].ListenAddr != "127.0.0.1:2122" {
		t.Fatalf("prod only: %+v, %v", cfg, err)
	}
	for _, k := range []string{"JUMPBOX_HOST_KEYS_PEM", "JUMPBOX_PROD_MCP_URL"} {
		saved := env[k]
		env[k] = ""
		if _, err := load(); err == nil {
			t.Errorf("missing %s: no error", k)
		}
		env[k] = saved
	}
	env["JUMPBOX_PROD_MCP_URL"] = "ftp://x"
	if _, err := load(); err == nil {
		t.Error("non-http MCP URL accepted")
	}
	env["JUMPBOX_PROD_MCP_URL"] = "https://mcp.example"

	files["/creds/host_keys"] = env["JUMPBOX_HOST_KEYS_PEM"]
	delete(env, "JUMPBOX_HOST_KEYS_PEM")
	env["JUMPBOX_HOST_KEYS_PEM_FILE"] = "/creds/host_keys"
	cfg, err = load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.HostKeys) != 1 {
		t.Fatalf("from files: got %+v", cfg)
	}

	if _, err := LoadConfig(func(string) string { return "" }, readFile); err == nil {
		t.Error("no stage: no error")
	}
}
