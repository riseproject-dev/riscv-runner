// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
	"github.com/riseproject-dev/riscv-runner/control-plane/internal/testutil"
)

var testNow = time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)

func dashTestApp() (*App, *testutil.FakeDashboardDB, *testutil.FakeKube) {
	db, kube := testutil.NewFakeDashboardDB(), testutil.NewFakeKube()
	return &App{DB: db, K8s: kube, Now: func() time.Time { return testNow }}, db, kube
}

func ago(d time.Duration) time.Time { return testNow.Add(-d) }

func ptrTo[T any](v T) *T { return &v }

func get(t *testing.T, a *App, path string, wantCode int) string {
	t.Helper()
	w := httptest.NewRecorder()
	a.Routes().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if w.Code != wantCode {
		t.Fatalf("%s: status=%d body=%q", path, w.Code, w.Body.String())
	}
	return w.Body.String()
}

func readyNode(name string) internal.Node {
	return internal.Node{Name: name, Arch: "riscv64", Board: "spacemit-k1", Provider: "iscas", Kernel: "6.6.63",
		Ready: true, ReadySince: ptrTo(ago(48 * time.Hour)), Slots: 1}
}

func TestBuildRunner_States(t *testing.T) {
	node := func(edit func(*internal.Node)) internal.Node {
		n := readyNode("n")
		if edit != nil {
			edit(&n)
		}
		return n
	}
	ci := &internal.Pod{Name: "p", Workload: internal.WorkloadCI, Phase: "Running", CreationTime: ago(time.Minute)}
	mcp := &internal.Pod{Name: "p", Workload: internal.WorkloadMCP, Phase: "Running", CreationTime: ago(time.Hour)}
	machine := func(status string, traffic time.Duration) *internal.DashboardMachine {
		return &internal.DashboardMachine{Status: status, CreatedAt: ago(time.Hour), ReadyAt: ptrTo(ago(59 * time.Minute)),
			LastTrafficAt: ptrTo(ago(traffic)), FinishedAt: ptrTo(ago(time.Second))}
	}
	unreachable := node(func(n *internal.Node) {
		n.Ready = false
		n.Taints = []internal.NodeTaint{{Key: "node.kubernetes.io/unreachable"}}
	})
	for _, c := range []struct {
		name            string
		node            internal.Node
		pod             *internal.Pod
		w               *internal.Worker
		j               *internal.Job
		m               *internal.DashboardMachine
		workload, state string
		since           time.Duration
	}{
		{name: "free", node: node(nil), state: stateFree, since: -1},
		{name: "cordoned", node: node(func(n *internal.Node) { n.Cordoned = true }), state: stateCordoned, since: -1},
		{name: "no provider", node: node(func(n *internal.Node) { n.Provider = "" }), state: stateNotLabelled, since: -1},
		{name: "not ready", node: node(func(n *internal.Node) { n.Ready = false }), state: stateNotReady, since: 48 * time.Hour},
		{name: "no device plugin", node: node(func(n *internal.Node) { n.Slots = 0 }), state: stateNotReady, since: -1},
		{name: "unreachable keeps workload", node: unreachable, pod: ci, workload: "ci", state: stateUnreachable, since: 48 * time.Hour},
		{name: "ci starting", node: node(nil), pod: ci, w: &internal.Worker{Status: "running"}, workload: "ci", state: stateStarting, since: time.Minute},
		{name: "ci legacy pod", node: node(nil), pod: &internal.Pod{Name: "p", CreationTime: ago(time.Minute)}, workload: "ci", state: stateStarting, since: time.Minute},
		{name: "ci running", node: node(nil), pod: ci, j: &internal.Job{Status: "running", JobStartedAt: ptrTo(ago(30 * time.Second))}, workload: "ci", state: stateRunning, since: 30 * time.Second},
		{name: "ci job done", node: node(nil), pod: ci, j: &internal.Job{Status: "completed", JobCompletedAt: ptrTo(ago(5 * time.Second))}, workload: "ci", state: stateFinishing, since: 5 * time.Second},
		{name: "ci worker failed", node: node(nil), pod: ci, w: &internal.Worker{Status: "failed", CompletedAt: ptrTo(ago(5 * time.Second))}, workload: "ci", state: stateFinishing, since: 5 * time.Second},
		{name: "mcp starting", node: node(nil), pod: mcp, m: machine("provisioning", 0), workload: "mcp", state: stateStarting, since: time.Hour},
		{name: "mcp running", node: node(nil), pod: mcp, m: machine("ready", time.Minute), workload: "mcp", state: stateRunning, since: 59 * time.Minute},
		{name: "mcp idle", node: node(nil), pod: mcp, m: machine("ready", 9*time.Minute), workload: "mcp", state: stateIdle, since: 9 * time.Minute},
		{name: "mcp ended", node: node(nil), pod: mcp, m: machine("finished", 0), workload: "mcp", state: stateFinishing, since: time.Second},
		{name: "mcp no row", node: node(nil), pod: mcp, workload: "mcp", state: stateFinishing, since: -1},
	} {
		r := buildRunner(c.node, c.pod, c.w, c.j, c.m, testNow)
		var workload string
		if r.Workload != nil {
			workload = *r.Workload
		}
		if workload != c.workload || r.State != c.state {
			t.Errorf("%s: got %q %q", c.name, workload, r.State)
		}
		if (c.since < 0) != (r.StateSince == nil) || (r.StateSince != nil && testNow.Sub(*r.StateSince) != c.since) {
			t.Errorf("%s: since = %v", c.name, r.StateSince)
		}
	}
}

