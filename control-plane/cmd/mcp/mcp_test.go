// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/crypto/ssh"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
	"github.com/riseproject-dev/riscv-runner/control-plane/internal/testutil"
)

const (
	placeholderToken = "0000000000000000000000000000000000000000000000000000000000000000"
	otherToken       = "riscv_runner_agent_other"
)

var (
	testSel   = internal.NodeSelector{Board: internal.BoardScalewayEMRV1, Provider: internal.ProviderScaleway}
	testK3Sel = internal.NodeSelector{Board: internal.BoardSpacemitK3, Provider: internal.ProviderRISE}
)

type testEnv struct {
	app  *App
	db   *testutil.FakeMCPDB
	kube *testutil.FakeKube
	srv  *httptest.Server
	// jbKey is the jumpbox host key.
	jbKey ssh.Signer
}

func testHostSigner(t *testing.T) ssh.Signer {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func testHostKey(t *testing.T) string {
	t.Helper()
	return authorizedKey(testHostSigner(t).PublicKey())
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	db := testutil.NewFakeMCPDB()
	for i, tok := range []string{placeholderToken, otherToken, "disabled"} {
		id := int64(10 + i)
		row := internal.MCPToken{ID: []string{"placeholder", "other", "disabled"}[i], GitHubID: id, Disabled: tok == "disabled"}
		db.TokensByGitHubID[id] = row
		db.OAuthGrants = append(db.OAuthGrants, internal.MCPOAuthGrant{
			TokenID: row.ID, AccessHash: hashToken(tok), AccessExpiresAt: time.Now().Add(time.Hour),
		})
	}
	kube := testutil.NewFakeKube()
	kube.SlotsByPool[testSel.Key()] = 4
	kube.SlotsByPool[testK3Sel.Key()] = 1
	jbKey := testHostSigner(t)

	base := internal.Config{Prod: false}
	base.ApplyStage()
	cfg := Config{
		Config:     base,
		KeyType:    "rsa-2048",
		JBHostKeys: []string{authorizedKey(jbKey.PublicKey())},
		JBHost:     "jumpbox.example",
		JBPort:     22,
		PublicURL:  "https://as.example",
		UserConfigs: []internal.MCPUserConfig{
			{UserID: 1, MaxMachines: 3, Boards: []internal.NodeSelector{testK3Sel}},
			{UserID: 10, Boards: []internal.NodeSelector{testK3Sel}},
			{UserID: 11, Boards: []internal.NodeSelector{testK3Sel}},
			{MaxMachines: 2, MaxLifetime: 8 * time.Hour, Boards: []internal.NodeSelector{testSel}},
		},
	}
	cfg.RunnerImage = cfg.DefaultRunnerImage()
	app := NewApp(cfg, db, kube, fakeLogin{users: map[string]Identity{
		"alice-code":    {ID: 1, Login: "alice"},
		"bob-code":      {ID: 2, Login: "bob"},
		"disabled-code": {ID: 3, Login: "gone"},
	}})
	db.TokensByGitHubID[3] = internal.MCPToken{ID: "gh-3", Disabled: true}
	app.Workflows = &fakeWorkflows{}
	app.ReadyWait = 2 * time.Second
	app.ReadyPoll = 10 * time.Millisecond
	app.ProgressEvery = 50 * time.Millisecond
	srv := httptest.NewServer(app.Routes())
	t.Cleanup(srv.Close)
	return &testEnv{app: app, db: db, kube: kube, srv: srv, jbKey: jbKey}
}

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func (e *testEnv) client(t *testing.T, token string, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, opts)
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             e.srv.URL + "/mcp",
		HTTPClient:           &http.Client{Transport: bearerTransport{token}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// call runs a tool and decodes its structuredContent into out. It returns
// the tool error code, or "" on success.
func call(t *testing.T, cs *mcp.ClientSession, tool string, args any, out any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		var e struct {
			Error toolError `json:"error"`
		}
		if err := json.Unmarshal(raw, &e); err != nil || e.Error.Code == "" {
			t.Fatalf("%s: error result without structured error: %s", tool, raw)
		}
		return e.Error.Code
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s: decode %s: %v", tool, raw, err)
		}
	}
	return ""
}

