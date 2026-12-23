// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// fakeJB is a minimal jumpbox for the pod side: it accepts one pod key, takes the
// tcpip-forward for the pod name and lets the test open forwarded channels.
type fakeJB struct {
	t      *testing.T
	ln     net.Listener
	config *ssh.ServerConfig

	mu      sync.Mutex
	pod     *ssh.ServerConn
	regs    int
	podName string
}

func newFakeJB(t *testing.T, host, pod ssh.Signer) *fakeJB {
	t.Helper()
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) == string(pod.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	cfg.AddHostKey(host)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	jb := &fakeJB{t: t, ln: ln, config: cfg, podName: testPodName}
	t.Cleanup(func() { ln.Close() })
	go jb.serve()
	return jb
}

func (jb *fakeJB) addr() string { return jb.ln.Addr().String() }

func (jb *fakeJB) serve() {
	for {
		nc, err := jb.ln.Accept()
		if err != nil {
			return
		}
		go jb.handle(nc)
	}
}

func (jb *fakeJB) handle(nc net.Conn) {
	sconn, chans, reqs, err := ssh.NewServerConn(nc, jb.config)
	if err != nil {
		nc.Close()
		return
	}
	defer sconn.Close()
	go func() {
		for nc := range chans {
			nc.Reject(ssh.Prohibited, "pods may not open channels")
		}
	}()
	for req := range reqs {
		ok := false
		if req.Type == "tcpip-forward" {
			var m struct {
				Addr string
				Port uint32
			}
			if ssh.Unmarshal(req.Payload, &m) == nil && m.Addr == jb.podName && m.Port == 22 {
				jb.mu.Lock()
				jb.pod = sconn
				jb.regs++
				jb.mu.Unlock()
				ok = true
			}
		}
		if req.WantReply {
			req.Reply(ok, nil)
		}
	}
}

func (jb *fakeJB) registrations() int {
	jb.mu.Lock()
	defer jb.mu.Unlock()
	return jb.regs
}

// kick drops the registered pod connection, as a jumpbox restart would.
func (jb *fakeJB) kick() {
	jb.mu.Lock()
	defer jb.mu.Unlock()
	if jb.pod != nil {
		jb.pod.Close()
		jb.pod = nil
	}
}

// dial opens a forwarded-tcpip channel to the pod, like an agent's
// direct-tcpip through the real jumpbox.
func (jb *fakeJB) dial() net.Conn {
	jb.t.Helper()
	jb.mu.Lock()
	pod := jb.pod
	jb.mu.Unlock()
	if pod == nil {
		jb.t.Fatal("no pod registered")
	}
	ch, reqs, err := pod.OpenChannel("forwarded-tcpip", ssh.Marshal(struct {
		Addr     string
		Port     uint32
		OrigAddr string
		OrigPort uint32
	}{jb.podName, 22, "192.0.2.1", 40000}))
	if err != nil {
		jb.t.Fatal(err)
	}
	go ssh.DiscardRequests(reqs)
	return &chanConn{Channel: ch}
}

type chanConn struct{ ssh.Channel }

func (c *chanConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *chanConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *chanConn) SetDeadline(time.Time) error      { return nil }
func (c *chanConn) SetReadDeadline(time.Time) error  { return nil }
func (c *chanConn) SetWriteDeadline(time.Time) error { return nil }

// fakeAS records ready and pulse calls and answers with a settable status.
type fakeAS struct {
	*httptest.Server
	status atomic.Int32
	ready  atomic.Int32
	pulses atomic.Int32
}

func newFakeAS(t *testing.T) *fakeAS {
	as := &fakeAS{}
	as.status.Store(http.StatusOK)
	as.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer riscv_runner_pod_test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/runner/v1/ready":
			as.ready.Add(1)
		case "/runner/v1/pulse":
			as.pulses.Add(1)
		}
		w.WriteHeader(int(as.status.Load()))
		io.WriteString(w, `{"status":"ready"}`)
	}))
	t.Cleanup(as.Close)
	return as
}

// echoServer stands in for sshd.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().String()
}

func tunnelEnv(t *testing.T) (*testSecret, Config, *fakeJB, *fakeAS) {
	ts := newTestSecret(t, keyGens[0].gen)
	cfg := testConfig(t, ts.write(t))
	jb := newFakeJB(t, ts.jbSigner, ts.pod)
	as := newFakeAS(t)
	cfg.JBAddr = jb.addr()
	cfg.ASURL = as.URL
	cfg.SSHDAddr = echoServer(t)
	return ts, cfg, jb, as
}

