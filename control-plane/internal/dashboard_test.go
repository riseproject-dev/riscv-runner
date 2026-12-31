// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoadDashboardConfig(t *testing.T) {
	env := map[string]string{"POSTGRES_URL": "postgres://x", "K8S_KUBECONFIG": "kube", "PROD": "true"}
	cfg, err := LoadDashboardConfig(func(k string) string { return env[k] })
	if err != nil || cfg.K8sKubeYAML != "kube" || cfg.PostgresSchema != "prod" {
		t.Errorf("cfg = %+v err=%v", cfg, err)
	}
	_, err = LoadDashboardConfig(func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "POSTGRES_URL") || !strings.Contains(err.Error(), "K8S_KUBECONFIG") {
		t.Errorf("err = %v", err)
	}
}

func TestMCPConfigSelector(t *testing.T) {
	sel := NodeSelector{Board: BoardSpacemitK1, Provider: ProviderISCAS}
	if got := mcpConfigSelector(MCPMachineConfigFor(sel).Name); got != sel {
		t.Errorf("got %+v", got)
	}
	if got := mcpConfigSelector("scaleway-em-rv1"); got != (NodeSelector{Board: "scaleway-em-rv1"}) {
		t.Errorf("legacy = %+v", got)
	}
}

// TestDashboardDB_Postgres runs every dashboard query as the user of
// TEST_DASHBOARD_POSTGRES_URL, which should hold only the grants of
// website/docs/architecture/database.md. TEST_POSTGRES_URL writes the rows.
func TestDashboardDB_Postgres(t *testing.T) {
	owner, reader := os.Getenv("TEST_POSTGRES_URL"), os.Getenv("TEST_DASHBOARD_POSTGRES_URL")
	if owner == "" || reader == "" {
		t.Skip("TEST_POSTGRES_URL or TEST_DASHBOARD_POSTGRES_URL not set")
	}
	ctx := context.Background()
	cfg := Config{PostgresURL: owner}
	cfg.ApplyStage()
	pool, err := openPool(ctx, cfg, cfg.PostgresSchema, MCPSchema(cfg.PostgresSchema))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	now := time.Now().UTC().Truncate(time.Second)
	for _, q := range []string{
		`DELETE FROM jobs`, `DELETE FROM workers`,
		`DELETE FROM machines WHERE token_id = 'gh-70'`, `DELETE FROM tokens WHERE id = 'gh-70'`,
		`INSERT INTO jobs (job_id, provider, entity_id, entity_name, entity_type, repo_full_name, installation_id, k8s_selector, k8s_image, k8s_pod, status)
		 VALUES (1, 'github', 9, 'acme', 'Organization', 'acme/r', 7, '{}', 'img', 'ci-1', 'running')`,
		`INSERT INTO workers (pod_name, provider, entity_id, entity_name, entity_type, installation_id, k8s_selector, k8s_image, k8s_node, status, failure_info, created_at)
		 VALUES ('ci-1', 'github', 9, 'acme', 'Organization', 7, '{}', 'img', 'n1', 'running', NULL, now()),
		        ('ci-2', 'github', 9, 'acme', 'Organization', 7, '{}', 'img', 'n1', 'failed', '{"version":2,"reason":"runner_idle"}', now() - interval '2 hours')`,
		`INSERT INTO tokens (id, github_id, description) VALUES ('gh-70', 70, 'GitHub user alice')`,
		`INSERT INTO machines (pod_name, token_id, config, status, k8s_node, created_at, lease_deadline, hard_deadline)
		 VALUES ('dash-1', 'gh-70', 'iscas/spacemit-k1', 'ready', 'n1', now() - interval '1 hour', now(), now())`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mcp := &pgMCPDB{pool: pool}
	for name, age := range map[string]time.Duration{"refused-old": 48 * time.Hour, "refused-new": 0} {
		if err := mcp.InsertRefusal(ctx, name, "gh-70", "iscas/spacemit-k1", MCPFinishQuota, now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if err := mcp.PruneRefusals(ctx, now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := mcp.GetMachine(ctx, "refused-old"); ok || err != nil {
		t.Errorf("old refusal: ok=%v err=%v", ok, err)
	}
	if m, ok, err := mcp.GetMachine(ctx, "refused-new"); !ok || err != nil || *m.FinishReason != MCPFinishQuota || m.AgentKeyFP != "" {
		t.Errorf("new refusal: %+v ok=%v err=%v", m, ok, err)
	}

	cfg.PostgresURL = reader
	db, err := OpenDashboardDB(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if jobs, workers, err := db.GetActiveJobsAndWorkers(ctx); err != nil || len(jobs) != 1 || len(workers) != 1 {
		t.Errorf("active: %d %d %v", len(jobs), len(workers), err)
	}
	if _, n, err := db.GetAllJobs(ctx, "", "", 0, 10); err != nil || n != 1 {
		t.Errorf("jobs: %d %v", n, err)
	}
	if _, n, err := db.GetAllWorkers(ctx, "", "", 0, 10); err != nil || n != 2 {
		t.Errorf("workers: %d %v", n, err)
	}
	if _, err := db.GetWeeklyEntityUsage(ctx); err != nil {
		t.Errorf("weekly: %v", err)
	}
	if got, err := db.GetJobsByPods(ctx, []string{"ci-1", "x"}); err != nil || len(got) != 1 {
		t.Errorf("jobs by pods: %+v %v", got, err)
	}
	if got, err := db.GetWorkersByPods(ctx, []string{"ci-2"}); err != nil || len(got) != 1 {
		t.Errorf("workers by pods: %+v %v", got, err)
	}
	if got, err := db.GetWorkersByPods(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("workers by no pods: %+v %v", got, err)
	}
	got, err := db.GetMachinesByPods(ctx, []string{"dash-1"})
	if err != nil || len(got) != 1 || got[0].EntityName != "alice" || got[0].EntityID != 70 || got[0].K8sSelector.Provider != "iscas" {
		t.Errorf("machines by pods: %+v %v", got, err)
	}
	if got, err := db.GetActiveMachines(ctx); err != nil || len(got) == 0 {
		t.Errorf("active machines: %+v %v", got, err)
	}
	runs, err := db.GetNodeRuns(ctx, "n1", time.Unix(0, 0), 50)
	if err != nil || len(runs) != 3 || runs[0].PodName != "ci-1" || runs[1].EntityName != "alice" || *runs[2].Reason != "runner_idle" {
		t.Errorf("runs: %+v %v", runs, err)
	}
	if runs, err := db.GetNodeRuns(ctx, "n1", now.Add(-90*time.Minute), 1); err != nil || len(runs) != 1 {
		t.Errorf("limited runs: %+v %v", runs, err)
	}

	d := db.(*pgDashboardDB)
	for _, q := range []string{
		`UPDATE jobs SET status = 'failed'`, `DELETE FROM machines`, `SELECT pod_token_hash FROM machines`,
		`SELECT agent_public_key FROM machines`, `SELECT 1 FROM oauth_grants`, `SELECT 1 FROM installation_events`,
	} {
		if _, err := d.pool.Exec(ctx, q); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s: err = %v, want permission denied", q, err)
		}
	}
}
