// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

func TestDecide(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	machine := func(status internal.MCPMachineStatus, created time.Time) internal.MCPMachine {
		return internal.MCPMachine{Status: status, CreatedAt: created,
			LeaseDeadline: now.Add(10 * time.Minute), HardDeadline: now.Add(time.Hour)}
	}
	running := &internal.Pod{Phase: "Running", NodeName: "n1", CreationTime: ago(time.Hour)}

	expired := machine(internal.MCPMachineReady, ago(time.Hour))
	expired.LeaseDeadline = ago(time.Second)
	overHard := machine(internal.MCPMachineReady, ago(9*time.Hour))
	overHard.LeaseDeadline = ago(time.Second)
	overHard.HardDeadline = ago(time.Second)

	cases := []struct {
		name string
		m    internal.MCPMachine
		pod  *internal.Pod
		want reapAction
	}{
		{"healthy ready", machine(internal.MCPMachineReady, ago(time.Hour)), running, keep},
		{"lease expired", expired, running,
			reapAction{internal.MCPMachineFinished, internal.MCPFinishLeaseExpired, true}},
		{"hard deadline wins", overHard, running,
			reapAction{internal.MCPMachineFinished, internal.MCPFinishMaxLifetime, true}},
		{"young provisioning without pod", machine(internal.MCPMachineProvisioning, ago(30*time.Second)), nil, keep},
		{"old provisioning without pod", machine(internal.MCPMachineProvisioning, ago(61*time.Second)), nil,
			reapAction{internal.MCPMachineFailed, internal.MCPFinishPodFailed, false}},
		{"ready without pod", machine(internal.MCPMachineReady, ago(10*time.Second)), nil,
			reapAction{internal.MCPMachineFailed, internal.MCPFinishPodFailed, false}},
		{"pod failed", machine(internal.MCPMachineReady, ago(time.Hour)), &internal.Pod{Phase: "Failed", NodeName: "n1"},
			reapAction{internal.MCPMachineFailed, internal.MCPFinishPodFailed, true}},
		{"image pull backoff", machine(internal.MCPMachineProvisioning, ago(time.Minute)),
			&internal.Pod{Phase: "Pending", NodeName: "n1", CreationTime: ago(time.Minute),
				Containers: []internal.ContainerStatus{{Name: "runner", Waiting: true, WaitingReason: "ImagePullBackOff"}}},
			reapAction{internal.MCPMachineFailed, internal.MCPFinishPodFailed, true}},
		{"container creating is fine", machine(internal.MCPMachineProvisioning, ago(time.Minute)),
			&internal.Pod{Phase: "Pending", NodeName: "n1", CreationTime: ago(time.Minute),
				Containers: []internal.ContainerStatus{{Name: "runner", Waiting: true, WaitingReason: "ContainerCreating"}}},
			keep},
		{"unscheduled 1 min", machine(internal.MCPMachineProvisioning, ago(time.Minute)),
			&internal.Pod{Phase: "Pending", CreationTime: ago(time.Minute)}, keep},
		{"unscheduled 3 min", machine(internal.MCPMachineProvisioning, ago(3*time.Minute)),
			&internal.Pod{Phase: "Pending", CreationTime: ago(3 * time.Minute)},
			reapAction{internal.MCPMachineFailed, internal.MCPFinishNoCapacity, true}},
	}
	for _, c := range cases {
		if got := decide(c.m, c.pod, now); got != c.want {
			t.Errorf("%s: got %+v want %+v", c.name, got, c.want)
		}
	}
}

func TestReapOnce(t *testing.T) {
	e := newTestEnv(t)
	now := time.Now().UTC()
	put := func(name string, status internal.MCPMachineStatus, lease time.Time, pod *internal.Pod) {
		e.db.PutMachine(internal.MCPMachine{PodName: name, Status: status, CreatedAt: now.Add(-time.Hour),
			LeaseDeadline: lease, HardDeadline: now.Add(time.Hour)})
		if pod != nil {
			pod.Name = name
			pod.Workload = internal.WorkloadMCP
			e.kube.PodsByName[name] = *pod
		}
	}
	put("live", internal.MCPMachineReady, now.Add(time.Minute), &internal.Pod{Phase: "Running", NodeName: "n1"})
	put("expired", internal.MCPMachineReady, now.Add(-time.Second), &internal.Pod{Phase: "Running", NodeName: "n2"})
	put("released", internal.MCPMachineFinished, now, &internal.Pod{Phase: "Running", NodeName: "n3"})
	put("nopod", internal.MCPMachineReady, now.Add(time.Minute), nil)
	e.kube.PodsByName["stray"] = internal.Pod{Name: "stray", Workload: internal.WorkloadMCP, Phase: "Running"}
	e.kube.PodsByName["ci-pod"] = internal.Pod{Name: "ci-pod", Workload: internal.WorkloadCI, Phase: "Running"}
	e.kube.PodsByName["legacy-ci-pod"] = internal.Pod{Name: "legacy-ci-pod", Phase: "Running"}

	if err := e.app.reapOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	deleted := e.kube.Deleted()
	slices.Sort(deleted)
	if want := []string{"expired", "released", "stray"}; !slices.Equal(deleted, want) {
		t.Errorf("deleted %v want %v", deleted, want)
	}
	if m := e.db.Machine("expired"); m.Status != internal.MCPMachineFinished || *m.FinishReason != internal.MCPFinishLeaseExpired {
		t.Errorf("expired = %+v", m)
	}
	if m := e.db.Machine("nopod"); m.Status != internal.MCPMachineFailed || *m.FinishReason != internal.MCPFinishPodFailed {
		t.Errorf("nopod = %+v", m)
	}
	if m := e.db.Machine("live"); m.Status != internal.MCPMachineReady || m.K8sNode == nil || *m.K8sNode != "n1" {
		t.Errorf("live = %+v", m)
	}
}

func TestReapOnce_PrunesOldRefusals(t *testing.T) {
	e := newTestEnv(t)
	now := time.Now().UTC()
	for name, age := range map[string]time.Duration{"old": refusalTTL + time.Hour, "recent": time.Hour} {
		if err := e.db.InsertRefusal(context.Background(), name, "gh-1", "p/b", internal.MCPFinishQuota, now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	e.db.PutMachine(internal.MCPMachine{PodName: "had-keys", AgentKeyFP: "SHA256:x", Status: internal.MCPMachineFailed,
		CreatedAt: now.Add(-2 * refusalTTL)})
	if err := e.app.reapOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.db.Machines["old"]; ok {
		t.Error("old refusal kept")
	}
	for _, name := range []string{"recent", "had-keys"} {
		if _, ok := e.db.Machines[name]; !ok {
			t.Errorf("%s pruned", name)
		}
	}
}
