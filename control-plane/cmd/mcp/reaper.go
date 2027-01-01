// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

const (
	reaperPeriod       = 30 * time.Second
	unscheduledTimeout = 2 * time.Minute
	missingPodGrace    = 60 * time.Second
	// Any GitHub user can retry allocate in a loop, so refusals must not pile up.
	refusalTTL = 30 * 24 * time.Hour
)

// reapAction is what the reaper does to one active machine.
type reapAction struct {
	Status    internal.MCPMachineStatus // empty: leave the machine alone
	Reason    internal.MCPFinishReason
	DeletePod bool
}

var keep = reapAction{}

// imagePullFailures are waiting reasons that never resolve on their own.
var imagePullFailures = map[string]bool{
	"ErrImagePull":     true,
	"ImagePullBackOff": true,
	"InvalidImageName": true,
}

// decide maps an active machine and its pod (nil if missing) to an action.
func decide(m internal.MCPMachine, pod *internal.Pod, now time.Time) reapAction {
	switch {
	case m.HardDeadline.Before(now):
		return reapAction{internal.MCPMachineFinished, internal.MCPFinishMaxLifetime, true}
	case m.LeaseDeadline.Before(now):
		return reapAction{internal.MCPMachineFinished, internal.MCPFinishLeaseExpired, true}
	}
	provisioning := m.Status == internal.MCPMachineProvisioning
	if pod == nil {
		// allocate inserts the row before it creates the pod.
		if provisioning && now.Sub(m.CreatedAt) < missingPodGrace {
			return keep
		}
		return reapAction{internal.MCPMachineFailed, internal.MCPFinishPodFailed, false}
	}
	if pod.Phase == "Failed" || pod.Phase == "Succeeded" {
		return reapAction{internal.MCPMachineFailed, internal.MCPFinishPodFailed, true}
	}
	if !provisioning {
		return keep
	}
	for _, c := range pod.Containers {
		if c.Waiting && imagePullFailures[c.WaitingReason] {
			return reapAction{internal.MCPMachineFailed, internal.MCPFinishPodFailed, true}
		}
	}
	since := pod.CreationTime
	if since.IsZero() {
		since = m.CreatedAt
	}
	if pod.NodeName == "" && now.Sub(since) > unscheduledTimeout {
		return reapAction{internal.MCPMachineFailed, internal.MCPFinishNoCapacity, true}
	}
	return keep
}

// machinePods keeps only MCP pods: CI pods share the app label and the
// namespace, and the reaper must never delete one.
func (a *App) machinePods(ctx context.Context) ([]internal.Pod, error) {
	all, err := a.Kube.ListPods(ctx)
	if err != nil {
		return nil, err
	}
	var out []internal.Pod
	for _, p := range all {
		if p.Workload == internal.WorkloadMCP {
			out = append(out, p)
		}
	}
	return out, nil
}

func (a *App) runReaper(ctx context.Context) {
	t := time.NewTicker(reaperPeriod)
	defer t.Stop()
	for {
		a.reapOnceSafe(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *App) reapOnceSafe(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("Reaper panic", "panic", r, "stack", string(debug.Stack()))
		}
	}()
	if err := a.reapOnce(ctx); err != nil {
		a.reaperFailures++
		slog.Error("Reaper error", "err", err, "consecutive", a.reaperFailures)
		return
	}
	if a.reaperFailures > 0 {
		slog.Info("Reaper recovered", "after_failures", a.reaperFailures)
		a.reaperFailures = 0
	}
}

// reapOnce ends machines per decide, then deletes every MCP pod that has no
// active row. Pod deletions run after the transaction commits so row locks
// are not held across Kubernetes calls.
func (a *App) reapOnce(ctx context.Context) error {
	start := time.Now()
	pods, err := a.machinePods(ctx)
	if err != nil {
		return err
	}
	podsByName := make(map[string]*internal.Pod, len(pods))
	for i := range pods {
		podsByName[pods[i].Name] = &pods[i]
	}

	toDelete := map[string]bool{}
	ended := 0
	err = a.DB.WithClaimedMachines(ctx, func(ctx context.Context, machines []internal.MCPMachine) error {
		now := a.Now()
		for _, m := range machines {
			pod := podsByName[m.PodName]
			if pod != nil && pod.NodeName != "" && (m.K8sNode == nil || *m.K8sNode != pod.NodeName) {
				if err := a.DB.SetMachineNode(ctx, m.PodName, pod.NodeName); err != nil {
					return err
				}
				slog.Info("Machine scheduled", "machine", m, "node", pod.NodeName,
					"after", now.Sub(m.CreatedAt).Round(time.Second))
			}
			act := decide(m, pod, now)
			if act.Status == "" {
				continue
			}
			_, err := a.DB.FinishMachine(ctx, m.PodName, act.Status, act.Reason, now)
			if errors.Is(err, internal.ErrMCPMachineNotActive) {
				continue
			}
			if err != nil {
				return err
			}
			ended++
			slog.Info("Reaper ended machine", "machine", m, "new_status", act.Status, "reason", act.Reason,
				podAttr(pod), "age", now.Sub(m.CreatedAt).Round(time.Second),
				"lease_deadline", formatTime(m.LeaseDeadline), "hard_deadline", formatTime(m.HardDeadline))
			if act.DeletePod {
				toDelete[m.PodName] = true
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Rows locked by a concurrent renewal are skipped by the claim above,
	// so orphans are judged against an unlocked read of every active row.
	active, err := a.DB.ListActivePodNames(ctx)
	if err != nil {
		return err
	}
	for _, p := range pods {
		if !active[p.Name] && !toDelete[p.Name] {
			toDelete[p.Name] = true
			slog.Info("Reaper deleting pod with no active machine", "pod_name", p.Name, podAttr(&p))
		}
	}
	for name := range toDelete {
		if err := a.Kube.DeletePod(ctx, name); err != nil {
			slog.Warn("Reaper delete pod failed", "pod_name", name, "err", err)
		}
	}
	slog.Debug("Reaper pass", "machines", len(active), "pods", len(pods), "ended", ended,
		"deleted", len(toDelete), "elapsed_ms", elapsedMS(start))
	a.logFleetStatus(ctx, len(active), len(pods))
	now := a.Now()
	if err := a.DB.PruneOAuth(ctx, now, now.Add(-oauthClientIdleTTL)); err != nil {
		slog.Warn("OAuth prune failed", "err", err)
	}
	if err := a.DB.PruneRefusals(ctx, now.Add(-refusalTTL)); err != nil {
		slog.Warn("Refusal prune failed", "err", err)
	}
	return nil
}
