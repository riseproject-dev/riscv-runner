// SPDX-License-Identifier: MIT

package testutil

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// FakeMCPDB satisfies internal.MCPDB with in-memory rows.
type FakeMCPDB struct {
	mu sync.Mutex

	// TokensByGitHubID are the users who signed in, or were set up before.
	TokensByGitHubID map[int64]internal.MCPToken
	Machines         map[string]internal.MCPMachine
	OAuthClients     map[string]internal.MCPOAuthClient
	// OAuthRequests and OAuthCodes are keyed by state hash.
	OAuthRequests map[string]internal.MCPOAuthRequest
	OAuthCodes    map[string][]byte
	OAuthGrants   []internal.MCPOAuthGrant

	OnInsertMachine func(internal.MCPMachine) error
}

func NewFakeMCPDB() *FakeMCPDB {
	return &FakeMCPDB{
		TokensByGitHubID: map[int64]internal.MCPToken{},
		Machines:         map[string]internal.MCPMachine{},
		OAuthClients:     map[string]internal.MCPOAuthClient{},
		OAuthRequests:    map[string]internal.MCPOAuthRequest{},
		OAuthCodes:       map[string][]byte{},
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

func (f *FakeMCPDB) tokenLocked(id string) (internal.MCPToken, bool) {
	for _, t := range f.TokensByGitHubID {
		if t.ID == id {
			return t, true
		}
	}
	return internal.MCPToken{}, false
}

func (f *FakeMCPDB) EnsureGitHubToken(ctx context.Context, githubID int64, login string) (internal.MCPToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.TokensByGitHubID[githubID]
	if !ok {
		t.ID = fmt.Sprintf("gh-%d", githubID)
	}
	t.Description, t.GitHubID = "GitHub user "+login, githubID
	f.TokensByGitHubID[githubID] = t
	return t, nil
}

func (f *FakeMCPDB) GetTokenByAccessHash(ctx context.Context, hash []byte) (internal.MCPToken, time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, g := range f.OAuthGrants {
		if bytes.Equal(g.AccessHash, hash) {
			for id, t := range f.TokensByGitHubID {
				if t.ID == g.TokenID {
					t.GitHubID = id
					return t, g.AccessExpiresAt, true, nil
				}
			}
		}
	}
	return internal.MCPToken{}, time.Time{}, false, nil
}

func (f *FakeMCPDB) InsertOAuthClient(ctx context.Context, c internal.MCPOAuthClient) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.OAuthClients[c.ID]; !ok {
		f.OAuthClients[c.ID] = c
	}
	return nil
}

func (f *FakeMCPDB) GetOAuthClient(ctx context.Context, id string) (internal.MCPOAuthClient, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.OAuthClients[id]
	return c, ok, nil
}

func (f *FakeMCPDB) InsertOAuthRequest(ctx context.Context, r internal.MCPOAuthRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.OAuthRequests[string(r.StateHash)] = r
	return nil
}

func (f *FakeMCPDB) GetOAuthRequest(ctx context.Context, stateHash []byte, now time.Time) (internal.MCPOAuthRequest, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.OAuthRequests[string(stateHash)]
	if !ok || f.OAuthCodes[string(stateHash)] != nil || !r.ExpiresAt.After(now) {
		return internal.MCPOAuthRequest{}, false, nil
	}
	return r, true, nil
}

func (f *FakeMCPDB) SetOAuthRequestUser(ctx context.Context, stateHash []byte, tokenID, githubLogin string, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.OAuthRequests[string(stateHash)]
	if !ok || r.TokenID != "" || !r.ExpiresAt.After(now) {
		return false, nil
	}
	r.TokenID, r.GitHubLogin = tokenID, githubLogin
	f.OAuthRequests[string(stateHash)] = r
	return true, nil
}

func (f *FakeMCPDB) SetOAuthRequestCode(ctx context.Context, stateHash, codeHash []byte, expiresAt, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.OAuthRequests[string(stateHash)]
	if !ok || r.TokenID == "" || f.OAuthCodes[string(stateHash)] != nil || !r.ExpiresAt.After(now) {
		return false, nil
	}
	r.ExpiresAt = expiresAt
	f.OAuthRequests[string(stateHash)] = r
	f.OAuthCodes[string(stateHash)] = codeHash
	return true, nil
}

func (f *FakeMCPDB) DeleteOAuthRequest(ctx context.Context, stateHash []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.OAuthRequests, string(stateHash))
	delete(f.OAuthCodes, string(stateHash))
	return nil
}

