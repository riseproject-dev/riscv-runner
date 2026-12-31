// SPDX-License-Identifier: MIT

package main

import (
	"cmp"
	"context"
	"fmt"
	"html"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

const (
	stateStarting    = "starting"
	stateRunning     = "running"
	stateFinishing   = "finishing"
	stateIdle        = "idle"
	stateFree        = "free"
	stateCordoned    = "cordoned"
	stateNotLabelled = "not_labelled"
	stateNotReady    = "not_ready"
	stateUnreachable = "unreachable"

	// Pods report traffic once a minute, so a shorter window would flap.
	mcpRunningWindow = 5 * time.Minute

	statsWindow  = 7 * 24 * time.Hour
	historyLimit = 50
	// No run outlives the CI pod deadline of about 6 days, so looking this far
	// before the window finds every run that reaches into it.
	statsLookback = statsWindow + 7*24*time.Hour
	statsLimit    = 20000
)

// runner is a node and what it is up to.
type runner struct {
	Name       string                     `json:"name"`
	Provider   string                     `json:"provider"`
	Board      string                     `json:"board"`
	Workload   *string                    `json:"workload"`
	State      string                     `json:"state"`
	StateSince *time.Time                 `json:"state_since"`
	Ready      bool                       `json:"ready"`
	ReadySince *time.Time                 `json:"ready_since"`
	Cordoned   bool                       `json:"cordoned"`
	Kernel     string                     `json:"kernel"`
	Worker     *internal.Worker           `json:"worker"`
	Job        *internal.Job              `json:"job"`
	Machine    *internal.DashboardMachine `json:"machine"`

	podName string
}

func (r runner) selector() internal.NodeSelector {
	return internal.NodeSelector{Board: r.Board, Provider: r.Provider}
}

func buildRunner(n internal.Node, pod *internal.Pod, w *internal.Worker, j *internal.Job, m *internal.DashboardMachine, now time.Time) runner {
	r := runner{
		Name: n.Name, Provider: n.Provider, Board: n.Board, Ready: n.Ready, ReadySince: n.ReadySince,
		Cordoned: n.Cordoned, Kernel: n.Kernel, Worker: w, Job: j, Machine: m,
	}
	switch {
	case pod == nil && (n.Board == "" || n.Provider == ""):
		r.State = stateNotLabelled
	case pod == nil && n.Cordoned:
		r.State = stateCordoned
	case pod == nil:
		r.State = stateFree
	case pod.Workload == internal.WorkloadMCP:
		r.State, r.StateSince = mcpState(m, now)
	default:
		r.State, r.StateSince = ciState(*pod, w, j)
	}
	if pod != nil {
		// CI pods older than the workload label carry none.
		workload := cmp.Or(pod.Workload, internal.WorkloadCI)
		r.Workload, r.podName = &workload, pod.Name
	}
	switch {
	case n.IsUnreachable():
		r.State, r.StateSince = stateUnreachable, n.ReadySince
	case !n.Ready:
		r.State, r.StateSince = stateNotReady, n.ReadySince
	case n.Slots == 0:
		// The device plugin is down: the node looks healthy but takes no pod.
		r.State, r.StateSince = stateNotReady, nil
	}
	return r
}

func ciState(pod internal.Pod, w *internal.Worker, j *internal.Job) (string, *time.Time) {
	switch {
	case j != nil && (j.Status == "completed" || j.Status == "failed"):
		return stateFinishing, j.JobCompletedAt
	case w != nil && (w.Status == "completed" || w.Status == "failed"):
		return stateFinishing, w.CompletedAt
	case j != nil:
		if j.JobStartedAt != nil {
			return stateRunning, j.JobStartedAt
		}
		return stateRunning, pod.RunnerStartedAt()
	default:
		return stateStarting, &pod.CreationTime
	}
}

func mcpState(m *internal.DashboardMachine, now time.Time) (string, *time.Time) {
	switch {
	case m == nil:
		return stateFinishing, nil
	case m.Status == string(internal.MCPMachineProvisioning):
		return stateStarting, &m.CreatedAt
	case m.Status != string(internal.MCPMachineReady):
		return stateFinishing, m.FinishedAt
	case machineIdle(*m, now):
		return stateIdle, m.LastTrafficAt
	default:
		return stateRunning, m.ReadyAt
	}
}

func machineIdle(m internal.DashboardMachine, now time.Time) bool {
	return m.LastTrafficAt != nil && now.Sub(*m.LastTrafficAt) > mcpRunningWindow
}

// listRunners joins nodes to their live pod, and pods to their rows.
func (a *App) listRunners(ctx context.Context, now time.Time) ([]runner, error) {
	nodes, err := a.K8s.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	pods, err := a.K8s.ListPods(ctx)
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	podByNode := map[string]internal.Pod{}
	for _, p := range pods {
		if p.NodeName == "" || p.Phase == "Succeeded" || p.Phase == "Failed" {
			continue
		}
		if cur, ok := podByNode[p.NodeName]; !ok || p.CreationTime.After(cur.CreationTime) {
			podByNode[p.NodeName] = p
		}
	}
	var ciPods, mcpPods []string
	for _, p := range podByNode {
		if p.Workload == internal.WorkloadMCP {
			mcpPods = append(mcpPods, p.Name)
		} else {
			ciPods = append(ciPods, p.Name)
		}
	}
	workers, err := a.DB.GetWorkersByPods(ctx, ciPods)
	if err != nil {
		return nil, fmt.Errorf("workers: %w", err)
	}
	jobs, err := a.jobsByPod(ctx, ciPods)
	if err != nil {
		return nil, err
	}
	machines, err := a.DB.GetMachinesByPods(ctx, mcpPods)
	if err != nil {
		return nil, fmt.Errorf("machines: %w", err)
	}
	workerByPod := map[string]*internal.Worker{}
	for i := range workers {
		workerByPod[workers[i].PodName] = &workers[i]
	}
	machineByPod := map[string]*internal.DashboardMachine{}
	for i := range machines {
		machineByPod[machines[i].PodName] = &machines[i]
	}

	out := []runner{}
	for _, n := range nodes {
		if !n.IsRunner() {
			continue
		}
		var pod *internal.Pod
		if p, ok := podByNode[n.Name]; ok {
			pod = &p
		}
		var name string
		if pod != nil {
			name = pod.Name
		}
		out = append(out, buildRunner(n, pod, workerByPod[name], jobs[name], machineByPod[name], now))
	}
	slices.SortFunc(out, func(x, y runner) int {
		return cmp.Or(
			strings.Compare(poolName(x.selector()), poolName(y.selector())),
			cmp.Compare(stateRank(x), stateRank(y)),
			strings.Compare(x.Name, y.Name),
		)
	})
	return out, nil
}

func (a *App) jobsByPod(ctx context.Context, podNames []string) (map[string]*internal.Job, error) {
	jobs, err := a.DB.GetJobsByPods(ctx, podNames)
	if err != nil {
		return nil, fmt.Errorf("jobs: %w", err)
	}
	out := map[string]*internal.Job{}
	for i := range jobs {
		if jobs[i].K8sPod != nil {
			out[*jobs[i].K8sPod] = &jobs[i]
		}
	}
	return out, nil
}

// stateRank puts the nodes that need attention first.
func stateRank(r runner) int {
	switch {
	case r.State == stateUnreachable:
		return 0
	case r.State == stateNotReady:
		return 1
	case r.State == stateNotLabelled:
		return 2
	case r.Cordoned:
		return 3
	default:
		return 4
	}
}

func (a *App) handleRunners(w http.ResponseWriter, r *http.Request) {
	now := a.Now()
	runners, err := a.listRunners(r.Context(), now)
	if err != nil {
		internalError(w, r, err)
		return
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]any{"generated_at": now.UTC(), "runners": runners})
		return
	}
	var lines []string
	for len(runners) > 0 {
		pool := poolName(runners[0].selector())
		n := slices.IndexFunc(runners, func(r runner) bool { return poolName(r.selector()) != pool })
		if n < 0 {
			n = len(runners)
		}
		lines = append(lines, fmt.Sprintf("=== %s ===", html.EscapeString(pool)))
		rows := [][]cell{{text("NODE"), text("WORKLOAD"), text("STATE"), text("FOR"), text("WHO"), text("WHAT")}}
		for _, rn := range runners[:n] {
			rows = append(rows, runnerRow(rn, now))
		}
		lines = append(lines, alignColumns(rows)...)
		lines = append(lines, "")
		runners = runners[n:]
	}
	if len(lines) == 0 {
		lines = []string{"No runners found."}
	}
	a.writePre(w, "Runners", lines)
}

