// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs must run before newTestEnv: the MCP handler keeps the default
// logger it was built with.
func captureLogs(t *testing.T, level slog.Level) *lockedBuffer {
	t.Helper()
	prev := slog.Default()
	buf := &lockedBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

func wantLogs(t *testing.T, logs string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(logs, want) {
			t.Errorf("no log line containing %q in:\n%s", want, logs)
		}
	}
}

func TestLogs_Lifecycle(t *testing.T) {
	logs := captureLogs(t, slog.LevelInfo)
	e := newTestEnv(t)
	e.bootPods(t)
	cs := e.client(t, placeholderToken, nil)

	var out AllocateOutput
	if code := call(t, cs, "allocate", map[string]any{"config": "scaleway/scaleway-em-rv1"}, &out); code != "" {
		t.Fatalf("allocate: %s", code)
	}
	spec, _ := e.kube.ProvisionedMCPRunner(out.MachineID)
	podToken := string(spec.Secret[internal.MCPSecretPodToken])
	if resp := e.postJSON(t, "/runner/v1/pulse", podToken, map[string]any{"pod_name": out.MachineID}); resp.StatusCode != http.StatusOK {
		t.Fatalf("pulse: %d", resp.StatusCode)
	}
	minutes := 30
	call(t, cs, "keepalive", KeepaliveInput{MachineID: out.MachineID, Minutes: &minutes}, nil)
	if code := call(t, cs, "allocate", map[string]any{"config": "nope"}, nil); code != codeUnknownConfig {
		t.Fatalf("allocate nope: %s", code)
	}
	call(t, cs, "release", MachineInput{MachineID: out.MachineID}, nil)
	if err := e.app.reapOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	got := logs.String()
	wantLogs(t, got,
		`msg="MCP request" method=server/discover token_id=placeholder`,
		"user_agent=",
		`msg="Machine reserved" machine.pod_name=`+out.MachineID,
		`msg="Machine pod created"`,
		`msg="Machine ready"`,
		`msg="Machine allocated"`,
		`msg="Tool call" tool=allocate token_id=placeholder config=scaleway/scaleway-em-rv1`,
		`msg="Tool call" tool=keepalive token_id=placeholder machine_id=`+out.MachineID+` minutes=30`,
		`msg="Tool call refused" tool=allocate token_id=placeholder config=nope`,
		"code=unknown_config",
		`msg="Machine finished"`,
		"reason=released",
		`msg="Fleet status" machines=0 pods=0 lookups=0 lookups_denied=0 pulses=1 scaleway/scaleway-em-rv1.free=4 scaleway/scaleway-em-rv1.total=4`,
	)
	for name, secret := range map[string]string{
		"agent token": placeholderToken,
		"pod token":   podToken,
		"private key": "PRIVATE KEY",
		"agent key":   strings.Fields(out.Connection.PublicKey)[1],
	} {
		if strings.Contains(got, secret) {
			t.Errorf("%s leaked into the logs", name)
		}
	}
}

func TestLogs_Rejections(t *testing.T) {
	logs := captureLogs(t, slog.LevelInfo)
	e := newTestEnv(t)

	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/mcp", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer wrong-token")
	req.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	e.postJSON(t, "/runner/v1/pulse", "wrong-pod-token", map[string]any{"pod_name": "x"})
	e.lookup(t, e.jbKey, ssh.KeyAlgoRSASHA256, "prod", time.Now(), lookupRequest{Fingerprints: []string{"SHA256:x"}})
	e.lookup(t, e.jbKey, ssh.KeyAlgoRSASHA256, e.app.Config.Stage(), time.Now().Add(-time.Hour), lookupRequest{Fingerprints: []string{"SHA256:x"}})

	got := logs.String()
	wantLogs(t, got,
		`msg="Agent token rejected" token_fp=`+tokenFingerprint("wrong-token"),
		"remote=203.0.113.7",
		`msg="HTTP request" method=POST path=/mcp status=401`,
		`msg="Unknown pod token on runner API" path=/runner/v1/pulse`,
		`msg="Key lookup rejected" reason="no signature from a key in MCP_JB_HOST_KEYS for this stage"`,
		`msg="Key lookup rejected" reason="timestamp off by 1h0m`,
	)
	if strings.Contains(got, "wrong-token") || strings.Contains(got, "wrong-pod-token") {
		t.Errorf("bearer token leaked into the logs:\n%s", got)
	}
	if strings.Contains(got, "path=/health") {
		t.Errorf("health checks must stay out of INFO logs")
	}
}

func TestAccessLog_Levels(t *testing.T) {
	logs := captureLogs(t, slog.LevelDebug)
	h := withAccessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/boom":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "/silent":
		default:
			w.Write([]byte("ok"))
		}
	}))
	for _, path := range []string{"/health", "/boom", "/silent"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}
	wantLogs(t, logs.String(),
		`level=DEBUG msg="HTTP request" method=GET path=/health status=200`,
		`level=ERROR msg="HTTP request" method=GET path=/boom status=500`,
		`level=DEBUG msg="HTTP request" method=GET path=/silent status=200`,
		"bytes=2",
	)
}