// fleetApp has one node of each kind and a control plane node.
func fleetApp() (*App, *testutil.FakeDashboardDB, *testutil.FakeKube) {
	app, db, kube := dashTestApp()
	for _, name := range []string{"k1-001", "k1-002", "k1-003"} {
		kube.NodesByName[name] = readyNode(name)
	}
	down := readyNode("k1-009")
	down.Ready = false
	kube.NodesByName["k1-009"] = down
	draining := kube.NodesByName["k1-002"]
	draining.Cordoned = true
	kube.NodesByName["k1-002"] = draining
	kube.NodesByName["control-plane"] = internal.Node{Name: "control-plane", Arch: "amd64", Ready: true}

	kube.PodsByName["ci-a"] = internal.Pod{Name: "ci-a", Workload: "ci", Phase: "Running", NodeName: "k1-001", CreationTime: ago(13 * time.Minute)}
	kube.PodsByName["ci-old"] = internal.Pod{Name: "ci-old", Workload: "ci", Phase: "Succeeded", NodeName: "k1-003", CreationTime: ago(time.Hour)}
	kube.PodsByName["mcp-a"] = internal.Pod{Name: "mcp-a", Workload: "mcp", Phase: "Running", NodeName: "k1-002", CreationTime: ago(time.Hour)}
	kube.EventsByPod["ci-a"] = []internal.PodEvent{{Type: "Normal", Reason: "Started", Message: "<b>go</b>", LastSeen: ptrTo(ago(time.Minute))}}

	sel := internal.NodeSelector{Board: "spacemit-k1", Provider: "iscas"}
	db.Workers = []internal.Worker{{PodName: "ci-a", EntityID: 1, EntityName: "acme", Status: "running", JobLabels: []byte(`["x"]`),
		K8sSelector: sel, K8sNode: ptrTo("k1-001"), CreatedAt: ago(13 * time.Minute)}}
	db.Jobs = []internal.Job{{JobID: 123, EntityID: 1, EntityName: "acme", RepoFullName: "acme/foo", Status: "running", K8sPod: ptrTo("ci-a"),
		JobLabels: []byte(`["x"]`), K8sSelector: sel, JobName: ptrTo("build"), HTMLURL: ptrTo("https://gh.example/1"),
		CreatedAt: ago(14 * time.Minute), JobStartedAt: ptrTo(ago(12 * time.Minute))}}
	db.Machines = []internal.DashboardMachine{{PodName: "mcp-a", EntityID: 1, EntityName: "acme", K8sSelector: sel, K8sNode: ptrTo("k1-002"),
		Status: "ready", CreatedAt: ago(time.Hour), ReadyAt: ptrTo(ago(59 * time.Minute)), LastTrafficAt: ptrTo(ago(9 * time.Minute)),
		LeaseDeadline: testNow.Add(6 * time.Minute), HardDeadline: testNow.Add(4*time.Hour + 55*time.Minute)}}
	return app, db, kube
}