func runnerRow(r runner, now time.Time) []cell {
	workload := text("<none>")
	if r.Workload != nil {
		workload = cell{strings.ToUpper(*r.Workload), workloadBadge(*r.Workload, false)}
	}
	since := text("-")
	if r.StateSince != nil {
		since = text(shortDuration(now.Sub(*r.StateSince)))
	}
	who, what := r.whoWhat(now)
	return []cell{{r.Name, nodeLink(r.Name)}, workload, r.stateCell(), since, who, what}
}

func (r runner) stateCell() cell {
	s := strings.ReplaceAll(r.State, "_", " ")
	if r.Cordoned && r.State != stateCordoned {
		s += ", cordoned"
	}
	if stateRank(r) < 3 {
		return cell{s, fmt.Sprintf(`<span style="color:#d90606">%s</span>`, s)}
	}
	return text(s)
}

func (r runner) whoWhat(now time.Time) (cell, cell) {
	who, what := text("-"), text("-")
	switch {
	case r.Machine != nil:
		who = text(r.Machine.EntityName)
		if internal.MCPMachineStatus(r.Machine.Status).Active() {
			what = text(formatDeadlines(*r.Machine, now))
		}
	case r.Worker != nil:
		who = text(r.Worker.EntityName)
	case r.Job != nil:
		who = text(r.Job.EntityName)
	}
	switch {
	case r.Job != nil:
		what = cell{html: jobLink(*r.Job)}
	case r.Workload != nil && *r.Workload == internal.WorkloadCI && r.State == stateStarting:
		what = text("no job yet")
	}
	return who, what
}