func (e *testEnv) postJSON(t *testing.T, path, token string, body any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// lookup posts a key lookup signed like the jumpbox does.
func (e *testEnv) lookup(t *testing.T, key ssh.Signer, algo, stage string, at time.Time, body any, alsoSignedBy ...ssh.Signer) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	ts := strconv.FormatInt(at.Unix(), 10)
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/jb/v1/lookup", bytes.NewReader(b))
	req.Header.Set("X-Jumpbox-Timestamp", ts)
	for _, k := range append(alsoSignedBy, key) {
		sig, err := k.(ssh.AlgorithmSigner).SignWithAlgorithm(rand.Reader, lookupSigningInput(stage, ts, b), algo)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Add("X-Jumpbox-Signature", base64.StdEncoding.EncodeToString(ssh.Marshal(sig)))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// bootPods plays the pod side: once a pod is created it calls /ready with
// the token from its secret, like rise-riscv-runner-entrypoint.
func (e *testEnv) bootPods(t *testing.T) {
	t.Helper()
	e.kube.OnProvisionMCPRunner = func(spec internal.MCPRunnerSpec) error {
		go func() {
			time.Sleep(20 * time.Millisecond)
			tok := string(spec.Secret[internal.MCPSecretPodToken])
			b, _ := json.Marshal(map[string]string{"pod_name": spec.Name})
			req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/runner/v1/ready", bytes.NewReader(b))
			req.Header.Set("Authorization", "Bearer "+tok)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
		return nil
	}
}

func TestMCP_RejectsBadToken(t *testing.T) {
	e := newTestEnv(t)
	for _, tok := range []string{"", "nope", "disabled"} {
		req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/mcp", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("token %q: status %d want 401", tok, resp.StatusCode)
		}
	}
}

func TestMCP_ListConfigs(t *testing.T) {
	e := newTestEnv(t)
	cs := e.client(t, placeholderToken, nil)
	var out ListConfigsOutput
	if code := call(t, cs, "list_configs", map[string]any{}, &out); code != "" {
		t.Fatalf("code %s", code)
	}
	// The token has a grant for the restricted config.
	if len(out.Configs) != 2 || out.Configs[0].Name != "scaleway/scaleway-em-rv1" || out.Configs[0].Free != 4 || out.Configs[0].Total != 4 ||
		out.Configs[1].Name != "rise/spacemit-k3" {
		t.Errorf("configs = %+v", out.Configs)
	}
}

func TestMCP_AllocateLifecycle(t *testing.T) {
	e := newTestEnv(t)
	e.bootPods(t)
	var progress sync.WaitGroup
	progress.Add(1)
	var once sync.Once
	cs := e.client(t, placeholderToken, &mcp.ClientOptions{
		ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) {
			once.Do(progress.Done)
		},
	})

	params := &mcp.CallToolParams{Name: "allocate", Arguments: map[string]any{"config": "scaleway/scaleway-em-rv1"}}
	params.SetProgressToken("p1")
	res, err := cs.CallTool(context.Background(), params)
	if err != nil || res.IsError {
		t.Fatalf("allocate: err=%v res=%+v", err, res)
	}
	progress.Wait()
	raw, _ := json.Marshal(res.StructuredContent)
	var out AllocateOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Status != "ready" || out.ReadyAt == nil || out.Connection == nil {
		t.Fatalf("allocate output = %s", raw)
	}
	if !e.app.Config.OwnsPodName(internal.WorkloadMCP, out.MachineID) || !strings.HasPrefix(out.MachineID, "riscv-runner-mcp-staging-") {
		t.Errorf("machine_id %q", out.MachineID)
	}

	// The connection must match what the pod was given.
	spec, ok := e.kube.ProvisionedMCPRunner(out.MachineID)
	if !ok {
		t.Fatal("no pod created")
	}
	if spec.Selector != testSel || spec.JBAddr != "jumpbox.example:22" || spec.ASURL != "https://as.example" ||
		spec.PullPolicy != internal.PullIfNotPresent {
		t.Errorf("pod spec = %+v", spec)
	}
	conn := out.Connection
	if got := strings.TrimSpace(string(spec.Secret[internal.MCPSecretAgentAuthorizedKey])); got != conn.PublicKey {
		t.Errorf("agent key in secret %q, connection %q", got, conn.PublicKey)
	}
	signer, err := ssh.ParsePrivateKey([]byte(conn.PrivateKey))
	if err != nil {
		t.Fatalf("private key: %v", err)
	}
	if authorizedKey(signer.PublicKey()) != conn.PublicKey {
		t.Error("private key does not match public key")
	}
	hostSigner, err := ssh.ParsePrivateKey(spec.Secret[internal.MCPSecretSSHDHostKey])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conn.KnownHosts, out.MachineID+" "+authorizedKey(hostSigner.PublicKey())+"\n") {
		t.Errorf("known_hosts lacks pod host key:\n%s", conn.KnownHosts)
	}
	if !strings.Contains(conn.KnownHosts, "jumpbox.example "+e.app.Config.JBHostKeys[0]+"\n") {
		t.Errorf("known_hosts lacks jumpbox key:\n%s", conn.KnownHosts)
	}

	m := e.db.Machine(out.MachineID)
	if m.AgentKeyFP != ssh.FingerprintSHA256(signer.PublicKey()) || m.TokenID != "placeholder" {
		t.Errorf("row = %+v", m)
	}

	// Another tenant cannot see or touch the machine.
	other := e.client(t, otherToken, nil)
	for _, tool := range []string{"status", "keepalive", "release"} {
		if code := call(t, other, tool, map[string]any{"machine_id": out.MachineID}, nil); code != codeNotFound {
			t.Errorf("other tenant %s: code %q want not_found", tool, code)
		}
	}
	var otherList ListMachinesOutput
	call(t, other, "list_machines", map[string]any{}, &otherList)
	if len(otherList.Machines) != 0 {
		t.Errorf("other tenant sees %v", otherList.Machines)
	}

	var ka Machine
	if code := call(t, cs, "keepalive", map[string]any{"machine_id": out.MachineID, "minutes": 60}, &ka); code != "" {
		t.Fatalf("keepalive: %s", code)
	}
	lease, _ := time.Parse(time.RFC3339, ka.LeaseDeadline)
	if d := time.Until(lease); d < 59*time.Minute || d > 61*time.Minute {
		t.Errorf("keepalive(60) lease in %v", d)
	}
	var st Machine
	call(t, cs, "status", map[string]any{"machine_id": out.MachineID}, &st)
	if st.LeaseDeadline != ka.LeaseDeadline {
		t.Errorf("status shortened lease %s -> %s", ka.LeaseDeadline, st.LeaseDeadline)
	}
	// The input schema bounds minutes to 15..60.
	res, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "keepalive",
		Arguments: map[string]any{"machine_id": out.MachineID, "minutes": 5}})
	if err != nil || !res.IsError {
		t.Errorf("keepalive(5) accepted: err=%v res=%+v", err, res)
	}

	var list ListMachinesOutput
	call(t, cs, "list_machines", map[string]any{}, &list)
	if len(list.Machines) != 1 || list.Machines[0].MachineID != out.MachineID {
		t.Errorf("list_machines = %+v", list.Machines)
	}

	var rel Machine
	call(t, cs, "release", map[string]any{"machine_id": out.MachineID}, &rel)
	if rel.Status != "finished" || rel.FinishReason == nil || *rel.FinishReason != "released" {
		t.Errorf("release = %+v", rel)
	}
	if d := e.kube.Deleted(); len(d) != 1 || d[0] != out.MachineID {
		t.Errorf("deleted pods %v", d)
	}
	var rel2 Machine
	call(t, cs, "release", map[string]any{"machine_id": out.MachineID}, &rel2)
	if !reflect.DeepEqual(rel2, rel) {
		t.Errorf("second release changed the machine: %+v vs %+v", rel2, rel)
	}
	if code := call(t, cs, "keepalive", map[string]any{"machine_id": out.MachineID}, nil); code != codeMachineEnded {
		t.Errorf("keepalive on released: %q", code)
	}
	call(t, cs, "list_machines", map[string]any{}, &list)
	if len(list.Machines) != 0 {
		t.Errorf("list_machines after release = %+v", list.Machines)
	}
}

