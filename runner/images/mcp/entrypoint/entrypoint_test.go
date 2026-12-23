// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

const testPodName = "rise-riscv-runner-abc123xyz"

type keyGen struct {
	name string
	gen  func(t *testing.T) crypto.Signer
}

var keyGens = []keyGen{
	{"rsa", func(t *testing.T) crypto.Signer {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}},
	{"ed25519", func(t *testing.T) crypto.Signer {
		_, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}},
}

// testKey returns an OpenSSH PEM private key and its signer.
func testKey(t *testing.T, gen func(t *testing.T) crypto.Signer) ([]byte, ssh.Signer) {
	t.Helper()
	priv := gen(t)
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromSigner(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block), signer
}

func authorizedLine(pub ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

// testSecret is the content of a C4 Secret plus the signers behind it.
type testSecret struct {
	files    map[string][]byte
	pod      ssh.Signer
	host     ssh.Signer
	agent    ssh.Signer
	jbSigner ssh.Signer
}

func newTestSecret(t *testing.T, gen func(t *testing.T) crypto.Signer) *testSecret {
	t.Helper()
	podPEM, pod := testKey(t, gen)
	hostPEM, host := testKey(t, gen)
	_, agent := testKey(t, gen)
	_, jb := testKey(t, gen)
	_, jbNext := testKey(t, gen)
	return &testSecret{
		files: map[string][]byte{
			"pod_key":              podPEM,
			"pod_token":            []byte("riscv_runner_pod_test\n"),
			"sshd_host_key":        hostPEM,
			"agent_authorized_key": []byte(authorizedLine(agent.PublicKey()) + "\n"),
			"jb_host_keys":         []byte(authorizedLine(jbNext.PublicKey()) + "\n" + authorizedLine(jb.PublicKey()) + "\n"),
		},
		pod: pod, host: host, agent: agent, jbSigner: jb,
	}
}

func (s *testSecret) write(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, b := range s.files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o400); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// testConfig is a Config that needs neither root nor the real image.
func testConfig(t *testing.T, secretDir string) Config {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.PodName = testPodName
	cfg.SecretDir = secretDir
	cfg.StateDir = filepath.Join(t.TempDir(), ".rise-riscv-runner")
	cfg.Owner = u.Username
	cfg.Sudo = nil
	cfg.DockerdCmd = []string{"sleep", "3600"}
	cfg.DockerCheckCmd = []string{"true"}
	cfg.KeepaliveInterval = 50 * time.Millisecond
	cfg.HandshakeTimeout = 5 * time.Second
	cfg.Reconnect = Backoff{Min: 10 * time.Millisecond, Max: 50 * time.Millisecond, Jitter: 0.2}
	return cfg
}

func TestInstallSecretsAnyKeyType(t *testing.T) {
	for _, kg := range keyGens {
		t.Run(kg.name, func(t *testing.T) {
			ts := newTestSecret(t, kg.gen)
			cfg := testConfig(t, ts.write(t))
			s, err := installSecrets(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := s.PodSigner.PublicKey().Marshal(), ts.pod.PublicKey().Marshal(); string(got) != string(want) {
				t.Error("pod signer does not match pod_key")
			}
			if s.PodToken != "riscv_runner_pod_test" {
				t.Errorf("PodToken = %q", s.PodToken)
			}
			if len(s.JBHostKeys) != 2 {
				t.Errorf("got %d jumpbox host keys, want 2", len(s.JBHostKeys))
			}
			fi, err := os.Stat(cfg.StateDir)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o700 {
				t.Errorf("state dir mode = %v, want 0700", fi.Mode().Perm())
			}
			for _, name := range []string{"pod_key", "pod_token", "sshd_host_key", "authorized_keys", "jb_host_keys"} {
				fi, err := os.Stat(filepath.Join(cfg.StateDir, name))
				if err != nil {
					t.Fatal(err)
				}
				if fi.Mode().Perm() != 0o600 {
					t.Errorf("%s mode = %v, want 0600", name, fi.Mode().Perm())
				}
			}
		})
	}
}

func TestReadSecretsRejectsBadFiles(t *testing.T) {
	for _, tc := range []struct{ file, content string }{
		{"pod_key", "not a key"},
		{"sshd_host_key", ""},
		{"pod_token", "  \n"},
		{"pod_token", "two tokens"},
		{"jb_host_keys", "# only a comment\n"},
		{"jb_host_keys", "ssh-ed25519 garbage\n"},
		{"agent_authorized_key", "\n"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			ts := newTestSecret(t, keyGens[1].gen)
			ts.files[tc.file] = []byte(tc.content)
			cfg := testConfig(t, ts.write(t))
			_, err := installSecrets(context.Background(), cfg)
			if err == nil || !strings.Contains(err.Error(), tc.file) {
				t.Fatalf("err = %v, want one naming %s", err, tc.file)
			}
		})
	}
}

func TestParseAuthorizedKeysCorruptLine(t *testing.T) {
	_, k := testKey(t, keyGens[1].gen)
	good := authorizedLine(k.PublicKey())
	keys, err := parseAuthorizedKeys([]byte("# jb\n\n" + good + "\n"))
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys = %d, err = %v", len(keys), err)
	}
	if _, err := parseAuthorizedKeys([]byte(good + "\nnot-a-key\n")); err == nil {
		t.Fatal("a corrupt line was accepted")
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := map[string]string{
		"RISE_RISCV_RUNNER_POD_NAME":   "rise-riscv-runner-staging-abc123xyz",
		"RISE_RISCV_RUNNER_JB_ADDR":    "347b1616-6284-463c-a350-d4525a71a792.pub.instances.scw.cloud:22",
		"RISE_RISCV_RUNNER_AS_URL":     "https://mcp.example",
		"RISE_RISCV_RUNNER_SECRET_DIR": "/etc/rise-riscv-runner/secret",
		"HOME":                         "/home/runner",
	}
	cfg, err := configFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StateDir != "/home/runner/.rise-riscv-runner" || cfg.SSHDAddr != "127.0.0.1:2222" {
		t.Errorf("cfg = %+v", cfg)
	}

	env["RISE_RISCV_RUNNER_POD_NAME"] = "Rise-Riscv-Runner-abc123xyz"
	env["RISE_RISCV_RUNNER_AS_URL"] = "mcp.example"
	_, err = configFromEnv(func(k string) string { return env[k] })
	if err == nil || !strings.Contains(err.Error(), "POD_NAME") || !strings.Contains(err.Error(), "AS_URL") {
		t.Fatalf("err = %v, want both POD_NAME and AS_URL reported", err)
	}
}

func TestBackoff(t *testing.T) {
	b := Backoff{Min: time.Second, Max: 30 * time.Second, Jitter: 0.2, rand: func() float64 { return 0.5 }}
	var got []time.Duration
	for range 7 {
		got = append(got, b.Next())
	}
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30}
	for i := range want {
		if got[i] != want[i]*time.Second {
			t.Fatalf("delays = %v, want %v seconds", got, want)
		}
	}
	b.Reset()
	if d := b.Next(); d != time.Second {
		t.Fatalf("after Reset, Next = %v, want 1s", d)
	}

	lo := Backoff{Min: time.Second, Max: time.Second, Jitter: 0.2, rand: func() float64 { return 0 }}
	hi := Backoff{Min: time.Second, Max: time.Second, Jitter: 0.2, rand: func() float64 { return 1 }}
	if d := lo.Next(); d != 800*time.Millisecond {
		t.Errorf("lowest jitter = %v, want 800ms", d)
	}
	if d := hi.Next(); d != 1200*time.Millisecond {
		t.Errorf("highest jitter = %v, want 1.2s", d)
	}
}