type workloadStats struct {
	Total           int            `json:"total"`
	Failed          int            `json:"failed"`
	FailedByReason  map[string]int `json:"failed_by_reason"`
	InUsePercentage float64        `json:"in_use_percent"`
}

type nodeStats struct {
	CI  workloadStats `json:"ci"`
	MCP workloadStats `json:"mcp"`
}

// buildStats counts the runs created in the window, and the time any run
// occupied the node during it.
func buildStats(runs []internal.NodeRun, now time.Time) nodeStats {
	s := nodeStats{CI: workloadStats{FailedByReason: map[string]int{}}, MCP: workloadStats{FailedByReason: map[string]int{}}}
	start := now.Add(-statsWindow)
	for _, r := range runs {
		ws := &s.CI
		if r.Workload == internal.WorkloadMCP {
			ws = &s.MCP
		}
		from, to := r.CreatedAt, now
		if r.StartedAt != nil {
			from = *r.StartedAt
		}
		if r.EndedAt != nil {
			to = *r.EndedAt
		}
		if from.Before(start) {
			from = start
		}
		if to.After(from) {
			ws.InUsePercentage += 100 * float64(to.Sub(from)) / float64(statsWindow)
		}
		if r.CreatedAt.Before(start) {
			continue
		}
		ws.Total++
		if r.Status == "failed" {
			ws.Failed++
			reason := "unknown"
			if r.Reason != nil && *r.Reason != "" {
				reason = *r.Reason
			}
			ws.FailedByReason[reason]++
		}
	}
	return s
}

type historyEntry struct {
	internal.NodeRun
	Job *internal.Job `json:"job"`
}

func (a *App) handleRunner(w http.ResponseWriter, r *http.Request) {
	ctx, now := r.Context(), a.Now()
	name := strings.TrimSuffix(r.PathValue("node"), ".json")
	runners, err := a.listRunners(ctx, now)
	if err != nil {
		internalError(w, r, err)
		return
	}
	i := slices.IndexFunc(runners, func(r runner) bool { return r.Name == name })
	if i < 0 {
		http.Error(w, "runner not found", http.StatusNotFound)
		return
	}
	rn := runners[i]

	recent, err := a.DB.GetNodeRuns(ctx, name, now.Add(-statsLookback), statsLimit)
	if err != nil {
		internalError(w, r, err)
		return
	}
	last, err := a.DB.GetNodeRuns(ctx, name, time.Unix(0, 0), historyLimit)
	if err != nil {
		internalError(w, r, err)
		return
	}
	var ciPods []string
	for _, run := range last {
		if run.Workload == internal.WorkloadCI {
			ciPods = append(ciPods, run.PodName)
		}
	}
	jobs, err := a.jobsByPod(ctx, ciPods)
	if err != nil {
		internalError(w, r, err)
		return
	}
	stats := buildStats(recent, now)
	history := make([]historyEntry, 0, len(last))
	for _, run := range last {
		history = append(history, historyEntry{NodeRun: run, Job: jobs[run.PodName]})
	}

	if wantsJSON(r) {
		events := []internal.PodEvent{}
		if rn.podName != "" {
			got, err := a.K8s.GetPodEvents(ctx, rn.podName)
			if err != nil {
				internalError(w, r, err)
				return
			}
			events = append(events, got...)
		}
		writeJSON(w, map[string]any{
			"generated_at": now.UTC(), "runner": rn, "events": toEventJSON(events), "stats_7d": stats, "history": history,
		})
		return
	}
	a.writePre(w, name, a.renderRunnerPage(r, rn, stats, history, now))
}

type eventJSON struct {
	Type      string     `json:"type"`
	Reason    string     `json:"reason"`
	Message   string     `json:"message"`
	Count     int32      `json:"count"`
	FirstSeen *time.Time `json:"first_seen"`
	LastSeen  *time.Time `json:"last_seen"`
}