func TestTunnelEndToEnd(t *testing.T) {
	_, cfg, jb, as := tunnelEnv(t)
	secrets, err := installSecrets(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	counters := &Counters{}
	tun := &Tunnel{Cfg: cfg, Secrets: secrets, API: newAPI(cfg, secrets.PodToken), Counters: counters}
	done := make(chan error, 1)
	go func() { done <- tun.Run(context.Background()) }()

	waitFor(t, func() bool { return as.ready.Load() == 1 })
	c := jb.dial()
	if _, err := io.WriteString(c, "hello"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("echo = %q, %v", buf, err)
	}
	c.Close()
	waitFor(t, func() bool { return counters.In.Load() == 5 && counters.Out.Load() == 5 })

	// A dropped tunnel reconnects and reports ready again.
	jb.kick()
	waitFor(t, func() bool { return jb.registrations() == 2 && as.ready.Load() == 2 })

	// 410 on ready ends the tunnel for good.
	as.status.Store(http.StatusGone)
	jb.kick()
	select {
	case err := <-done:
		if !errors.Is(err, ErrMachineGone) || exitCode(err) != 0 {
			t.Fatalf("Run = %v, want ErrMachineGone", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("tunnel kept running after 410")
	}
}

func TestTunnelReadyRetriesWithoutReconnecting(t *testing.T) {
	_, cfg, jb, as := tunnelEnv(t)
	as.status.Store(http.StatusServiceUnavailable)
	secrets, err := installSecrets(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	tun := &Tunnel{Cfg: cfg, Secrets: secrets, API: newAPI(cfg, secrets.PodToken), Counters: &Counters{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- tun.Run(ctx) }()

	waitFor(t, func() bool { return as.ready.Load() >= 3 })
	if n := jb.registrations(); n != 1 {
		t.Fatalf("%d registrations while ready was failing, want 1", n)
	}
	as.status.Store(http.StatusForbidden)
	select {
	case err := <-done:
		var ae *AuthError
		if !errors.As(err, &ae) || exitCode(err) != 1 {
			t.Fatalf("Run = %v, want AuthError", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("tunnel kept running after 403")
	}
	cancel()
}

func TestTunnelRejectsUnpinnedJumpbox(t *testing.T) {
	ts, cfg, _, as := tunnelEnv(t)
	_, impostor := testKey(t, keyGens[0].gen)
	jb := newFakeJB(t, impostor, ts.pod)
	cfg.JBAddr = jb.addr()
	secrets, err := installSecrets(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	tun := &Tunnel{Cfg: cfg, Secrets: secrets, API: newAPI(cfg, secrets.PodToken), Counters: &Counters{}}
	registered, err := tun.session(context.Background())
	if registered || err == nil || !strings.Contains(err.Error(), "not in jb_host_keys") {
		t.Fatalf("session = %v, %v; want a host key error", registered, err)
	}
	if jb.registrations() != 0 || as.ready.Load() != 0 {
		t.Fatal("pod registered with an unpinned jumpbox")
	}
}

func TestKeepaliveDetectsDeadJumpbox(t *testing.T) {
	_, cfg, jb, _ := tunnelEnv(t)
	secrets, err := installSecrets(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	// A JB that stops reading leaves keepalives unanswered without closing.
	stall := make(chan struct{})
	defer close(stall)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		defer nc.Close()
		sconn, chans, reqs, err := ssh.NewServerConn(nc, jb.config)
		if err != nil {
			return
		}
		go func() {
			for range chans {
			}
		}()
		req := <-reqs
		req.Reply(true, nil)
		<-stall
		sconn.Close()
	}()
	cfg.JBAddr = ln.Addr().String()
	tun := &Tunnel{Cfg: cfg, Secrets: secrets, API: readyFunc(func(context.Context) error { return nil }), Counters: &Counters{}}
	start := time.Now()
	registered, err := tun.session(context.Background())
	if !registered || !errors.Is(err, errKeepaliveTimeout) {
		t.Fatalf("session = %v, %v; want errKeepaliveTimeout", registered, err)
	}
	if d := time.Since(start); d < 3*cfg.KeepaliveInterval {
		t.Fatalf("gave up after %v, before 3 missed keepalives", d)
	}
}

type readyFunc func(context.Context) error

func (f readyFunc) Ready(ctx context.Context) error { return f(ctx) }

// TestRunWithRealSSHD drives run() end to end with OpenSSH sshd: an agent
// logs in through the fake jumpbox and runs a command.
func TestRunWithRealSSHD(t *testing.T) {
	const sshdPath = "/usr/sbin/sshd"
	if _, err := os.Stat(sshdPath); err != nil {
		t.Skip("no OpenSSH sshd at " + sshdPath)
	}
	ts, cfg, jb, as := tunnelEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.SSHDAddr = ln.Addr().String()
	ln.Close()
	cfg.SSHDPath = sshdPath
	cfg.PulseInterval = 50 * time.Millisecond
	// StrictModes rejects a state dir below a world-writable /tmp.
	home, err := os.MkdirTemp(os.Getenv("HOME"), ".rise-riscv-runner-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	cfg.StateDir = home + "/.rise-riscv-runner"

	// sshd does not inherit the image environment; run() must pass it on.
	wantPath := os.Getenv("PATH") + ":/opt/rvm-test/bin"
	t.Setenv("PATH", wantPath)

	ctx, cancel := context.WithCancel(context.Background())
	var runErr error
	finished := make(chan struct{})
	go func() {
		runErr = run(ctx, cfg)
		close(finished)
	}()
	// Wait for run() so its children do not outlive a failed test.
	t.Cleanup(func() {
		cancel()
		<-finished
	})
	waitFor(t, func() bool { return as.ready.Load() == 1 })

	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cc, chans, reqs, err := ssh.NewClientConn(jb.dial(), testPodName, &ssh.ClientConfig{
		User:            u.Username,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(ts.agent)},
		HostKeyCallback: ssh.FixedHostKey(ts.host.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, err := sess.CombinedOutput("echo hello from $(whoami); echo PATH=$PATH")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(string(out), "hello from "+u.Username+"\n") || !strings.Contains(string(out), "PATH="+wantPath+"\n") {
		t.Fatalf("output = %q", out)
	}
	client.Close()
	waitFor(t, func() bool { return as.pulses.Load() >= 1 })

	cancel()
	select {
	case <-finished:
		if runErr != nil {
			t.Fatalf("run = %v after SIGTERM-equivalent", runErr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run did not stop")
	}
}