func TestMCP_AllocateErrors(t *testing.T) {
	e := newTestEnv(t)
	cs := e.client(t, placeholderToken, nil)
	if code := call(t, cs, "allocate", map[string]any{"config": "nope"}, nil); code != codeUnknownConfig {
		t.Errorf("unknown config: %q", code)
	}
	e.kube.SlotsByPool[testSel.Key()] = 0
	if code := call(t, cs, "allocate", map[string]any{"config": "scaleway/scaleway-em-rv1"}, nil); code != codeNoCapacity {
		t.Errorf("no capacity: %q", code)
	}
	if got := e.refusals(); len(got) != 1 || got[0] != internal.MCPFinishNoCapacity {
		t.Errorf("refusals = %v", got)
	}
	if code := call(t, cs, "status", map[string]any{"machine_id": "bogus"}, nil); code != codeNotFound {
		t.Errorf("bogus id: %q", code)
	}
}

func TestMCP_AllocateTimesOutProvisioning(t *testing.T) {
	e := newTestEnv(t)
	e.app.ReadyWait = 100 * time.Millisecond
	cs := e.client(t, placeholderToken, nil)
	var out AllocateOutput
	if code := call(t, cs, "allocate", map[string]any{"config": "scaleway/scaleway-em-rv1"}, &out); code != "" {
		t.Fatalf("allocate: %s", code)
	}
	if out.Status != "provisioning" || out.Connection == nil || out.Connection.PrivateKey == "" {
		t.Errorf("timed-out allocate must still return the connection: %+v", out)
	}
}

