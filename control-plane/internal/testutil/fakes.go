// SPDX-License-Identifier: MIT

package testutil

import (
	"context"
	"sync"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// FakeKube satisfies internal.KubeClient with in-memory state. Pods are
// addressable by name; the SlotsByPool map drives AvailableSlots, keyed by
// NodeSelector.Key().
type FakeKube struct {
	mu sync.Mutex

	PodsByName           map[string]internal.Pod
	NodesByName          map[string]internal.Node
	EventsByPod          map[string][]internal.PodEvent
	LogsByPod            map[string]string
	SlotsByPool          map[string]int
	ActiveByEntityByPool map[string]map[int64]int
	SlotCalls            map[string]int

	// ProvisionCalls lists every Provision*Runner call in order; the specs
	// are kept per workload, keyed by pod name. Provisioning does not add a
	// pod to PodsByName.
	ProvisionCalls []string
	CIRunnerSpecs  map[string]internal.CIRunnerSpec
	MCPRunnerSpecs map[string]internal.MCPRunnerSpec

	DeleteCalls      []string
	ForceDeleteCalls []string
	KillCalls        []string

	OnProvisionCIRunner  func(spec internal.CIRunnerSpec) error
	OnProvisionMCPRunner func(spec internal.MCPRunnerSpec) error
	OnGetPodEvents       func(podName string) ([]internal.PodEvent, error)
	OnListNodes          func() ([]internal.Node, error)
}

// NewFakeKube allocates the maps so callers can mutate them directly.
func NewFakeKube() *FakeKube {
	return &FakeKube{
		PodsByName:           map[string]internal.Pod{},
		NodesByName:          map[string]internal.Node{},
		EventsByPod:          map[string][]internal.PodEvent{},
		LogsByPod:            map[string]string{},
		SlotsByPool:          map[string]int{},
		ActiveByEntityByPool: map[string]map[int64]int{},
		SlotCalls:            map[string]int{},
		CIRunnerSpecs:        map[string]internal.CIRunnerSpec{},
		MCPRunnerSpecs:       map[string]internal.MCPRunnerSpec{},
	}
}

// Deleted reads DeleteCalls under the lock, for tests whose deletes happen
// on other goroutines.
func (f *FakeKube) Deleted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.DeleteCalls...)
}

func (f *FakeKube) ListPods(ctx context.Context) ([]internal.Pod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]internal.Pod, 0, len(f.PodsByName))
	for _, p := range f.PodsByName {
		out = append(out, p)
	}
	return out, nil
}

func (f *FakeKube) GetPodEvents(ctx context.Context, podName string) ([]internal.PodEvent, error) {
	if f.OnGetPodEvents != nil {
		return f.OnGetPodEvents(podName)
	}
	return f.EventsByPod[podName], nil
}

func (f *FakeKube) GetPodLogs(ctx context.Context, podName, container string) (string, error) {
	return f.LogsByPod[podName], nil
}

func (f *FakeKube) DeletePod(ctx context.Context, podName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.DeleteCalls = append(f.DeleteCalls, podName)
	delete(f.PodsByName, podName)
	return nil
}

func (f *FakeKube) ForceDeletePod(ctx context.Context, podName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ForceDeleteCalls = append(f.ForceDeleteCalls, podName)
	delete(f.PodsByName, podName)
	return nil
}

func (f *FakeKube) ListNodes(ctx context.Context) ([]internal.Node, error) {
	if f.OnListNodes != nil {
		return f.OnListNodes()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]internal.Node, 0, len(f.NodesByName))
	for _, n := range f.NodesByName {
		out = append(out, n)
	}
	return out, nil
}

func (f *FakeKube) KillPod(ctx context.Context, podName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.KillCalls = append(f.KillCalls, podName)
	return nil
}

// AvailableSlots keys on the full selector so tests can give each selector its
// own budget. The real client measures capacity per board while the provider
// label is still being rolled out, so per-provider budgets here are a test
// convenience, not a statement about production behaviour.
func (f *FakeKube) AvailableSlots(ctx context.Context, sel internal.NodeSelector) (internal.Capacity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !sel.Valid() {
		return internal.Capacity{}, internal.ErrEmptySelector
	}
	key := sel.Key()
	f.SlotCalls[key]++
	return internal.Capacity{
		Total: f.SlotsByPool[key], Available: f.SlotsByPool[key], ActiveByEntity: f.ActiveByEntityByPool[key],
	}, nil
}

var _ internal.KubeClient = (*FakeKube)(nil)