func TestRunners_HTML(t *testing.T) {
	app, _, _ := fleetApp()
	body := get(t, app, "/runners", 200)
	var last int
	for _, want := range []string{
		"=== iscas/spacemit-k1 ===", "k1-009</a>", "not ready",
		"k1-002</a>", "MCP", "idle, cordoned", "9m", "acme", "lease 6m, max 4h55m",
		"k1-001</a>", "CI", "running", "12m", `<a href="https://gh.example/1">acme/foo#123</a>`,
		"k1-003</a>", "&lt;none&gt;", "free",
	} {
		i := strings.Index(body[last:], want)
		if i < 0 {
			t.Fatalf("missing or out of order %q in:\n%s", want, body)
		}
		last += i
	}
	if strings.Contains(body, "control-plane") {
		t.Error("control plane node listed")
	}
}

func TestRunners_JSON(t *testing.T) {
	app, _, _ := fleetApp()
	var out struct {
		GeneratedAt time.Time        `json:"generated_at"`
		Runners     []map[string]any `json:"runners"`
	}
	if err := json.Unmarshal([]byte(get(t, app, "/runners.json", 200)), &out); err != nil {
		t.Fatal(err)
	}
	if !out.GeneratedAt.Equal(testNow) || len(out.Runners) != 4 {
		t.Fatalf("out = %+v", out)
	}
	running := out.Runners[2]
	if running["name"] != "k1-001" || running["workload"] != "ci" || running["state"] != "running" || running["machine"] != nil ||
		running["job"].(map[string]any)["job_id"] != 123.0 || running["worker"].(map[string]any)["pod_name"] != "ci-a" {
		t.Errorf("running = %v", running)
	}
	if free := out.Runners[3]; free["workload"] != nil || free["state"] != "free" || free["state_since"] != nil {
		t.Errorf("free = %v", free)
	}
}

func TestRunnerPage(t *testing.T) {
	app, db, _ := fleetApp()
	db.Runs["k1-001"] = []internal.NodeRun{
		{Workload: "ci", PodName: "ci-a", EntityName: "acme", Status: "running", CreatedAt: ago(13 * time.Minute), StartedAt: ptrTo(ago(12 * time.Minute))},
		{Workload: "mcp", PodName: "mcp-z", EntityName: "alice", Status: "finished", Reason: ptrTo("released"), CreatedAt: ago(5 * time.Hour), StartedAt: ptrTo(ago(5 * time.Hour)), EndedAt: ptrTo(ago(3 * time.Hour))},
		{Workload: "ci", PodName: "ci-z", EntityName: "acme", Status: "failed", Reason: ptrTo("runner_idle"), CreatedAt: ago(6 * time.Hour), EndedAt: ptrTo(ago(5*time.Hour + 50*time.Minute))},
	}
	body := get(t, app, "/runners/k1-001", 200)
	for _, want := range []string{
		"=== k1-001 ===", "Kernel:    6.6.63", "running for 12m", "acme/foo#123", "Started: &lt;b&gt;go&lt;/b&gt;",
		"2 workers, 1 failed (1 runner_idle)", "1 machines, 0 failed", "(running 12m0s)", "(2h0m0s)", "released",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}

	var out struct {
		Runner  map[string]any   `json:"runner"`
		Events  []map[string]any `json:"events"`
		Stats   nodeStats        `json:"stats_7d"`
		History []map[string]any `json:"history"`
	}
	if err := json.Unmarshal([]byte(get(t, app, "/runners/k1-001.json", 200)), &out); err != nil {
		t.Fatal(err)
	}
	if out.Runner["name"] != "k1-001" || len(out.Events) != 1 || out.Events[0]["reason"] != "Started" ||
		out.Stats.CI.Failed != 1 || len(out.History) != 3 || out.History[0]["job"] == nil || out.History[1]["job"] != nil {
		t.Errorf("out = %+v", out)
	}

	if body := get(t, app, "/runners/k1-003", 200); !strings.Contains(body, "Nothing is running.") || !strings.Contains(body, "Nothing ran here yet.") {
		t.Errorf("free node:\n%s", body)
	}
	for _, name := range []string{"nope", "control-plane", "nope.json"} {
		get(t, app, "/runners/"+name, 404)
	}
}

