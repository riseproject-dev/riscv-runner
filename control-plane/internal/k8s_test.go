// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// fakePod returns the pod the fake clientset stored under runnerName.
func fakePod(t *testing.T, k *K8sClient, runnerName string) *corev1.Pod {
	t.Helper()
	pod, err := k.cs.CoreV1().Pods("default").Get(context.Background(), runnerName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pod: %v", err)
	}
	return pod
}

func mustHaveEnv(t *testing.T, env []corev1.EnvVar, name, value string) {
	t.Helper()
	for _, e := range env {
		if e.Name == name {
			if e.Value != value {
				t.Errorf("env %s=%q want %q", name, e.Value, value)
			}
			return
		}
	}
	t.Errorf("env %s missing", name)
}

// makeNode returns a fake node with allocatable runner capacity, labelled from
// the given selector the way a real node is (board by the device plugin,
// provider by hand).
func makeNode(name string, sel NodeSelector, capacity int64) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: sel.Labels(),
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				"riseproject.com/runner": *resource.NewQuantity(capacity, resource.DecimalSI),
			},
		},
	}
}

// makePod returns a fake runner pod carrying the selector's labels, mirroring
// what ProvisionCIRunner stamps on real pods. nodeName is the node it landed on;
// "" means not yet scheduled, which only a Pending pod can be.
func makePod(name string, sel NodeSelector, nodeName string, phase corev1.PodPhase) *corev1.Pod {
	labels := map[string]string{"app": "rise-riscv-runner"}
	for k, v := range sel.Labels() {
		labels[k] = v
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels:    labels,
		},
		Spec:   corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func TestAvailableSlots_TotalMinusActive(t *testing.T) {
	scw := NodeSelector{Board: BoardScalewayEMRV1, Provider: ProviderScaleway}
	cs := fake.NewSimpleClientset(
		makeNode("n1", scw, 3),
		makeNode("n2", scw, 2),
		makeNode("other", NodeSelector{Board: BoardSpacemitK1, Provider: ProviderCloudV10x}, 5), // different board, ignored
		makePod("p1", scw, "n1", corev1.PodPending),
		makePod("p2", scw, "n2", corev1.PodRunning),
		makePod("p3", scw, "n1", corev1.PodSucceeded), // terminal, doesn't count
		makePod("po", NodeSelector{Board: BoardSpacemitK1, Provider: ProviderCloudV10x}, "other", corev1.PodRunning),
	)
	k := NewK8sClientFromInterface(cs)
	cap, err := k.AvailableSlots(context.Background(), NodeSelector{Board: "scaleway-em-rv1", Provider: ProviderScaleway})
	if err != nil {
		t.Fatalf("AvailableSlots: %v", err)
	}
	if cap.Total != 5 || cap.Active != 2 || cap.Available != 3 {
		t.Errorf("got %+v, want {Total:5 Active:2 Available:3}", cap)
	}
}

func TestAvailableSlots_ActiveByEntity(t *testing.T) {
	sel := NodeSelector{Board: BoardScalewayEMRV1, Provider: ProviderScaleway}
	p1 := makePod("p1", sel, "n1", corev1.PodRunning)
	p1.Labels["riseproject.dev/entity_id"] = "42"
	p1.Labels["riseproject.dev/entity_name"] = "orga"
	p2 := makePod("p2", sel, "", corev1.PodPending)
	p2.Labels["riseproject.dev/entity_id"] = "42"
	p2.Labels["riseproject.dev/entity_name"] = "orga"
	p3 := makePod("p3", sel, "n1", corev1.PodRunning)
	p3.Labels["riseproject.dev/entity_id"] = "84"
	p3.Labels["riseproject.dev/entity_name"] = "orgb"
	terminal := makePod("done", sel, "n1", corev1.PodSucceeded)
	terminal.Labels["riseproject.dev/entity_id"] = "84"
	terminal.Labels["riseproject.dev/entity_name"] = "orgb"

	k := NewK8sClientFromInterface(fake.NewSimpleClientset(makeNode("n1", sel, 5), p1, p2, p3, terminal))
	got, err := k.AvailableSlots(context.Background(), sel)
	if err != nil {
		t.Fatalf("AvailableSlots: %v", err)
	}
	want := Capacity{
		Total: 5, Active: 3, Available: 2,
		ActiveByEntity: map[int64]int{42: 2, 84: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestAvailableSlots_MissingAndInvalidEntityLabelsStillConsumeCapacity(t *testing.T) {
	sel := NodeSelector{Board: BoardScalewayEMRV1, Provider: ProviderScaleway}
	missing := makePod("missing", sel, "n1", corev1.PodRunning)
	invalid := makePod("invalid", sel, "n1", corev1.PodRunning)
	invalid.Labels["riseproject.dev/entity_id"] = "invalid"
	invalid.Labels["riseproject.dev/entity_name"] = "wrong"
	k := NewK8sClientFromInterface(fake.NewSimpleClientset(makeNode("n1", sel, 3), missing, invalid))

	got, err := k.AvailableSlots(context.Background(), sel)
	if err != nil {
		t.Fatalf("AvailableSlots: %v", err)
	}
	if got.Active != 2 || got.Available != 1 || len(got.ActiveByEntity) != 0 {
		t.Fatalf("got %+v, want two active and no attributed entities", got)
	}
}

func TestAvailableSlots_EntityNameDoesNotSplitEntityID(t *testing.T) {
	sel := NodeSelector{Board: BoardScalewayEMRV1, Provider: ProviderScaleway}
	p1 := makePod("p1", sel, "n1", corev1.PodRunning)
	p1.Labels["riseproject.dev/entity_id"] = "42"
	p1.Labels["riseproject.dev/entity_name"] = "correct"
	p2 := makePod("p2", sel, "n1", corev1.PodRunning)
	p2.Labels["riseproject.dev/entity_id"] = "42"
	p2.Labels["riseproject.dev/entity_name"] = "stale"
	k := NewK8sClientFromInterface(fake.NewSimpleClientset(makeNode("n1", sel, 3), p1, p2))

	got, err := k.AvailableSlots(context.Background(), sel)
	if err != nil {
		t.Fatalf("AvailableSlots: %v", err)
	}
	if got.ActiveByEntity[42] != 2 || len(got.ActiveByEntity) != 1 {
		t.Fatalf("got histogram %v, want entity 42 with two runners", got.ActiveByEntity)
	}
}

func TestAvailableSlots_MeasuredPerSelector(t *testing.T) {
	cloudv := NodeSelector{Board: BoardSpacemitK1, Provider: ProviderCloudV10x}
	mengzhuo := NodeSelector{Board: BoardSpacemitK1, Provider: ProviderMengZhuo}
	cs := fake.NewSimpleClientset(
		makeNode("c1", cloudv, 4),
		makeNode("m1", mengzhuo, 1),
		makePod("cp1", cloudv, "c1", corev1.PodRunning),
	)
	k := NewK8sClientFromInterface(cs)

	tests := []struct {
		sel  NodeSelector
		want Capacity
	}{
		{
			sel: cloudv,
			want: Capacity{Total: 4, Active: 1, Available: 3,
				ActiveByEntity: map[int64]int{}},
		},
		{
			sel: mengzhuo,
			want: Capacity{Total: 1, Active: 0, Available: 1,
				ActiveByEntity: map[int64]int{}},
		},
	}
	for _, tt := range tests {
		got, err := k.AvailableSlots(context.Background(), tt.sel)
		if err != nil {
			t.Fatalf("AvailableSlots(%+v): %v", tt.sel, err)
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%+v: got %+v, want %+v", tt.sel, got, tt.want)
		}
	}
}

// Another selector's capacity and pods stay excluded.
func TestAvailableSlots_OtherBoardExcluded(t *testing.T) {
	k1 := NodeSelector{Board: BoardSpacemitK1, Provider: ProviderCloudV10x}
	k3 := NodeSelector{Board: BoardSpacemitK3, Provider: ProviderISCAS}
	cs := fake.NewSimpleClientset(
		makeNode("k1n", k1, 4),
		makeNode("k3n", k3, 2),
		makePod("k3p", k3, "k3n", corev1.PodRunning),
	)
	k := NewK8sClientFromInterface(cs)

	got, err := k.AvailableSlots(context.Background(), k1)
	if err != nil {
		t.Fatalf("AvailableSlots: %v", err)
	}
	if want := (Capacity{Total: 4, Active: 0, Available: 4, ActiveByEntity: map[int64]int{}}); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// TestEmptySelectorRejected: an empty selector matches every node, so both
// entry points must refuse it rather than place a runner anywhere.
func TestEmptySelectorRejected(t *testing.T) {
	k := NewK8sClientFromInterface(fake.NewSimpleClientset())
	if _, err := k.AvailableSlots(context.Background(), NodeSelector{}); !errors.Is(err, ErrEmptySelector) {
		t.Errorf("AvailableSlots(nil) err=%v, want ErrEmptySelector", err)
	}
	if err := k.ProvisionCIRunner(context.Background(), ciSpec("r", PullIfNotPresent, NodeSelector{}, Entity{ID: 1})); !errors.Is(err, ErrEmptySelector) {
		t.Errorf("ProvisionCIRunner(empty) err=%v, want ErrEmptySelector", err)
	}
}

func TestAvailableSlots_NoMatchingNodes(t *testing.T) {
	k := NewK8sClientFromInterface(fake.NewSimpleClientset())
	cap, err := k.AvailableSlots(context.Background(), NodeSelector{Board: "scaleway-em-rv1", Provider: ProviderScaleway})
	if err != nil {
		t.Fatalf("AvailableSlots: %v", err)
	}
	if cap.Total != 0 || cap.Active != 0 || cap.Available != 0 {
		t.Errorf("got %+v, want zero", cap)
	}
}

func TestListPods_FiltersByAppLabel(t *testing.T) {
	cs := fake.NewSimpleClientset(
		makePod("r1", NodeSelector{Board: BoardScalewayEMRV1, Provider: ProviderScaleway}, "n1", corev1.PodRunning),
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "noise", Namespace: "default",
				Labels: map[string]string{"app": "something-else"},
			},
		},
	)
	k := NewK8sClientFromInterface(cs)
	pods, err := k.ListPods(context.Background())
	if err != nil {
		t.Fatalf("ListPods: %v", err)
	}
	if len(pods) != 1 || pods[0].Name != "r1" {
		t.Errorf("filter failed: %+v", pods)
	}
}

func TestDeletePod_404IsSilentSuccess(t *testing.T) {
	cs := fake.NewSimpleClientset()
	k := NewK8sClientFromInterface(cs)
	if err := k.DeletePod(context.Background(), "nope"); err != nil {
		t.Fatalf("expected nil on 404, got %v", err)
	}
}

func TestDeletePod_Deletes(t *testing.T) {
	cs := fake.NewSimpleClientset(makePod("p", NodeSelector{Board: BoardScalewayEMRV1, Provider: ProviderScaleway}, "n1", corev1.PodSucceeded))
	k := NewK8sClientFromInterface(cs)
	if err := k.DeletePod(context.Background(), "p"); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	if _, err := cs.CoreV1().Pods("default").Get(context.Background(), "p", metav1.GetOptions{}); err == nil {
		t.Fatalf("pod should be gone")
	}
}

func TestKillPod_PatchesActiveDeadlineSeconds(t *testing.T) {
	cs := fake.NewSimpleClientset(makePod("p", NodeSelector{Board: BoardScalewayEMRV1, Provider: ProviderScaleway}, "n1", corev1.PodRunning))
	k := NewK8sClientFromInterface(cs)
	if err := k.KillPod(context.Background(), "p"); err != nil {
		t.Fatalf("KillPod: %v", err)
	}
	got, err := cs.CoreV1().Pods("default").Get(context.Background(), "p", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.ActiveDeadlineSeconds == nil || *got.Spec.ActiveDeadlineSeconds != 1 {
		t.Errorf("activeDeadlineSeconds=%v want 1", got.Spec.ActiveDeadlineSeconds)
	}
}

func TestKillPod_404IsSilentSuccess(t *testing.T) {
	cs := fake.NewSimpleClientset()
	k := NewK8sClientFromInterface(cs)
	if err := k.KillPod(context.Background(), "nope"); err != nil {
		t.Fatalf("expected nil on 404, got %v", err)
	}
}

func TestGetPodEvents_SortedAscending(t *testing.T) {
	t1 := time.Now().Add(-10 * time.Minute)
	t2 := t1.Add(5 * time.Minute)
	// fake clientset doesn't honour the FieldSelector — only seed events
	// that involve the target pod so we exercise the sort path cleanly.
	cs := fake.NewSimpleClientset(
		&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e2", Namespace: "default"},
			InvolvedObject: corev1.ObjectReference{Name: "p"},
			Type:           "Warning",
			Reason:         "Late",
			LastTimestamp:  metav1.Time{Time: t2},
		},
		&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e1", Namespace: "default"},
			InvolvedObject: corev1.ObjectReference{Name: "p"},
			Type:           "Normal",
			Reason:         "Early",
			LastTimestamp:  metav1.Time{Time: t1},
		},
	)
	k := NewK8sClientFromInterface(cs)
	evs, err := k.GetPodEvents(context.Background(), "p")
	if err != nil {
		t.Fatalf("GetPodEvents: %v", err)
	}
	if len(evs) != 2 {
		t.Fatalf("len=%d want 2", len(evs))
	}
	if evs[0].Reason != "Early" || evs[1].Reason != "Late" {
		t.Errorf("not sorted ascending: %v", evs)
	}
}

func TestGetPodEvents_FallsBackToEventTime(t *testing.T) {
	t1 := time.Now().Add(-1 * time.Minute)
	cs := fake.NewSimpleClientset(
		&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e", Namespace: "default"},
			InvolvedObject: corev1.ObjectReference{Name: "p"},
			EventTime:      metav1.MicroTime{Time: t1},
			Type:           "Normal",
			Reason:         "X",
		},
	)
	k := NewK8sClientFromInterface(cs)
	evs, err := k.GetPodEvents(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].LastSeen == nil {
		t.Fatalf("expected EventTime to become LastSeen: %+v", evs)
	}
}

func TestConvertPod_CapturesContainerStates(t *testing.T) {
	now := metav1.Now()
	finished := metav1.NewTime(now.Time.Add(1 * time.Minute))
	exit := int32(137)
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"},
		Spec:       corev1.PodSpec{NodeName: "node-1"},
		Status: corev1.PodStatus{
			Phase:   corev1.PodFailed,
			Message: "container failed",
			Reason:  "OOMKilled",
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "runner",
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode:   exit,
						Reason:     "OOMKilled",
						Message:    "out of memory",
						FinishedAt: finished,
					},
				},
			}, {
				Name: "init",
				State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: "backoff",
					},
				},
			}, {
				Name: "running",
				State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{StartedAt: now},
				},
			}},
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodReady, Status: corev1.ConditionTrue,
				LastTransitionTime: now,
			}},
		},
	}
	out := convertPod(p)
	if out.Phase != "Failed" || out.NodeName != "node-1" || out.Message != "container failed" {
		t.Errorf("pod fields wrong: %+v", out)
	}
	if out.ReadyTransition == nil {
		t.Errorf("ReadyTransition not captured")
	}
	if len(out.Containers) != 3 {
		t.Fatalf("expected 3 containers, got %d", len(out.Containers))
	}
	for _, cs := range out.Containers {
		switch cs.Name {
		case "runner":
			if !cs.Terminated || cs.ExitCode == nil || *cs.ExitCode != 137 || cs.Reason != "OOMKilled" {
				t.Errorf("runner state wrong: %+v", cs)
			}
		case "init":
			if !cs.Waiting || cs.WaitingReason != "ImagePullBackOff" {
				t.Errorf("init state wrong: %+v", cs)
			}
		case "running":
			if !cs.Running || cs.RunningStarted == nil {
				t.Errorf("running state wrong: %+v", cs)
			}
		}
	}
}