func (f *FakeMCPDB) TakeOAuthRequestByCode(ctx context.Context, codeHash []byte, now time.Time) (internal.MCPOAuthRequest, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for state, h := range f.OAuthCodes {
		if !bytes.Equal(h, codeHash) {
			continue
		}
		r := f.OAuthRequests[state]
		delete(f.OAuthRequests, state)
		delete(f.OAuthCodes, state)
		return r, r.ExpiresAt.After(now), nil
	}
	return internal.MCPOAuthRequest{}, false, nil
}

func (f *FakeMCPDB) InsertOAuthGrant(ctx context.Context, g internal.MCPOAuthGrant, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.tokenLocked(g.TokenID); !ok || t.Disabled {
		return fmt.Errorf("token %q not found or disabled", g.TokenID)
	}
	f.OAuthGrants = append(f.OAuthGrants, g)
	return nil
}

func (f *FakeMCPDB) RotateOAuthGrant(ctx context.Context, refreshHash []byte, g internal.MCPOAuthGrant, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, cur := range f.OAuthGrants {
		if !bytes.Equal(cur.RefreshHash, refreshHash) || cur.ClientID != g.ClientID || !cur.RefreshExpiresAt.After(now) {
			continue
		}
		if t, ok := f.tokenLocked(cur.TokenID); !ok || t.Disabled {
			return false, nil
		}
		g.TokenID = cur.TokenID
		f.OAuthGrants[i] = g
		return true, nil
	}
	return false, nil
}

func (f *FakeMCPDB) PruneOAuth(ctx context.Context, now, clientsBefore time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for state, r := range f.OAuthRequests {
		if !r.ExpiresAt.After(now) {
			delete(f.OAuthRequests, state)
			delete(f.OAuthCodes, state)
		}
	}
	f.OAuthGrants = slices.DeleteFunc(f.OAuthGrants, func(g internal.MCPOAuthGrant) bool {
		return !g.RefreshExpiresAt.After(now)
	})
	for id, c := range f.OAuthClients {
		used := slices.ContainsFunc(f.OAuthGrants, func(g internal.MCPOAuthGrant) bool { return g.ClientID == id })
		for _, r := range f.OAuthRequests {
			used = used || r.ClientID == id
		}
		if !used && c.CreatedAt.Before(clientsBefore) {
			delete(f.OAuthClients, id)
		}
	}
	return nil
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

func (f *FakeMCPDB) InsertMachine(ctx context.Context, m internal.MCPMachine, maxMachines int) error {
	if f.OnInsertMachine != nil {
		if err := f.OnInsertMachine(m); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.countActiveLocked(m.TokenID) >= maxMachines {
		return internal.ErrMCPQuotaExceeded
	}
	if _, dup := f.Machines[m.PodName]; dup {
		return internal.ErrDuplicatePodName
	}
	m.Status = internal.MCPMachineProvisioning
	f.Machines[m.PodName] = m
	return nil
}

func (f *FakeMCPDB) InsertRefusal(ctx context.Context, podName, tokenID, config string, reason internal.MCPFinishReason, now time.Time) error {
	f.PutMachine(internal.MCPMachine{
		PodName: podName, TokenID: tokenID, Config: config, Status: internal.MCPMachineFailed,
		CreatedAt: now, LeaseDeadline: now, HardDeadline: now, FinishedAt: &now, FinishReason: &reason,
	})
	return nil
}

func (f *FakeMCPDB) PruneRefusals(ctx context.Context, before time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name, m := range f.Machines {
		if m.Status == internal.MCPMachineFailed && m.AgentKeyFP == "" && m.CreatedAt.Before(before) {
			delete(f.Machines, name)
		}
	}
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