func TestPulseGate(t *testing.T) {
	c := &Counters{}
	g := &pulseGate{c: c}
	if _, _, ok := g.take(); ok {
		t.Fatal("pulse with no traffic")
	}
	c.In.Add(10)
	c.Out.Add(3)
	if in, out, ok := g.take(); !ok || in != 10 || out != 3 {
		t.Fatalf("take = %d, %d, %v", in, out, ok)
	}
	if _, _, ok := g.take(); ok {
		t.Fatal("pulse repeated without new traffic")
	}
	c.Out.Add(1)
	if in, out, ok := g.take(); !ok || in != 0 || out != 1 {
		t.Fatalf("take = %d, %d, %v", in, out, ok)
	}
}

type fakePulser struct {
	mu    sync.Mutex
	calls [][2]int64
	err   error
}

func (f *fakePulser) Pulse(_ context.Context, in, out int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, [2]int64{in, out})
	return f.err
}

func (f *fakePulser) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func TestRunPulse(t *testing.T) {
	c := &Counters{}
	p := &fakePulser{err: errors.New("503")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runPulse(ctx, 5*time.Millisecond, c, p) }()

	time.Sleep(50 * time.Millisecond)
	if n := p.count(); n != 0 {
		t.Fatalf("%d pulses without traffic", n)
	}
	c.In.Add(5)
	waitFor(t, func() bool { return p.count() == 1 })
	// The failed pulse is dropped, not retried with the same bytes.
	time.Sleep(50 * time.Millisecond)
	if n := p.count(); n != 1 {
		t.Fatalf("%d pulses, want 1", n)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runPulse = %v after cancel", err)
	}

	p = &fakePulser{err: ErrMachineGone}
	c.Out.Add(1)
	if err := runPulse(context.Background(), 5*time.Millisecond, c, p); !errors.Is(err, ErrMachineGone) {
		t.Fatalf("runPulse = %v, want ErrMachineGone", err)
	}
}