func TestMCP_Quota(t *testing.T) {
	e := newTestEnv(t)
	e.app.ReadyWait = 10 * time.Millisecond
	cs := e.client(t, placeholderToken, nil)
	for i := range 2 {
		if code := call(t, cs, "allocate", map[string]any{"config": "scaleway/scaleway-em-rv1"}, nil); code != "" {
			t.Fatalf("allocate %d: %s", i, code)
		}
	}
	if code := call(t, cs, "allocate", map[string]any{"config": "scaleway/scaleway-em-rv1"}, nil); code != codeQuotaExceeded {
		t.Errorf("third allocate: %q want quota_exceeded", code)
	}
	if got := e.refusals(); len(got) != 1 || got[0] != internal.MCPFinishQuota {
		t.Errorf("refusals = %v", got)
	}
}

// refusals lists the reasons of the machines that never had keys.
func (e *testEnv) refusals() []internal.MCPFinishReason {
	var out []internal.MCPFinishReason
	for _, m := range e.db.Machines {
		if m.AgentKeyFP == "" && m.Status == internal.MCPMachineFailed {
			out = append(out, *m.FinishReason)
		}
	}
	return out
}

func TestMCP_NameCollisionRetries(t *testing.T) {
	e := newTestEnv(t)
	e.app.ReadyWait = 10 * time.Millisecond
	tries := 0
	e.db.OnInsertMachine = func(m internal.MCPMachine) error {
		tries++
		if tries < 3 {
			return internal.ErrDuplicatePodName
		}
		return nil
	}
	cs := e.client(t, placeholderToken, nil)
	if code := call(t, cs, "allocate", map[string]any{"config": "scaleway/scaleway-em-rv1"}, nil); code != "" {
		t.Fatalf("allocate: %s", code)
	}
	if tries != 3 {
		t.Errorf("tries = %d want 3", tries)
	}
}