func TestPod_FinishedAtReturnsLatest(t *testing.T) {
	t1 := time.Now().Add(-5 * time.Minute)
	t2 := t1.Add(2 * time.Minute) // later
	p := Pod{Containers: []ContainerStatus{
		{Name: "a", Terminated: true, TerminatedAt: &t1},
		{Name: "b", Terminated: true, TerminatedAt: &t2},
	}}
	got := p.FinishedAt()
	if got == nil || !got.Equal(t2) {
		t.Errorf("FinishedAt=%v want %v", got, t2)
	}
}

func TestPod_FinishedAtNilWhenNotTerminated(t *testing.T) {
	p := Pod{Containers: []ContainerStatus{{Name: "a", Running: true}}}
	if p.FinishedAt() != nil {
		t.Errorf("expected nil")
	}
}

func TestPod_RunnerStartedAtFromRunner(t *testing.T) {
	start := time.Now().Add(-1 * time.Minute)
	p := Pod{Containers: []ContainerStatus{
		{Name: "init", Running: false},
		{Name: "runner", Running: true, RunningStarted: &start},
	}}
	got := p.RunnerStartedAt()
	if got == nil || !got.Equal(start) {
		t.Errorf("RunnerStartedAt=%v want %v", got, start)
	}
}

func TestPod_RunnerStartedAtFallsBackToReady(t *testing.T) {
	ready := time.Now()
	p := Pod{ReadyTransition: &ready}
	got := p.RunnerStartedAt()
	if got == nil || !got.Equal(ready) {
		t.Errorf("RunnerStartedAt=%v want %v", got, ready)
	}
}

