// SPDX-License-Identifier: MIT

package testutil

import (
	"context"
	"sync"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// FakeMCPDB satisfies internal.MCPDB with in-memory rows. WorkerNames stands
// in for the CI workers table in the name-uniqueness check.
type FakeMCPDB struct {
	mu sync.Mutex

	TokensByHash map[string]internal.MCPToken
	Machines     map[string]internal.MCPMachine
	WorkerNames  map[string]bool

	OnInsertMachine func(internal.MCPMachine) error
}

func NewFakeMCPDB() *FakeMCPDB {
	return &FakeMCPDB{
		TokensByHash: map[string]internal.MCPToken{},
		Machines:     map[string]internal.MCPMachine{},
		WorkerNames:  map[string]bool{},
	}
}

func (f *FakeMCPDB) Close() {}

func (f *FakeMCPDB) Machine(name string) internal.MCPMachine {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Machines[name]
}

func (f *FakeMCPDB) PutMachine(m internal.MCPMachine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Machines[m.PodName] = m
}

func (f *FakeMCPDB) GetTokenByHash(ctx context.Context, hash []byte) (internal.MCPToken, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.TokensByHash[string(hash)]
	return t, ok, nil
}

func (f *FakeMCPDB) countActiveLocked(tokenID string) int {
	n := 0
	for _, m := range f.Machines {
		if m.TokenID == tokenID && m.Status.Active() {
			n++
		}
	}
	return n
}

func (f *FakeMCPDB) CountActiveMachines(ctx context.Context, tokenID string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.countActiveLocked(tokenID), nil
}

func (f *FakeMCPDB) InsertMachine(ctx context.Context, m internal.MCPMachine) error {
	if f.OnInsertMachine != nil {
		if err := f.OnInsertMachine(m); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var tok *internal.MCPToken
	for _, t := range f.TokensByHash {
		if t.ID == m.TokenID {
			tok = &t
			break
		}
	}
	if tok != nil && f.countActiveLocked(m.TokenID) >= tok.MaxMachines {
		return internal.ErrMCPQuotaExceeded
	}
	if _, dup := f.Machines[m.PodName]; dup || f.WorkerNames[m.PodName] {
		return internal.ErrDuplicatePodName
	}
	m.Status = internal.MCPMachineProvisioning
	f.Machines[m.PodName] = m
	return nil
}

func (f *FakeMCPDB) GetMachine(ctx context.Context, podName string) (internal.MCPMachine, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.Machines[podName]
	return m, ok, nil
}

func (f *FakeMCPDB) GetMachineByPodTokenHash(ctx context.Context, hash []byte) (internal.MCPMachine, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.Machines {
		if string(m.PodTokenHash) == string(hash) {
			return m, true, nil
		}
	}
	return internal.MCPMachine{}, false, nil
}

func (f *FakeMCPDB) ListActiveMachines(ctx context.Context, tokenID string) ([]internal.MCPMachine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []internal.MCPMachine
	for _, m := range f.Machines {
		if m.TokenID == tokenID && m.Status.Active() {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *FakeMCPDB) ListActivePodNames(ctx context.Context) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]bool{}
	for _, m := range f.Machines {
		if m.Status.Active() {
			out[m.PodName] = true
		}
	}
	return out, nil
}

// update applies fn to an active machine, mirroring the status filter every
// lifecycle UPDATE carries.
func (f *FakeMCPDB) update(podName string, fn func(*internal.MCPMachine)) (internal.MCPMachine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.Machines[podName]
	if !ok || !m.Status.Active() {
		return internal.MCPMachine{}, internal.ErrMCPMachineNotActive
	}
	fn(&m)
	f.Machines[podName] = m
	return m, nil
}

func (f *FakeMCPDB) RenewLease(ctx context.Context, podName string, until time.Time, touchTunnel bool, now time.Time) (internal.MCPMachine, error) {
	return f.update(podName, func(m *internal.MCPMachine) {
		m.LeaseDeadline = internal.MCPRenewedLease(m.LeaseDeadline, m.HardDeadline, until)
		if touchTunnel {
			m.TunnelSeenAt = &now
		}
	})
}

func (f *FakeMCPDB) MarkReady(ctx context.Context, podName string, now time.Time) (internal.MCPMachine, error) {
	return f.update(podName, func(m *internal.MCPMachine) {
		m.Status = internal.MCPMachineReady
		if m.ReadyAt == nil {
			m.ReadyAt = &now
		}
		m.TunnelSeenAt = &now
	})
}

func (f *FakeMCPDB) FinishMachine(ctx context.Context, podName string, status internal.MCPMachineStatus, reason internal.MCPFinishReason, now time.Time) (internal.MCPMachine, error) {
	return f.update(podName, func(m *internal.MCPMachine) {
		m.Status = status
		m.FinishReason = &reason
		m.FinishedAt = &now
	})
}

func (f *FakeMCPDB) SetMachineNode(ctx context.Context, podName, node string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.Machines[podName]; ok {
		m.K8sNode = &node
		f.Machines[podName] = m
	}
	return nil
}

func (f *FakeMCPDB) LookupKeys(ctx context.Context, fingerprints []string) (map[string]internal.MCPKeyBinding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]internal.MCPKeyBinding{}
	for _, fp := range fingerprints {
		for _, m := range f.Machines {
			if !m.Status.Active() {
				continue
			}
			switch fp {
			case m.AgentKeyFP:
				out[fp] = internal.MCPKeyBinding{Role: internal.MCPKeyRoleAgent, PodName: m.PodName}
			case m.PodKeyFP:
				out[fp] = internal.MCPKeyBinding{Role: internal.MCPKeyRolePod, PodName: m.PodName}
			}
		}
	}
	return out, nil
}

func (f *FakeMCPDB) WithClaimedMachines(ctx context.Context, fn func(ctx context.Context, machines []internal.MCPMachine) error) error {
	f.mu.Lock()
	var active []internal.MCPMachine
	for _, m := range f.Machines {
		if m.Status.Active() {
			active = append(active, m)
		}
	}
	f.mu.Unlock()
	return fn(ctx, active)
}

var _ internal.MCPDB = (*FakeMCPDB)(nil)

// ProvisionMCPRunner records the spec, then defers to OnProvisionMCPRunner.
func (f *FakeKube) ProvisionMCPRunner(ctx context.Context, spec internal.MCPRunnerSpec) error {
	if !spec.Selector.Valid() {
		return internal.ErrEmptySelector
	}
	f.mu.Lock()
	f.ProvisionCalls = append(f.ProvisionCalls, spec.Name)
	f.MCPRunnerSpecs[spec.Name] = spec
	on := f.OnProvisionMCPRunner
	f.mu.Unlock()
	if on != nil {
		return on(spec)
	}
	return nil
}

// ProvisionedMCPRunner reads MCPRunnerSpecs under the lock.
func (f *FakeKube) ProvisionedMCPRunner(name string) (internal.MCPRunnerSpec, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.MCPRunnerSpecs[name]
	return s, ok
}