func TestAPIStatusMapping(t *testing.T) {
	var status atomic.Int32
	var last atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		last.Store([]any{r.URL.Path, r.Header.Get("Authorization"), body})
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()
	api := &API{BaseURL: srv.URL, Token: "riscv_runner_pod_x", PodName: testPodName, Client: srv.Client()}

	for _, tc := range []struct {
		status int
		fatal  bool
		exit   int
	}{
		{200, false, 0},
		{410, true, 0},
		{401, true, 1},
		{403, true, 1},
		{500, false, 1},
		{503, false, 1},
	} {
		status.Store(int32(tc.status))
		err := api.Ready(context.Background())
		if (err == nil) != (tc.status == 200) {
			t.Errorf("%d: err = %v", tc.status, err)
		}
		if isFatal(err) != tc.fatal {
			t.Errorf("%d: isFatal = %v, want %v", tc.status, isFatal(err), tc.fatal)
		}
		if got := exitCode(err); got != tc.exit {
			t.Errorf("%d: exitCode = %d, want %d", tc.status, got, tc.exit)
		}
	}

	status.Store(200)
	if err := api.Pulse(context.Background(), 7, 9); err != nil {
		t.Fatal(err)
	}
	got := last.Load().([]any)
	body := got[2].(map[string]any)
	if got[0] != "/runner/v1/pulse" || got[1] != "Bearer riscv_runner_pod_x" ||
		body["pod_name"] != testPodName || body["bytes_in"] != 7.0 || body["bytes_out"] != 9.0 {
		t.Fatalf("request = %v", got)
	}
}

func TestSSHDConfig(t *testing.T) {
	cfg := testConfig(t, "")
	cfg.Owner = "runner"
	cfg.StateDir = "/home/runner/.rise-riscv-runner"
	s := &Secrets{HostKeyPath: cfg.StateDir + "/sshd_host_key", AuthorizedKeysPath: cfg.StateDir + "/authorized_keys"}
	env := sessionEnv([]string{
		"PATH=/home/runner/.local/bin:/usr/bin", "HOME=/home/runner", "RISE_RISCV_RUNNER_AS_URL=x",
		"JAVA_HOME=/usr/lib/jvm/x/", "BAD=has\"quote", "EMPTY=",
	})
	conf, err := sshdConfig(cfg, s, env)
	if err != nil {
		t.Fatal(err)
	}
	want := `Port 2222
ListenAddress 127.0.0.1
HostKey /home/runner/.rise-riscv-runner/sshd_host_key
AuthorizedKeysFile /home/runner/.rise-riscv-runner/authorized_keys
PidFile /home/runner/.rise-riscv-runner/sshd.pid
UsePAM no
PasswordAuthentication no
KbdInteractiveAuthentication no
AllowUsers runner
Subsystem sftp internal-sftp
SetEnv "EMPTY=" "JAVA_HOME=/usr/lib/jvm/x/" "PATH=/home/runner/.local/bin:/usr/bin"
`
	if conf != want {
		t.Fatalf("sshd_config:\n%s\nwant:\n%s", conf, want)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 10s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