func TestBuildStats(t *testing.T) {
	s := buildStats([]internal.NodeRun{
		// Starts a day before the window and ends a day into it.
		{Workload: "ci", Status: "completed", CreatedAt: ago(statsWindow + 24*time.Hour), EndedAt: ptrTo(ago(statsWindow - 24*time.Hour))},
		{Workload: "ci", Status: "completed", CreatedAt: ago(statsWindow + 48*time.Hour), EndedAt: ptrTo(ago(statsWindow + 24*time.Hour))},
		{Workload: "mcp", Status: "ready", CreatedAt: ago(24 * time.Hour)},
		{Workload: "mcp", Status: "failed", CreatedAt: ago(24 * time.Hour), EndedAt: ptrTo(ago(24 * time.Hour))},
	}, testNow)
	if s.CI.Total != 0 || math.Abs(s.CI.InUsePercentage-100.0/7) > 0.01 {
		t.Errorf("ci = %+v", s.CI)
	}
	if s.MCP.Total != 2 || s.MCP.FailedByReason["unknown"] != 1 || math.Abs(s.MCP.InUsePercentage-100.0/7) > 0.01 {
		t.Errorf("mcp = %+v", s.MCP)
	}
}

func TestRunners_Errors(t *testing.T) {
	app, db, kube := fleetApp()
	db.OnGetNodeRuns = func(string, time.Time, int) ([]internal.NodeRun, error) { return nil, errBoom }
	get(t, app, "/runners/k1-001", 500)
	kube.OnListNodes = func() ([]internal.Node, error) { return nil, errBoom }
	get(t, app, "/runners", 500)
}

func TestUsage_BothWorkloads(t *testing.T) {
	app, db, _ := fleetApp()
	db.Machines = append(db.Machines, internal.DashboardMachine{PodName: "mcp-b", EntityID: 2, EntityName: "<alice>",
		K8sSelector: internal.NodeSelector{Board: "b", Provider: "p"}, Status: "provisioning", CreatedAt: testNow, LeaseDeadline: testNow, HardDeadline: testNow})
	body := get(t, app, "/usage", 200)
	if strings.Count(body, "=== acme ===") != 1 || strings.Index(body, "[CI]") > strings.Index(body, "[MCP]") {
		t.Errorf("one group per user, CI first:\n%s", body)
	}
	for _, want := range []string{
		"[iscas/spacemit-k1] (riseproject.dev/board=spacemit-k1,riseproject.dev/provider=iscas)",
		"Machines (1 of 1):", "(idle 9m)  mcp-a", "lease 6m, max 4h55m", "=== &lt;alice&gt; ===", "(unknown node)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}

	var out struct {
		GeneratedAt time.Time        `json:"generated_at"`
		Machines    []map[string]any `json:"machines"`
	}
	if err := json.Unmarshal([]byte(get(t, app, "/usage.json", 200)), &out); err != nil {
		t.Fatal(err)
	}
	if !out.GeneratedAt.Equal(testNow) || len(out.Machines) != 2 || out.Machines[0]["entity_name"] != "acme" {
		t.Errorf("out = %+v", out)
	}
	db.OnGetActiveMachines = func() ([]internal.DashboardMachine, error) { return nil, errBoom }
	get(t, app, "/usage", 500)
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second: "0s", 40 * time.Second: "40s", 12*time.Minute + 59*time.Second: "12m",
		3*time.Hour + 5*time.Minute: "3h05m", 52 * time.Hour: "2d4h",
	} {
		if got := shortDuration(d); got != want {
			t.Errorf("%v: %q want %q", d, got, want)
		}
	}
}
