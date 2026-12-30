// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// TestProvisionMCPRunner_Shape checks the MCP pod spec: the shared runner shape, the
// MCP labels and env, and the Secret owned by the pod.
func TestProvisionMCPRunner_Shape(t *testing.T) {
	cs := fake.NewSimpleClientset()
	k := NewK8sClientFromInterface(cs)
	spec := MCPRunnerSpec{
		RunnerSpec: RunnerSpec{
			Name:       "riscv-runner-mcp-abcdefghi",
			Image:      "img-mcp",
			PullPolicy: PullIfNotPresent,
			Selector:   NodeSelector{Board: BoardScalewayEMRV1, Provider: ProviderScaleway},
		},
		HardDeadline: time.Now().Add(time.Hour),
		JBAddr:       "jumpbox.example:22",
		ASURL:        "https://as.example",
		Secret:       map[string][]byte{MCPSecretPodToken: []byte("riscv_runner_pod_x")},
	}
	if err := k.ProvisionMCPRunner(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	p := fakePod(t, k, spec.Name)
	for key, want := range map[string]string{
		"app": "rise-riscv-runner", LabelWorkload: WorkloadMCP,
		LabelBoard: BoardScalewayEMRV1, LabelProvider: ProviderScaleway,
	} {
		if p.Labels[key] != want {
			t.Errorf("label %s=%q want %q", key, p.Labels[key], want)
		}
	}
	if _, ok := p.Labels["riseproject.dev/entity_id"]; ok {
		t.Error("MCP pod carries a CI entity label")
	}
	if !p.Spec.HostNetwork || p.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Error("shared shape not applied")
	}
	if d := *p.Spec.ActiveDeadlineSeconds; d < 3590 || d > 3600 {
		t.Errorf("activeDeadlineSeconds=%d want ~3600", d)
	}
	if g := p.Spec.TerminationGracePeriodSeconds; g == nil || *g != 10 {
		t.Errorf("terminationGracePeriodSeconds=%v want 10", g)
	}
	c := p.Spec.Containers[0]
	if c.Resources.Limits.Name("ephemeral-storage", "").String() != "90Gi" {
		t.Error("missing ephemeral-storage on scaleway-em-rv1")
	}
	mustHaveEnv(t, c.Env, "RISE_RISCV_RUNNER_JB_ADDR", "jumpbox.example:22")
	mustHaveEnv(t, c.Env, "RISE_RISCV_RUNNER_AS_URL", "https://as.example")
	mustHaveEnv(t, c.Env, "RISE_RISCV_RUNNER_SECRET_DIR", MCPSecretDir)
	for _, e := range c.Env {
		if e.Name == "RISE_RISCV_RUNNER_POD_NAME" && (e.ValueFrom == nil || e.ValueFrom.FieldRef.FieldPath != "metadata.name") {
			t.Error("pod name must come from the downward API")
		}
		if e.Name == "RUNNER_JITCONFIG" {
			t.Error("MCP pod carries CI env")
		}
	}
	var mounted bool
	for _, m := range c.VolumeMounts {
		if m.MountPath == MCPSecretDir && m.ReadOnly {
			mounted = true
		}
	}
	if !mounted {
		t.Error("secret not mounted read-only")
	}
	for _, v := range p.Spec.Volumes {
		if v.Secret != nil && (v.Secret.SecretName != spec.Name || *v.Secret.DefaultMode != 0o400) {
			t.Errorf("secret volume %+v", v.Secret)
		}
	}

	s, err := cs.CoreV1().Secrets("default").Get(context.Background(), spec.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.OwnerReferences) != 1 || s.OwnerReferences[0].Kind != "Pod" || s.OwnerReferences[0].Name != spec.Name {
		t.Errorf("owner refs %+v", s.OwnerReferences)
	}
	if string(s.Data[MCPSecretPodToken]) != "riscv_runner_pod_x" {
		t.Error("secret data not stored")
	}

	if err := k.ProvisionMCPRunner(context.Background(), spec); !errors.Is(err, ErrPodExists) {
		t.Errorf("second create err=%v want ErrPodExists", err)
	}
}

