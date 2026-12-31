// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

const nameReservationTries = 5

type machineKeys struct {
	agent, pod, host keyPair
	podToken         string
	podTokenHash     []byte
}

// generateMachineKeys runs the three key generations in parallel. RSA 4096
// takes up to a few seconds each, which is why the container gets 2 vCPU.
func (a *App) generateMachineKeys() (machineKeys, error) {
	var mk machineKeys
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i, dst := range []*keyPair{&mk.agent, &mk.pod, &mk.host} {
		wg.Go(func() {
			*dst, errs[i] = newKeyPair(a.Config.KeyType)
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return machineKeys{}, fmt.Errorf("generate keys: %w", err)
	}
	var err error
	mk.podToken, mk.podTokenHash, err = newBearerToken(podTokenPrefix)
	return mk, err
}

func (a *App) allocate(ctx context.Context, req *mcp.CallToolRequest, in AllocateInput) (AllocateOutput, error) {
	tok, err := tokenFrom(req)
	if err != nil {
		return AllocateOutput{}, err
	}
	quota := a.userConfig(tok)
	cfg, ok := findConfig(quota, in.Config)
	if !ok {
		return AllocateOutput{}, errorf(codeUnknownConfig, "unknown config %q, see list_configs", in.Config)
	}
	active, err := a.DB.CountActiveMachines(ctx, tok.ID)
	if err != nil {
		return AllocateOutput{}, err
	}
	if active >= quota.MaxMachines {
		a.recordRefusal(ctx, tok, cfg, internal.MCPFinishQuota)
		return AllocateOutput{}, errorf(codeQuotaExceeded, "%d of %d machines in use, release one first", active, quota.MaxMachines)
	}
	if err := a.checkCapacity(ctx, cfg); err != nil {
		var te *toolError
		if errors.As(err, &te) && te.Code == codeNoCapacity {
			a.recordRefusal(ctx, tok, cfg, internal.MCPFinishNoCapacity)
		}
		return AllocateOutput{}, err
	}

	start := time.Now()
	keys, err := a.generateMachineKeys()
	if err != nil {
		return AllocateOutput{}, err
	}
	keygenMS := elapsedMS(start)
	m, err := a.reserveMachine(ctx, tok, quota, cfg, keys)
	if err != nil {
		return AllocateOutput{}, err
	}
	slog.Info("Machine reserved", "machine", m, "in_use", active+1, "max_machines", quota.MaxMachines,
		"keygen_ms", keygenMS, "lease_deadline", formatTime(m.LeaseDeadline), "hard_deadline", formatTime(m.HardDeadline))

	if err := a.createPod(ctx, cfg, m, keys); err != nil {
		return AllocateOutput{}, err
	}

	m, err = a.waitReady(ctx, req, m)
	if err != nil {
		return AllocateOutput{}, err
	}
	if m.Status == internal.MCPMachineReady {
		slog.Info("Machine allocated", "machine", m, "elapsed_ms", elapsedMS(start))
	} else {
		slog.Warn("Machine still provisioning, returned to the agent to poll", "machine", m, "waited", a.ReadyWait)
	}
	conn := buildConnection(a.Config, m.PodName, keys.agent, keys.host.Authorized)
	return AllocateOutput{Machine: toMachine(m), Connection: &conn}, nil
}

// recordRefusal only keeps history, so its failure does not change the answer.
func (a *App) recordRefusal(ctx context.Context, tok internal.MCPToken, cfg internal.MCPMachineConfig, reason internal.MCPFinishReason) {
	name := a.Config.NewPodName(internal.WorkloadMCP)
	if err := a.DB.InsertRefusal(context.WithoutCancel(ctx), name, tok.ID, cfg.Name, reason, a.Now()); err != nil {
		slog.Warn("Record refusal failed", "token_id", tok.ID, "config", cfg.Name, "reason", reason, "err", err)
	}
}

func (a *App) checkCapacity(ctx context.Context, cfg internal.MCPMachineConfig) error {
	capacity, err := a.Kube.AvailableSlots(ctx, cfg.Selector)
	if err != nil {
		return err
	}
	slog.Debug("Capacity", "config", cfg.Name, "available", capacity.Available, "active", capacity.Active, "total", capacity.Total)
	if capacity.Available <= 0 {
		slog.Warn("No capacity", "config", cfg.Name, "k8s_selector", cfg.Selector,
			"active", capacity.Active, "total", capacity.Total)
		return errorf(codeNoCapacity, "no free %s machine, retry later", cfg.Name)
	}
	return nil
}

// reserveMachine inserts the provisioning row, which is what reserves the
// pod name against both workloads.
func (a *App) reserveMachine(ctx context.Context, tok internal.MCPToken, quota internal.MCPUserConfig, cfg internal.MCPMachineConfig, keys machineKeys) (internal.MCPMachine, error) {
	now := a.Now()
	hard := now.Add(quota.MaxLifetime)
	m := internal.MCPMachine{
		TokenID:        tok.ID,
		Config:         cfg.Name,
		Status:         internal.MCPMachineProvisioning,
		AgentKeyFP:     keys.agent.Fingerprint,
		AgentPublicKey: keys.agent.Authorized,
		PodKeyFP:       keys.pod.Fingerprint,
		PodTokenHash:   keys.podTokenHash,
		HostPublicKey:  keys.host.Authorized,
		CreatedAt:      now,
		LeaseDeadline:  internal.MCPRenewedLease(now, hard, now.Add(leaseExtension)),
		HardDeadline:   hard,
	}
	for range nameReservationTries {
		m.PodName = a.Config.NewPodName(internal.WorkloadMCP)
		err := a.DB.InsertMachine(ctx, m, quota.MaxMachines)
		switch {
		case err == nil:
			return m, nil
		case errors.Is(err, internal.ErrDuplicatePodName):
			slog.Warn("Machine name collision, regenerating", "pod_name", m.PodName)
		case errors.Is(err, internal.ErrMCPQuotaExceeded):
			a.recordRefusal(ctx, tok, cfg, internal.MCPFinishQuota)
			return internal.MCPMachine{}, errorf(codeQuotaExceeded, "machine quota of %d reached, release one first", quota.MaxMachines)
		default:
			return internal.MCPMachine{}, err
		}
	}
	return internal.MCPMachine{}, fmt.Errorf("pod name reservation: exhausted %d tries", nameReservationTries)
}

// createPod re-checks capacity and creates the pod under one lock, so
// concurrent allocations in this process cannot both take the last slot.
func (a *App) createPod(ctx context.Context, cfg internal.MCPMachineConfig, m internal.MCPMachine, keys machineKeys) error {
	a.capacityMu.Lock()
	defer a.capacityMu.Unlock()
	if err := a.checkCapacity(ctx, cfg); err != nil {
		a.abandon(ctx, m, internal.MCPMachineFailed, internal.MCPFinishNoCapacity)
		return err
	}
	err := a.Kube.ProvisionMCPRunner(ctx, internal.MCPRunnerSpec{
		RunnerSpec: internal.RunnerSpec{
			Name:       m.PodName,
			Image:      a.Config.RunnerImage,
			PullPolicy: internal.PullPolicyFor(a.Config.RunnerImage, a.Config.DefaultRunnerImage()),
			Selector:   cfg.Selector,
		},
		HardDeadline: m.HardDeadline,
		JBAddr:       a.Config.JBAddr(),
		ASURL:        a.Config.PublicURL,
		Secret: map[string][]byte{
			internal.MCPSecretPodKey:             keys.pod.PrivatePEM,
			internal.MCPSecretPodToken:           []byte(keys.podToken),
			internal.MCPSecretSSHDHostKey:        keys.host.PrivatePEM,
			internal.MCPSecretAgentAuthorizedKey: []byte(keys.agent.Authorized + "\n"),
			internal.MCPSecretJBHostKeys:         []byte(strings.Join(a.Config.JBHostKeys, "\n") + "\n"),
		},
	})
	if err != nil {
		slog.Error("Create pod failed", "machine", m, "k8s_selector", cfg.Selector, "err", err)
		a.abandon(ctx, m, internal.MCPMachineFailed, internal.MCPFinishPodFailed)
		return fmt.Errorf("create pod %s: %w", m.PodName, err)
	}
	slog.Info("Machine pod created", "machine", m, "k8s_selector", cfg.Selector, "image", a.Config.RunnerImage)
	return nil
}

// abandon ends a machine whose allocation did not complete. It runs even if
// the request was cancelled, so the row does not wait for lease expiry.
func (a *App) abandon(ctx context.Context, m internal.MCPMachine, status internal.MCPMachineStatus, reason internal.MCPFinishReason) {
	if _, err := a.finish(context.WithoutCancel(ctx), m.PodName, status, reason); err != nil {
		slog.Error("Abandon machine failed", "machine", m, "err", err)
	}
}

// waitReady polls for the pod's /ready call, sending progress so clients do
// not time out. On timeout the machine is returned still provisioning.
func (a *App) waitReady(ctx context.Context, req *mcp.CallToolRequest, m internal.MCPMachine) (internal.MCPMachine, error) {
	start := time.Now()
	deadline := time.NewTimer(a.ReadyWait)
	defer deadline.Stop()
	poll := time.NewTicker(a.ReadyPoll)
	defer poll.Stop()
	lastProgress := start
	a.notifyProgress(ctx, req, start, "machine reserved, waiting for it to boot")
	for {
		select {
		case <-ctx.Done():
			// The connection bundle can no longer be delivered, so nobody
			// can ever use this machine.
			slog.Warn("Allocate cancelled while the machine was booting, releasing it", "machine", m,
				"waited", time.Since(start).Round(time.Second))
			a.abandon(ctx, m, internal.MCPMachineFinished, internal.MCPFinishReleased)
			return internal.MCPMachine{}, ctx.Err()
		case <-deadline.C:
			return m, nil
		case <-poll.C:
		}
		cur, ok, err := a.DB.GetMachine(ctx, m.PodName)
		if err != nil {
			slog.Warn("Poll machine status failed", "machine", m, "err", err)
			continue
		}
		if !ok {
			return internal.MCPMachine{}, fmt.Errorf("machine %s vanished", m.PodName)
		}
		m = cur
		switch m.Status {
		case internal.MCPMachineReady:
			return m, nil
		case internal.MCPMachineFinished, internal.MCPMachineFailed:
			if m.FinishReason != nil && *m.FinishReason == internal.MCPFinishNoCapacity {
				return internal.MCPMachine{}, errorf(codeNoCapacity, "no %s machine became free, retry later", m.Config)
			}
			reason := "unknown"
			if m.FinishReason != nil {
				reason = string(*m.FinishReason)
			}
			slog.Warn("Machine ended while provisioning", "machine", m, "reason", reason,
				"waited", time.Since(start).Round(time.Second))
			return internal.MCPMachine{}, errorf(codeInternal, "machine %s ended while provisioning (%s), retry allocate", m.PodName, reason)
		}
		if time.Since(lastProgress) >= a.ProgressEvery {
			lastProgress = time.Now()
			a.notifyProgress(ctx, req, start, "waiting for the machine to boot")
		}
	}
}

func (a *App) notifyProgress(ctx context.Context, req *mcp.CallToolRequest, start time.Time, msg string) {
	if req == nil || req.Session == nil || req.Params == nil {
		return
	}
	token := req.Params.GetProgressToken()
	if token == nil {
		return
	}
	err := req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
		ProgressToken: token,
		Message:       msg,
		Progress:      time.Since(start).Seconds(),
		Total:         a.ReadyWait.Seconds(),
	})
	if err != nil {
		slog.Debug("Progress notification failed", "err", err)
	}
}
