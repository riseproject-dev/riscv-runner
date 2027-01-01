// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"html"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

type ciPool struct {
	Labels      string
	K8sSelector string
	Jobs        []internal.Job
	Workers     []internal.Worker
}

type mcpPool struct {
	Selector internal.NodeSelector
	Machines []internal.DashboardMachine
}

// userUsage joins both workloads on the GitHub ID, which survives renames.
type userUsage struct {
	EntityID   int64
	EntityName string
	CI         map[string]*ciPool
	MCP        map[internal.NodeSelector]*mcpPool
}

func (u *userUsage) ciPool(labels string, sel internal.NodeSelector) *ciPool {
	p, ok := u.CI[labels]
	if !ok {
		p = &ciPool{Labels: labels, K8sSelector: sel.Key()}
		u.CI[labels] = p
	}
	return p
}

func groupUsage(jobs []internal.Job, workers []internal.Worker, machines []internal.DashboardMachine) []*userUsage {
	byID := map[int64]*userUsage{}
	user := func(id int64, name string) *userUsage {
		u, ok := byID[id]
		if !ok {
			u = &userUsage{EntityID: id, EntityName: name, CI: map[string]*ciPool{}, MCP: map[internal.NodeSelector]*mcpPool{}}
			byID[id] = u
		}
		return u
	}
	for _, j := range jobs {
		p := user(j.EntityID, j.EntityName).ciPool(string(j.JobLabels), j.Selector())
		p.Jobs = append(p.Jobs, j)
	}
	for _, w := range workers {
		p := user(w.EntityID, w.EntityName).ciPool(string(w.JobLabels), w.Selector())
		p.Workers = append(p.Workers, w)
	}
	for _, m := range machines {
		u := user(m.EntityID, m.EntityName)
		p, ok := u.MCP[m.K8sSelector]
		if !ok {
			p = &mcpPool{Selector: m.K8sSelector}
			u.MCP[m.K8sSelector] = p
		}
		p.Machines = append(p.Machines, m)
	}
	out := make([]*userUsage, 0, len(byID))
	for _, u := range byID {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EntityID < out[j].EntityID })
	return out
}

func (a *App) handleUsage(w http.ResponseWriter, r *http.Request) {
	jobs, workers, err := a.DB.GetActiveJobsAndWorkers(r.Context())
	if err != nil {
		internalError(w, r, err)
		return
	}
	machines, err := a.DB.GetActiveMachines(r.Context())
	if err != nil {
		internalError(w, r, err)
		return
	}
	now := a.Now()
	if wantsJSON(r) {
		writeJSON(w, map[string]any{
			"generated_at": now.UTC(), "jobs": jobs, "workers": workers, "machines": machines,
		})
		return
	}
	var lines []string
	for _, u := range groupUsage(jobs, workers, machines) {
		lines = append(lines, fmt.Sprintf("=== %s ===", html.EscapeString(u.EntityName)))
		if len(u.CI) > 0 {
			lines = append(lines, "  "+workloadBadge(internal.WorkloadCI, true))
			for _, p := range sortedPools(u.CI, func(p *ciPool) string { return p.Labels }) {
				lines = append(lines, a.renderCIPool(r, p)...)
			}
			lines = append(lines, "")
		}
		if len(u.MCP) > 0 {
			lines = append(lines, "  "+workloadBadge(internal.WorkloadMCP, true))
			for _, p := range sortedPools(u.MCP, func(p *mcpPool) string { return p.Selector.Key() }) {
				lines = append(lines, renderMCPPool(p, u.EntityID, now)...)
			}
			lines = append(lines, "")
		}
	}
	if len(lines) == 0 {
		lines = []string{"No active pools."}
	}
	a.writePre(w, "Usage", lines)
}

func sortedPools[K comparable, P any](pools map[K]P, key func(P) string) []P {
	out := make([]P, 0, len(pools))
	for _, p := range pools {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b P) int { return strings.Compare(key(a), key(b)) })
	return out
}

func (a *App) renderCIPool(r *http.Request, p *ciPool) []string {
	lines := []string{fmt.Sprintf("  %s (%s)", formatLabelsRaw(p.Labels), html.EscapeString(p.K8sSelector))}
	if len(p.Jobs) > 0 {
		lines = append(lines, fmt.Sprintf("    Jobs (%d):", len(p.Jobs)))
		sort.Slice(p.Jobs, func(i, j int) bool { return p.Jobs[i].CreatedAt.Before(p.Jobs[j].CreatedAt) })
		for _, j := range p.Jobs {
			lines = append(lines, "      - "+renderJob(j))
		}
	} else {
		lines = append(lines, "    Jobs: none")
	}
	if len(p.Workers) > 0 {
		lines = append(lines, fmt.Sprintf("    Workers (%d):", len(p.Workers)))
		sort.Slice(p.Workers, func(i, j int) bool { return p.Workers[i].CreatedAt.Before(p.Workers[j].CreatedAt) })
		for _, wkr := range p.Workers {
			lines = append(lines, "      - "+strings.Join(a.renderWorker(r, wkr, true), "\n        "))
		}
	} else {
		lines = append(lines, "    Workers: none")
	}
	return lines
}

func renderMCPPool(p *mcpPool, entityID int64, now time.Time) []string {
	limit := internal.MCPUserConfigFor(internal.MCPUserConfigs, entityID).MaxMachines
	lines := []string{
		fmt.Sprintf("  [%s] (%s)", html.EscapeString(poolName(p.Selector)), html.EscapeString(p.Selector.Key())),
		fmt.Sprintf("    Machines (%d of %d):", len(p.Machines), limit),
	}
	for _, m := range p.Machines {
		lines = append(lines, "      - "+renderMachine(m, now))
	}
	return lines
}