func TestMCP_AllocatePodFailedWhileProvisioning(t *testing.T) {
	e := newTestEnv(t)
	e.kube.OnProvisionMCPRunner = func(spec internal.MCPRunnerSpec) error {
		go func() {
			time.Sleep(20 * time.Millisecond)
			e.db.FinishMachine(context.Background(), spec.Name, internal.MCPMachineFailed, internal.MCPFinishNoCapacity, time.Now())
		}()
		return nil
	}
	cs := e.client(t, placeholderToken, nil)
	if code := call(t, cs, "allocate", map[string]any{"config": "scaleway/scaleway-em-rv1"}, nil); code != codeNoCapacity {
		t.Errorf("code %q want no_capacity", code)
	}
}

// --- Jumpbox key lookup ---

func TestLookup_Contract(t *testing.T) {
	e := newTestEnv(t)
	e.db.PutMachine(internal.MCPMachine{PodName: "riscv-runner-mcp-staging-aaaaaaaaa", Status: internal.MCPMachineReady,
		AgentKeyFP: "SHA256:agent", PodKeyFP: "SHA256:pod"})
	e.db.PutMachine(internal.MCPMachine{PodName: "riscv-runner-mcp-staging-bbbbbbbbb", Status: internal.MCPMachineFinished,
		AgentKeyFP: "SHA256:gone", PodKeyFP: "SHA256:gonepod"})

	const algo = ssh.KeyAlgoRSASHA256
	now := time.Now()
	one := lookupRequest{Fingerprints: []string{"SHA256:agent"}}
	if resp := e.postJSON(t, "/jb/v1/lookup", "", one); resp.StatusCode != 401 {
		t.Errorf("unsigned: %d", resp.StatusCode)
	}
	if resp := e.lookup(t, testHostSigner(t), algo, "staging", now, one); resp.StatusCode != 401 {
		t.Errorf("unknown key: %d", resp.StatusCode)
	}
	if resp := e.lookup(t, e.jbKey, algo, "staging", now, one, testHostSigner(t)); resp.StatusCode != 200 {
		t.Errorf("unknown and known keys: %d", resp.StatusCode)
	}
	if resp := e.lookup(t, e.jbKey, ssh.KeyAlgoRSA, "staging", now, one); resp.StatusCode != 401 {
		t.Errorf("SHA-1 signature: %d", resp.StatusCode)
	}
	if resp := e.lookup(t, e.jbKey, algo, "prod", now, one); resp.StatusCode != 401 {
		t.Errorf("other stage: %d", resp.StatusCode)
	}
	for _, d := range []time.Duration{-2 * maxLookupClockSkew, 2 * maxLookupClockSkew} {
		if resp := e.lookup(t, e.jbKey, algo, "staging", now.Add(d), one); resp.StatusCode != 401 {
			t.Errorf("timestamp off by %s: %d", d, resp.StatusCode)
		}
	}
	if resp := e.lookup(t, e.jbKey, algo, "staging", now, lookupRequest{}); resp.StatusCode != 400 {
		t.Errorf("empty list: %d", resp.StatusCode)
	}
	if resp := e.lookup(t, e.jbKey, algo, "staging", now, lookupRequest{Fingerprints: make([]string, 257)}); resp.StatusCode != 400 {
		t.Errorf("257 entries: %d", resp.StatusCode)
	}

	resp := e.lookup(t, e.jbKey, algo, "staging", now, lookupRequest{
		Fingerprints: []string{"SHA256:agent", "SHA256:pod", "SHA256:gone", "SHA256:unknown"},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var got map[string]map[string]map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]string{
		"SHA256:agent": {"role": "agent", "pod_name": "riscv-runner-mcp-staging-aaaaaaaaa"},
		"SHA256:pod":   {"role": "pod", "pod_name": "riscv-runner-mcp-staging-aaaaaaaaa"},
	}
	if len(got["keys"]) != len(want) {
		t.Fatalf("keys = %v", got["keys"])
	}
	for fp, w := range want {
		if g := got["keys"][fp]; g["role"] != w["role"] || g["pod_name"] != w["pod_name"] {
			t.Errorf("%s = %v want %v", fp, g, w)
		}
	}
}

// --- Pod readiness API ---

func TestRunnerAPI_Contract(t *testing.T) {
	e := newTestEnv(t)
	now := time.Now().UTC()
	name := "riscv-runner-mcp-staging-ccccccccc"
	e.db.PutMachine(internal.MCPMachine{PodName: name, Status: internal.MCPMachineProvisioning,
		PodTokenHash: hashToken("riscv_runner_pod_x"), CreatedAt: now,
		LeaseDeadline: now.Add(time.Minute), HardDeadline: now.Add(time.Hour)})
	e.db.PutMachine(internal.MCPMachine{PodName: "riscv-runner-mcp-staging-ddddddddd", Status: internal.MCPMachineFailed,
		PodTokenHash: hashToken("riscv_runner_pod_dead")})

	cases := []struct {
		path, token, pod string
		want             int
	}{
		{"/runner/v1/ready", "", name, 401},
		{"/runner/v1/ready", "riscv_runner_pod_unknown", name, 401},
		{"/runner/v1/ready", "riscv_runner_pod_x", "riscv-runner-mcp-staging-zzzzzzzzz", 403},
		{"/runner/v1/pulse", "riscv_runner_pod_dead", "riscv-runner-mcp-staging-ddddddddd", 410},
		{"/runner/v1/ready", "riscv_runner_pod_dead", "riscv-runner-mcp-staging-ddddddddd", 410},
	}
	for _, c := range cases {
		if resp := e.postJSON(t, c.path, c.token, map[string]string{"pod_name": c.pod}); resp.StatusCode != c.want {
			t.Errorf("%s token=%q pod=%s: %d want %d", c.path, c.token, c.pod, resp.StatusCode, c.want)
		}
	}

	for range 2 { // ready is idempotent
		resp := e.postJSON(t, "/runner/v1/ready", "riscv_runner_pod_x", map[string]string{"pod_name": name})
		if resp.StatusCode != 200 {
			t.Fatalf("ready: %d", resp.StatusCode)
		}
		var body runnerResponse
		json.NewDecoder(resp.Body).Decode(&body)
		if body.Status != "ready" || body.HardDeadline != formatTime(now.Add(time.Hour)) {
			t.Errorf("ready body = %+v", body)
		}
	}
	m := e.db.Machine(name)
	if m.Status != internal.MCPMachineReady || m.ReadyAt == nil || m.TunnelSeenAt == nil {
		t.Errorf("after ready: %+v", m)
	}

	resp := e.postJSON(t, "/runner/v1/pulse", "riscv_runner_pod_x", map[string]any{"pod_name": name, "bytes_in": 10, "bytes_out": 20})
	if resp.StatusCode != 200 {
		t.Fatalf("pulse: %d", resp.StatusCode)
	}
	if got := e.db.Machine(name).LeaseDeadline; got.Sub(now) < 14*time.Minute {
		t.Errorf("pulse did not renew lease: %v", got)
	}
}

// --- lease arithmetic ---

func TestRenewedLease(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	min := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	cases := []struct {
		name               string
		lease, hard, until time.Time
		want               time.Time
	}{
		{"extends", min(5), min(480), min(15), min(15)},
		{"never shortens", min(60), min(480), min(15), min(60)},
		{"capped by hard deadline", min(5), min(10), min(15), min(10)},
		{"past hard deadline stays", min(10), min(10), min(60), min(10)},
	}
	for _, c := range cases {
		if got := internal.MCPRenewedLease(c.lease, c.hard, c.until); !got.Equal(c.want) {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// --- config ---

func TestLoadConfig(t *testing.T) {
	hostKey := testHostKey(t)
	env := map[string]string{
		"MCP_GITHUB_CLIENT_ID":     "Iv23x",
		"MCP_GITHUB_CLIENT_SECRET": "s3cret",
		"MCP_GITHUB_PRIVATE_KEY":   testRSAKeyPEM(),
		"POSTGRES_URL":             "postgres://x",
		"K8S_KUBECONFIG":           "k",
		"MCP_JB_HOST_KEYS":         hostKey + " comment\n\n# old key\n",
		"MCP_PUBLIC_URL":           "https://as.example/",
		"PROD":                     "true",
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.KeyType != "rsa-4096" || cfg.JBAddr() != internal.MCPJumpboxHost+":2022" || cfg.PublicURL != "https://as.example" ||
		internal.MCPSchema(cfg.PostgresSchema) != "mcp-prod" || cfg.PodPrefix(internal.WorkloadMCP) != "riscv-runner-mcp-" ||
		cfg.RunnerImage != "ghcr.io/riseproject-dev/riscv-runner/mcp/ubuntu-24.04:prod" {
		t.Errorf("cfg = %+v", cfg)
	}
	if len(cfg.JBHostKeys) != 1 || cfg.JBHostKeys[0] != hostKey {
		t.Errorf("host keys = %q", cfg.JBHostKeys)
	}

	env["PROD"] = "false"
	if cfg, err := LoadConfig(func(k string) string { return env[k] }); err != nil || cfg.JBAddr() != internal.MCPJumpboxHost+":2222" {
		t.Errorf("staging JB addr = %q, %v", cfg.JBAddr(), err)
	}
	env["MCP_JB_ADDR"], env["MCP_JB_PORT"] = "jb.example", "2200"
	cfg, err = LoadConfig(func(k string) string { return env[k] })
	if err != nil || cfg.JBAddr() != "jb.example:2200" || cfg.JBWSURL() != "wss://jb.example/ssh/staging" {
		t.Errorf("explicit JB addr = %q, %q, %v", cfg.JBAddr(), cfg.JBWSURL(), err)
	}
	delete(env, "MCP_JB_ADDR")
	delete(env, "MCP_JB_PORT")
	env["PROD"] = "true"

	if cfg.GitHubClientID != "Iv23x" || cfg.GitHubClientSecret != "s3cret" || len(cfg.OAuthRedirectURIs) == 0 {
		t.Errorf("sign-in config = %+v", cfg)
	}
	for _, k := range []string{"MCP_GITHUB_CLIENT_ID", "MCP_GITHUB_CLIENT_SECRET", "MCP_GITHUB_PRIVATE_KEY"} {
		bad := map[string]string{}
		for kk, vv := range env {
			bad[kk] = vv
		}
		delete(bad, k)
		if _, err := LoadConfig(func(k string) string { return bad[k] }); err == nil {
			t.Errorf("config without %s accepted", k)
		}
	}

	for k, v := range map[string]string{
		"MCP_SSH_KEY_TYPE":       "dsa",
		"MCP_JB_HOST_KEYS":       "not a key",
		"MCP_JB_ADDR":            "jb.example:2022",
		"MCP_JB_PORT":            "0",
		"MCP_PUBLIC_URL":         "http://as.example",
		"MCP_GITHUB_PRIVATE_KEY": "not a key",
	} {
		bad := map[string]string{}
		for kk, vv := range env {
			bad[kk] = vv
		}
		bad[k] = v
		if _, err := LoadConfig(func(k string) string { return bad[k] }); err == nil {
			t.Errorf("%s=%q accepted", k, v)
		}
	}
	if _, err := LoadConfig(func(string) string { return "" }); err == nil {
		t.Error("empty env accepted")
	}
}

// --- keys and connection ---

func TestNewKeyPair_Types(t *testing.T) {
	for _, kt := range []string{"rsa-2048", "rsa-3072"} {
		kp, err := newKeyPair(kt)
		if err != nil {
			t.Fatalf("%s: %v", kt, err)
		}
		s, err := ssh.ParsePrivateKey(kp.PrivatePEM)
		if err != nil {
			t.Fatalf("%s: parse: %v", kt, err)
		}
		if ssh.FingerprintSHA256(s.PublicKey()) != kp.Fingerprint || !strings.HasPrefix(kp.Fingerprint, "SHA256:") {
			t.Errorf("%s: fingerprint mismatch", kt)
		}
		if strings.Contains(kp.Authorized, "\n") || !strings.HasPrefix(kp.Authorized, s.PublicKey().Type()+" ") {
			t.Errorf("%s: authorized line %q", kt, kp.Authorized)
		}
	}
	for _, kt := range []string{"rsa-1024", "rsa-x", "dsa"} {
		if err := validateKeyType(kt); err == nil {
			t.Errorf("%s accepted", kt)
		}
	}
}

func TestBearerToken(t *testing.T) {
	tok, hash, err := newBearerToken(podTokenPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "riscv_runner_pod_") || len(tok) != len("riscv_runner_pod_")+43 {
		t.Errorf("token %q", tok)
	}
	if !bytes.Equal(hash, hashToken(tok)) || len(hash) != 32 {
		t.Error("hash mismatch")
	}
}

func TestBuildConnection_NonDefaultPort(t *testing.T) {
	kp, err := newKeyPair("rsa-2048")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{JBHost: "jb.example", JBPort: 2222, JBHostKeys: []string{"ssh-rsa AAAA"}}
	c := buildConnection(cfg, "riscv-runner-mcp-abcdefghi", kp, "ssh-rsa BBBB")
	if !strings.HasPrefix(c.KnownHosts, "[jb.example]:2222 ssh-rsa AAAA\n") {
		t.Errorf("known_hosts %q", c.KnownHosts)
	}
	if !strings.Contains(c.SSHConfig, "-p 2222 -W %h:%p jump@jb.example") {
		t.Errorf("ssh_config %q", c.SSHConfig)
	}
	c = buildConnection(Config{JBHost: "jb.example", JBPort: 22}, "riscv-runner-mcp-abcdefghi", kp, "ssh-rsa BBBB")
	want := `Host riscv-runner-mcp-abcdefghi
  User runner
  IdentityFile ~/.ssh/riscv-runner-mcp-abcdefghi
  IdentitiesOnly yes
  UserKnownHostsFile ~/.ssh/rise-riscv-runner_known_hosts
  StrictHostKeyChecking yes
  ServerAliveInterval 60
  ProxyCommand ssh -i ~/.ssh/riscv-runner-mcp-abcdefghi -o IdentitiesOnly=yes -o UserKnownHostsFile=~/.ssh/rise-riscv-runner_known_hosts -o StrictHostKeyChecking=yes -W %h:%p jump@jb.example
`
	if c.SSHConfig != want {
		t.Errorf("ssh_config:\n%s\nwant:\n%s", c.SSHConfig, want)
	}
}

func TestBuildConnection_WebSocket(t *testing.T) {
	kp, err := newKeyPair("rsa-2048")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{JBHost: "jb.example", JBPort: 2222}
	c := buildConnection(cfg, "riscv-runner-mcp-abcdefghi", kp, "ssh-rsa BBBB")
	want := " -p 2222 -o 'ProxyCommand=websocat --binary - wss://jb.example/ssh/staging' -W %h:%p jump@jb.example\n"
	if !strings.HasSuffix(c.SSHConfigWebSocket, want) {
		t.Errorf("ssh_config_websocket %q", c.SSHConfigWebSocket)
	}
	if strings.Contains(c.SSHConfig, "websocat") || !strings.Contains(c.Instruction, "ssh_config_websocket") {
		t.Errorf("ssh_config %q, instructions %q", c.SSHConfig, c.Instruction)
	}
}