// TestMCPDB_Postgres runs the MCP queries against a real server, which
// pgxmock cannot check (types, enum casts). It needs
// the mcp-staging DDL from website/docs/architecture/database.md
// applied to TEST_POSTGRES_URL.
func TestMCPDB_Postgres(t *testing.T) {
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL not set")
	}
	ctx := context.Background()
	cfg := Config{PostgresURL: url}
	cfg.ApplyStage()
	dbi, err := OpenMCPDB(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer dbi.Close()
	db := dbi.(*pgMCPDB)

	for _, q := range []string{
		`DELETE FROM oauth_clients`,
		`DELETE FROM machines`,
		`DELETE FROM tokens WHERE id <> 'placeholder'`,
		`UPDATE tokens SET max_machines = 2 WHERE id = 'placeholder'`,
	} {
		if _, err := db.pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	h := sha256.Sum256([]byte("0000000000000000000000000000000000000000000000000000000000000000"))
	tok, ok, err := db.GetTokenByHash(ctx, h[:])
	if err != nil || !ok || tok.ID != "placeholder" || tok.MaxLifetime != 8*time.Hour || tok.MaxMachines != 2 {
		t.Fatalf("placeholder token = %+v ok=%v err=%v", tok, ok, err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	machine := func(name, suffix string) MCPMachine {
		return MCPMachine{
			PodName: name, TokenID: "placeholder", Config: "scaleway-em-rv1",
			AgentKeyFP: "SHA256:agent" + suffix, AgentPublicKey: "ssh-rsa A" + suffix,
			PodKeyFP: "SHA256:pod" + suffix, PodTokenHash: []byte("pod" + suffix),
			HostPublicKey: "ssh-rsa H" + suffix, CreatedAt: now,
			LeaseDeadline: now.Add(15 * time.Minute), HardDeadline: now.Add(time.Hour),
		}
	}

	if err := db.InsertMachine(ctx, machine("m1", "1")); err != nil {
		t.Fatalf("insert m1: %v", err)
	}
	if err := db.InsertMachine(ctx, machine("m1", "x")); !errors.Is(err, ErrDuplicatePodName) {
		t.Errorf("duplicate insert: %v", err)
	}
	if err := db.InsertMachine(ctx, machine("m2", "2")); err != nil {
		t.Fatalf("insert m2: %v", err)
	}
	if err := db.InsertMachine(ctx, machine("m3", "3")); !errors.Is(err, ErrMCPQuotaExceeded) {
		t.Errorf("third insert: %v want quota", err)
	}
	if n, err := db.CountActiveMachines(ctx, "placeholder"); err != nil || n != 2 {
		t.Errorf("count = %d, %v", n, err)
	}

	m, err := db.MarkReady(ctx, "m1", now.Add(time.Second))
	if err != nil || m.Status != MCPMachineReady || m.ReadyAt == nil || m.TunnelSeenAt == nil {
		t.Fatalf("ready = %+v %v", m, err)
	}
	m, err = db.RenewLease(ctx, "m1", now.Add(2*time.Hour), true, now.Add(2*time.Second))
	if err != nil || !m.LeaseDeadline.Equal(now.Add(time.Hour)) || !m.TunnelSeenAt.Equal(now.Add(2*time.Second)) {
		t.Errorf("renew capped = %+v %v", m, err)
	}
	m, err = db.RenewLease(ctx, "m1", now.Add(time.Minute), false, now)
	if err != nil || !m.LeaseDeadline.Equal(now.Add(time.Hour)) || !m.TunnelSeenAt.Equal(now.Add(2*time.Second)) {
		t.Errorf("renew must not shorten or touch tunnel: %+v %v", m, err)
	}
	if err := db.SetMachineNode(ctx, "m1", "node-1"); err != nil {
		t.Fatal(err)
	}

	keys, err := db.LookupKeys(ctx, []string{"SHA256:agent1", "SHA256:pod2", "SHA256:nope"})
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys["SHA256:agent1"] != (MCPKeyBinding{MCPKeyRoleAgent, "m1"}) ||
		keys["SHA256:pod2"] != (MCPKeyBinding{MCPKeyRolePod, "m2"}) {
		t.Errorf("lookup = %v", keys)
	}

	err = db.WithClaimedMachines(ctx, func(ctx context.Context, ms []MCPMachine) error {
		if len(ms) != 2 {
			t.Errorf("claimed %d machines", len(ms))
		}
		_, err := db.FinishMachine(ctx, "m2", MCPMachineFailed, MCPFinishNoCapacity, now)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishMachine(ctx, "m2", MCPMachineFinished, MCPFinishReleased, now); !errors.Is(err, ErrMCPMachineNotActive) {
		t.Errorf("finish twice: %v", err)
	}
	if _, err := db.MarkReady(ctx, "m2", now); !errors.Is(err, ErrMCPMachineNotActive) {
		t.Errorf("ready on ended: %v", err)
	}
	got, ok, err := db.GetMachineByPodTokenHash(ctx, []byte("pod2"))
	if err != nil || !ok || got.Status != MCPMachineFailed || *got.FinishReason != MCPFinishNoCapacity || got.FinishedAt == nil {
		t.Errorf("m2 = %+v %v", got, err)
	}
	if keys, _ := db.LookupKeys(ctx, []string{"SHA256:pod2"}); len(keys) != 0 {
		t.Errorf("ended machine still resolves: %v", keys)
	}
	got, _, _ = db.GetMachine(ctx, "m1")
	if got.K8sNode == nil || *got.K8sNode != "node-1" {
		t.Errorf("k8s_node = %v", got.K8sNode)
	}
	active, err := db.ListActiveMachines(ctx, "placeholder")
	if err != nil || len(active) != 1 || active[0].PodName != "m1" {
		t.Errorf("active = %+v %v", active, err)
	}
	names, err := db.ListActivePodNames(ctx)
	if err != nil || len(names) != 1 || !names["m1"] {
		t.Errorf("names = %v %v", names, err)
	}

	if len(tok.Configs) != 0 {
		t.Errorf("placeholder grants = %v", tok.Configs)
	}
	if _, err := db.pool.Exec(ctx, `INSERT INTO tokens (id, github_id, description, max_machines, max_lifetime, configs)
		VALUES ('gh-alice', 42, 'alice', 3, '1 hour', '{spacemit-k3}')`); err != nil {
		t.Fatal(err)
	}
	alice, err := db.EnsureGitHubToken(ctx, 42, "renamed")
	if err != nil || alice.ID != "gh-alice" || alice.Description != "alice" || alice.MaxMachines != 3 ||
		alice.MaxLifetime != time.Hour || len(alice.Configs) != 1 || alice.Configs[0] != "spacemit-k3" {
		t.Fatalf("existing github token = %+v err=%v", alice, err)
	}
	for range 2 {
		bob, err := db.EnsureGitHubToken(ctx, 43, "bob")
		if err != nil || bob.ID != "gh-43" || bob.Description != "GitHub user bob" || bob.Disabled || len(bob.Configs) != 0 ||
			bob.MaxMachines != MCPDefaultMaxMachines || bob.MaxLifetime != MCPDefaultMaxLifetime {
			t.Fatalf("new github token = %+v err=%v", bob, err)
		}
	}

	client := MCPOAuthClient{ID: "c1", Name: "agent", RedirectURIs: []string{"http://localhost/cb", "http://127.0.0.1/cb"}, CreatedAt: now}
	if err := db.InsertOAuthClient(ctx, client); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := db.GetOAuthClient(ctx, "c1"); err != nil || !ok || got.Name != "agent" || len(got.RedirectURIs) != 2 || !got.CreatedAt.Equal(now) {
		t.Fatalf("client = %+v ok=%v err=%v", got, ok, err)
	}
	if _, ok, err := db.GetOAuthClient(ctx, "nope"); ok || err != nil {
		t.Errorf("unknown client: ok=%v err=%v", ok, err)
	}

	req := MCPOAuthRequest{
		StateHash: []byte("state"), BrowserHash: []byte("browser"), ClientID: "c1", RedirectURI: "http://localhost:1/cb",
		ClientState: "cs", CodeChallenge: "cc", ExpiresAt: now.Add(10 * time.Minute),
	}
	if err := db.InsertOAuthRequest(ctx, req); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.SetOAuthRequestCode(ctx, req.StateHash, []byte("code"), now.Add(time.Minute), now); ok || err != nil {
		t.Errorf("code before user: ok=%v err=%v", ok, err)
	}
	if got, ok, err := db.GetOAuthRequest(ctx, req.StateHash, now); err != nil || !ok || got.TokenID != "" || got.ClientState != "cs" || string(got.BrowserHash) != "browser" {
		t.Fatalf("request = %+v ok=%v err=%v", got, ok, err)
	}
	if _, ok, _ := db.GetOAuthRequest(ctx, req.StateHash, now.Add(11*time.Minute)); ok {
		t.Error("expired request returned")
	}
	if ok, err := db.SetOAuthRequestUser(ctx, req.StateHash, "gh-alice", "alice", now); !ok || err != nil {
		t.Fatalf("set user: ok=%v err=%v", ok, err)
	}
	if ok, _ := db.SetOAuthRequestUser(ctx, req.StateHash, "placeholder", "mallory", now); ok {
		t.Error("user replaced")
	}
	if ok, err := db.SetOAuthRequestCode(ctx, req.StateHash, []byte("code"), now.Add(time.Minute), now); !ok || err != nil {
		t.Fatalf("set code: ok=%v err=%v", ok, err)
	}
	if _, ok, _ := db.GetOAuthRequest(ctx, req.StateHash, now); ok {
		t.Error("request with a code still pending")
	}
	taken, ok, err := db.TakeOAuthRequestByCode(ctx, []byte("code"), now)
	if err != nil || !ok || taken.TokenID != "gh-alice" || taken.GitHubLogin != "alice" || taken.CodeChallenge != "cc" {
		t.Fatalf("take = %+v ok=%v err=%v", taken, ok, err)
	}
	if _, ok, err := db.TakeOAuthRequestByCode(ctx, []byte("code"), now); ok || err != nil {
		t.Errorf("code redeemed twice: ok=%v err=%v", ok, err)
	}

	grant := MCPOAuthGrant{
		TokenID: "gh-alice", ClientID: "c1", AccessHash: []byte("a1"), AccessExpiresAt: now.Add(time.Hour),
		RefreshHash: []byte("r1"), RefreshExpiresAt: now.Add(24 * time.Hour),
	}
	if err := db.InsertOAuthGrant(ctx, grant, now); err != nil {
		t.Fatal(err)
	}
	gt, expires, ok, err := db.GetTokenByAccessHash(ctx, []byte("a1"))
	if err != nil || !ok || gt.ID != "gh-alice" || !expires.Equal(now.Add(time.Hour)) {
		t.Fatalf("access token = %+v %v ok=%v err=%v", gt, expires, ok, err)
	}
	next := grant
	next.AccessHash, next.RefreshHash = []byte("a2"), []byte("r2")
	other := next
	other.ClientID = "c2"
	if ok, err := db.RotateOAuthGrant(ctx, []byte("r1"), other, now); ok || err != nil {
		t.Errorf("rotation by another client: ok=%v err=%v", ok, err)
	}
	if ok, err := db.RotateOAuthGrant(ctx, []byte("r1"), next, now); !ok || err != nil {
		t.Fatalf("rotate: ok=%v err=%v", ok, err)
	}
	if ok, _ := db.RotateOAuthGrant(ctx, []byte("r1"), next, now); ok {
		t.Error("old refresh token rotated again")
	}
	if _, _, ok, _ := db.GetTokenByAccessHash(ctx, []byte("a1")); ok {
		t.Error("old access token still resolves")
	}

	if _, err := db.pool.Exec(ctx, `UPDATE tokens SET disabled = true WHERE id = 'gh-alice'`); err != nil {
		t.Fatal(err)
	}
	if gt, _, ok, err := db.GetTokenByAccessHash(ctx, []byte("a2")); err != nil || !ok || !gt.Disabled {
		t.Errorf("disabled user: %+v ok=%v err=%v", gt, ok, err)
	}
	if ok, _ := db.RotateOAuthGrant(ctx, []byte("r2"), next, now); ok {
		t.Error("rotation for a disabled user")
	}
	if err := db.InsertOAuthGrant(ctx, grant, now); err == nil {
		t.Error("grant for a disabled user")
	}

	if err := db.InsertOAuthRequest(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := db.PruneOAuth(ctx, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := db.GetOAuthClient(ctx, "c1"); !ok {
		t.Fatal("client in use pruned")
	}
	if err := db.DeleteOAuthRequest(ctx, req.StateHash); err != nil {
		t.Fatal(err)
	}
	if err := db.PruneOAuth(ctx, now.Add(25*time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := db.GetOAuthClient(ctx, "c1"); !ok {
		t.Fatal("recent client pruned")
	}
	if err := db.PruneOAuth(ctx, now.Add(25*time.Hour), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := db.GetOAuthClient(ctx, "c1"); ok {
		t.Error("idle client kept")
	}
}