func toEventJSON(events []internal.PodEvent) []eventJSON {
	out := make([]eventJSON, 0, len(events))
	for _, e := range events {
		out = append(out, eventJSON(e))
	}
	return out
}

func (a *App) renderRunnerPage(r *http.Request, rn runner, stats nodeStats, history []historyEntry, now time.Time) []string {
	workload := html.EscapeString("<none>")
	if rn.Workload != nil {
		workload = workloadBadge(*rn.Workload, true)
	}
	state := rn.stateCell().html
	if rn.StateSince != nil {
		state += " for " + shortDuration(now.Sub(*rn.StateSince))
	}
	node := "ready"
	if !rn.Ready {
		node = "not ready"
	}
	if rn.ReadySince != nil {
		node += " since " + formatTimestamp(*rn.ReadySince)
	}
	if rn.Cordoned {
		node += ", cordoned"
	} else {
		node += ", not cordoned"
	}
	lines := []string{
		fmt.Sprintf("=== %s ===", html.EscapeString(rn.Name)),
		"  Pool:      " + html.EscapeString(poolName(rn.selector())),
		"  Workload:  " + workload,
		"  State:     " + state,
		"  Node:      " + node,
		"  Kernel:    " + html.EscapeString(valueOr(rn.Kernel, "unknown")),
		"",
		"=== Now ===",
	}
	if rn.podName == "" {
		lines = append(lines, "  Nothing is running.")
	} else {
		if rn.Job != nil {
			lines = append(lines, "  Job:      "+renderJob(*rn.Job))
		}
		switch {
		case rn.Worker != nil:
			lines = append(lines, "  Worker:   "+strings.Join(a.renderWorker(r, *rn.Worker, true), "\n"))
		case rn.Machine != nil:
			lines = append(lines, "  Machine:  "+renderMachine(*rn.Machine, now))
		default:
			lines = append(lines, "  Pod:      "+html.EscapeString(rn.podName))
		}
		for _, l := range a.renderLiveEvents(r.Context(), rn.podName) {
			lines = append(lines, "  "+l)
		}
	}
	lines = append(lines, "",
		"=== Last 7 days ===",
		fmt.Sprintf("  In use:  %.0f%% (CI %.0f%%, MCP %.0f%%)",
			stats.CI.InUsePercentage+stats.MCP.InUsePercentage, stats.CI.InUsePercentage, stats.MCP.InUsePercentage),
		"  CI:      "+renderStats(stats.CI, "workers"),
		"  MCP:     "+renderStats(stats.MCP, "machines"),
		"",
		fmt.Sprintf("=== History (last %d) ===", historyLimit),
	)
	if len(history) == 0 {
		return append(lines, "  Nothing ran here yet.")
	}
	rows := make([][]cell, 0, len(history))
	for _, h := range history {
		rows = append(rows, historyRow(h, now))
	}
	for _, l := range alignColumns(rows) {
		lines = append(lines, "  "+l)
	}
	return lines
}

func renderStats(s workloadStats, noun string) string {
	out := fmt.Sprintf("%d %s, %d failed", s.Total, noun, s.Failed)
	if s.Failed == 0 {
		return out
	}
	reasons := make([]string, 0, len(s.FailedByReason))
	for reason := range s.FailedByReason {
		reasons = append(reasons, reason)
	}
	slices.SortFunc(reasons, func(a, b string) int {
		return cmp.Or(cmp.Compare(s.FailedByReason[b], s.FailedByReason[a]), strings.Compare(a, b))
	})
	for i, reason := range reasons {
		reasons[i] = fmt.Sprintf("%d %s", s.FailedByReason[reason], html.EscapeString(reason))
	}
	return out + " (" + strings.Join(reasons, ", ") + ")"
}

func historyRow(h historyEntry, now time.Time) []cell {
	from, to := h.CreatedAt, now
	if h.StartedAt != nil {
		from = *h.StartedAt
	}
	duration := "running "
	if h.EndedAt != nil {
		to, duration = *h.EndedAt, ""
	}
	what := cell{}
	if h.Job != nil {
		what.html = renderJobTitle(*h.Job)
		if c := formatConclusion(h.Job.JobConclusion); c != "" {
			what.html += "  " + c
		}
	}
	if h.Reason != nil && *h.Reason != "" {
		what.html = strings.TrimSpace(html.EscapeString(*h.Reason) + "  " + what.html)
	}
	return []cell{
		{"[" + strings.ToUpper(h.Workload) + "]", workloadBadge(h.Workload, true)},
		{fmt.Sprintf("[%-9s]", h.Status), formatStatus(h.Status)},
		text(formatTimestamp(h.CreatedAt)),
		text("(" + duration + max(to.Sub(from), 0).Truncate(time.Second).String() + ")"),
		text(h.EntityName),
		what,
	}
}
