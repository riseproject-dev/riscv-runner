// SPDX-License-Identifier: MIT

package testutil

import (
	"context"
	"slices"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// FakeDashboardDB satisfies internal.DashboardDB: the CI rows are those of
// the embedded FakeCIDB.
type FakeDashboardDB struct {
	*FakeCIDB

	Machines []internal.DashboardMachine
	Runs     map[string][]internal.NodeRun

	OnGetActiveMachines func() ([]internal.DashboardMachine, error)
	OnGetNodeRuns       func(node string, since time.Time, limit int) ([]internal.NodeRun, error)
}

func NewFakeDashboardDB() *FakeDashboardDB {
	return &FakeDashboardDB{FakeCIDB: NewFakeCIDB(), Runs: map[string][]internal.NodeRun{}}
}

func (f *FakeDashboardDB) GetActiveMachines(ctx context.Context) ([]internal.DashboardMachine, error) {
	if f.OnGetActiveMachines != nil {
		return f.OnGetActiveMachines()
	}
	out := []internal.DashboardMachine{}
	for _, m := range f.Machines {
		if internal.MCPMachineStatus(m.Status).Active() {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *FakeDashboardDB) GetJobsByPods(ctx context.Context, podNames []string) ([]internal.Job, error) {
	var out []internal.Job
	for _, j := range f.Jobs {
		if j.K8sPod != nil && slices.Contains(podNames, *j.K8sPod) {
			out = append(out, j)
		}
	}
	return out, nil
}

func (f *FakeDashboardDB) GetWorkersByPods(ctx context.Context, podNames []string) ([]internal.Worker, error) {
	var out []internal.Worker
	for _, w := range f.Workers {
		if slices.Contains(podNames, w.PodName) {
			out = append(out, w)
		}
	}
	return out, nil
}

func (f *FakeDashboardDB) GetMachinesByPods(ctx context.Context, podNames []string) ([]internal.DashboardMachine, error) {
	var out []internal.DashboardMachine
	for _, m := range f.Machines {
		if slices.Contains(podNames, m.PodName) {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *FakeDashboardDB) GetNodeRuns(ctx context.Context, node string, since time.Time, limit int) ([]internal.NodeRun, error) {
	if f.OnGetNodeRuns != nil {
		return f.OnGetNodeRuns(node, since, limit)
	}
	out := []internal.NodeRun{}
	for _, r := range f.Runs[node] {
		if !r.CreatedAt.Before(since) && len(out) < limit {
			out = append(out, r)
		}
	}
	return out, nil
}

var _ internal.DashboardDB = (*FakeDashboardDB)(nil)