func TestEventTime_PrefersLastOverFirst(t *testing.T) {
	t1 := time.Now()
	t2 := t1.Add(time.Minute)
	ev := PodEvent{FirstSeen: &t1, LastSeen: &t2}
	got := eventTime(ev)
	if got == nil || !got.Equal(t2) {
		t.Errorf("got %v want %v", got, t2)
	}
}

func TestEventTime_FirstWhenLastNil(t *testing.T) {
	t1 := time.Now()
	ev := PodEvent{FirstSeen: &t1}
	got := eventTime(ev)
	if got == nil || !got.Equal(t1) {
		t.Errorf("got %v want %v", got, t1)
	}
}

func TestEventTime_NilWhenBothMissing(t *testing.T) {
	if eventTime(PodEvent{}) != nil {
		t.Error("expected nil")
	}
}

// legacyPod is a runner pod as the pre-selector binary created it: board label
// only, no riseproject.dev/provider.
func legacyPod(name, board, nodeName string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{"app": "rise-riscv-runner", "riseproject.dev/board": board},
		},
		Spec:   corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{Phase: phase},
	}
}

// TestAvailableSlots_CountsLegacyPods: runners started before the provider
// label existed still occupy their node, so they must count as active or the
// scheduler will try to double-book that node.
func TestAvailableSlots_CountsLegacyPods(t *testing.T) {
	sel := NodeSelector{Board: BoardSpacemitK3, Provider: ProviderISCAS}
	cs := fake.NewSimpleClientset(
		makeNode("n1", sel, 1),
		legacyPod("old-runner", BoardSpacemitK3, "n1", corev1.PodRunning),
	)
	k := NewK8sClientFromInterface(cs)

	got, err := k.AvailableSlots(context.Background(), sel)
	if err != nil {
		t.Fatalf("AvailableSlots: %v", err)
	}
	if got.Total != 1 || got.Active != 1 || got.Available != 0 {
		t.Errorf("got %+v, want {Total:1 Active:1 Available:0}", got)
	}
}

// A legacy pod on another pool's node must not be counted here.
func TestAvailableSlots_LegacyPodOnOtherPoolIgnored(t *testing.T) {
	k3 := NodeSelector{Board: BoardSpacemitK3, Provider: ProviderISCAS}
	cs := fake.NewSimpleClientset(
		makeNode("k3-node", k3, 1),
		makeNode("k1-node", NodeSelector{Board: BoardSpacemitK1, Provider: ProviderCloudV10x}, 1),
		legacyPod("old-runner", BoardSpacemitK1, "k1-node", corev1.PodRunning),
	)
	k := NewK8sClientFromInterface(cs)

	got, err := k.AvailableSlots(context.Background(), k3)
	if err != nil {
		t.Fatalf("AvailableSlots: %v", err)
	}
	if got.Total != 1 || got.Active != 0 || got.Available != 1 {
		t.Errorf("got %+v, want {Total:1 Active:0 Available:1}", got)
	}
}

// A board-only pod that has not been scheduled yet has no node to attribute it
// to, so it must be counted via its labels despite lacking the provider label.
func TestAvailableSlots_CountsUnscheduledLegacyPod(t *testing.T) {
	sel := NodeSelector{Board: BoardSpacemitK3, Provider: ProviderISCAS}
	cs := fake.NewSimpleClientset(
		makeNode("n1", sel, 1),
		legacyPod("old-pending", BoardSpacemitK3, "", corev1.PodPending),
	)
	k := NewK8sClientFromInterface(cs)

	got, err := k.AvailableSlots(context.Background(), sel)
	if err != nil {
		t.Fatalf("AvailableSlots: %v", err)
	}
	if want := (Capacity{Total: 1, Active: 1, Available: 0, ActiveByEntity: map[int64]int{}}); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// An unscheduled pod has no node yet, so it is counted via its labels.
func TestAvailableSlots_CountsNonTerminalPhasesConservatively(t *testing.T) {
	sel := NodeSelector{Board: BoardSpacemitK3, Provider: ProviderISCAS}
	cs := fake.NewSimpleClientset(
		makeNode("n1", sel, 4),
		makePod("new", sel, "", corev1.PodPhase("")),
		makePod("unknown", sel, "n1", corev1.PodUnknown),
		makePod("failed", sel, "n1", corev1.PodFailed),
		makePod("succeeded", sel, "n1", corev1.PodSucceeded),
	)
	k := NewK8sClientFromInterface(cs)

	got, err := k.AvailableSlots(context.Background(), sel)
	if err != nil {
		t.Fatalf("AvailableSlots: %v", err)
	}
	if got.Active != 2 || got.Available != 2 {
		t.Errorf("got %+v, want Active:2 Available:2", got)
	}
}

func TestAvailableSlots_CountsUnscheduledPod(t *testing.T) {
	sel := NodeSelector{Board: BoardSpacemitK3, Provider: ProviderISCAS}
	cs := fake.NewSimpleClientset(makeNode("n1", sel, 1), makePod("new", sel, "", corev1.PodPending))
	k := NewK8sClientFromInterface(cs)

	got, err := k.AvailableSlots(context.Background(), sel)
	if err != nil {
		t.Fatalf("AvailableSlots: %v", err)
	}
	if got.Active != 1 || got.Available != 0 {
		t.Errorf("got %+v, want Active:1 Available:0", got)
	}
}

// TestListPods_Workload lets callers tell the workloads apart, including CI
// pods created before the workload label existed.
func TestListPods_Workload(t *testing.T) {
	k := NewK8sClientFromInterface(fake.NewSimpleClientset())
	ctx := context.Background()
	if err := k.ProvisionCIRunner(ctx, ciSpec("ci", PullIfNotPresent, NodeSelector{Board: BoardSpacemitK1}, Entity{ID: 1})); err != nil {
		t.Fatal(err)
	}
	if err := k.ProvisionMCPRunner(ctx, MCPRunnerSpec{RunnerSpec: RunnerSpec{Name: "mcp", Selector: NodeSelector{Board: BoardSpacemitK1}}, HardDeadline: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	pods, err := k.ListPods(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range pods {
		got[p.Name] = p.Workload
	}
	if got["ci"] != WorkloadCI || got["mcp"] != WorkloadMCP {
		t.Errorf("workloads %v", got)
	}
}

func TestConvertNode(t *testing.T) {
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	n := convertNode(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{
			"kubernetes.io/arch": "riscv64", LabelBoard: BoardSpacemitK1, LabelProvider: ProviderISCAS}},
		Spec: corev1.NodeSpec{Unschedulable: true},
		Status: corev1.NodeStatus{
			NodeInfo:    corev1.NodeSystemInfo{KernelVersion: "6.6"},
			Allocatable: corev1.ResourceList{"riseproject.com/runner": resource.MustParse("1")},
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(since)}},
		},
	})
	if !n.IsRunner() || n.Board != BoardSpacemitK1 || n.Provider != ProviderISCAS || n.Kernel != "6.6" ||
		!n.Cordoned || !n.Ready || n.Slots != 1 || !n.ReadySince.Equal(since) {
		t.Errorf("node = %+v", n)
	}
	if n := convertNode(&corev1.Node{}); n.IsRunner() || n.Ready || n.Slots != 0 || n.ReadySince != nil {
		t.Errorf("empty node = %+v", n)
	}
}
