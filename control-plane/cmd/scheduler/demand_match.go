// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// demandMatch groups pending jobs by node selector, then allocates capacity
// round-robin across entities while preserving FIFO order within each entity.
func (a *App) demandMatch(ctx context.Context) error {
	pending, err := a.DB.GetPendingJobs(ctx)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		slog.Debug("No pending jobs to process")
		return nil
	}

	ids := make([]string, 0, len(pending))
	for _, j := range pending {
		ids = append(ids, i64s(j.JobID))
	}
	slog.Info("Processing pending jobs", "count", len(pending), "job_ids", ids)

	jobsBySel := map[internal.NodeSelector][]internal.Job{}
	for _, j := range pending {
		sel := j.Selector()
		jobsBySel[sel] = append(jobsBySel[sel], j)
	}

	// Rate limits are scoped per entity (each installation authenticates with
	// its own token). When one entity hits its limit we back it off for the
	// rest of this iteration and keep going, so a single busy org can neither
	// starve the others nor keep hammering an endpoint that's already 403ing.
	rateLimited := map[int64]bool{}

	for sel, jobs := range jobsBySel {
		cap, err := a.K8s.AvailableSlots(ctx, sel)
		if err != nil {
			slog.Error("AvailableSlots failed", "k8s_selector", sel, "err", err)
			continue
		}
		slog.Info("Capacity for k8s_selector",
			"k8s_selector", sel, "total", cap.Total, "active", cap.Active, "available", cap.Available,
			"active_by_entity", cap.ActiveByEntity)
		slots := cap.Available
		if cap.ActiveByEntity == nil {
			cap.ActiveByEntity = make(map[int64]int)
		}
		queue := newFairJobQueue(jobs)
		if slots <= 0 {
			continue
		}
		for queue.len > 0 {
			if slots <= 0 {
				slog.Debug("Capacity for k8s_selector is now 0", "k8s_selector", sel)
				break
			}
			j := queue.pop(cap.ActiveByEntity)
			if rateLimited[j.EntityID] {
				continue
			}
			consumed, err := a.tryProvision(ctx, j)
			if internal.IsRateLimited(err) {
				rateLimited[j.EntityID] = true
				continue
			}
			if consumed {
				slots--
				cap.ActiveByEntity[j.EntityID]++
			}
		}
	}
	return nil
}

type fairJobQueue struct {
	byEntity map[int64][]internal.Job
	len      int
}

func newFairJobQueue(jobs []internal.Job) *fairJobQueue {
	q := &fairJobQueue{byEntity: make(map[int64][]internal.Job), len: len(jobs)}
	for _, job := range jobs {
		q.byEntity[job.EntityID] = append(q.byEntity[job.EntityID], job)
	}
	return q
}

func (q *fairJobQueue) pop(activeByEntity map[int64]int) internal.Job {
	var selected internal.Job
	selectedSet := false
	for entityID, jobs := range q.byEntity {
		candidate := jobs[0]
		if !selectedSet || activeByEntity[entityID] < activeByEntity[selected.EntityID] ||
			(activeByEntity[entityID] == activeByEntity[selected.EntityID] && jobOlder(candidate, selected)) {
			selected = candidate
			selectedSet = true
		}
	}
	jobs := q.byEntity[selected.EntityID]
	if len(jobs) == 1 {
		delete(q.byEntity, selected.EntityID)
	} else {
		q.byEntity[selected.EntityID] = jobs[1:]
	}
	q.len--
	return selected
}

func jobOlder(left, right internal.Job) bool {
	if left.CreatedAt.Equal(right.CreatedAt) {
		return left.JobID < right.JobID
	}
	return left.CreatedAt.Before(right.CreatedAt)
}

// tryProvision evaluates demand/cap/availability for one job and provisions
// a runner if all checks pass. The bool is true when a worker row was created
// (caller decrements pool slots regardless of provisioning success: the row
// occupies a slot until the scheduler marks it failed/orphaned). A non-nil
// error is returned only when GitHub rate limited this entity's token, so the
// caller can back the entity off for the rest of the iteration.
func (a *App) tryProvision(ctx context.Context, j internal.Job) (bool, error) {
	e := j.Entity()
	labels := parseLabels(j.JobLabels)
	if _, err := internal.ParseEntityType(j.EntityType); err != nil {
		slog.Error("invalid entity_type on job", "entity", e, "job_id", j.JobID, "err", err)
		return false, nil
	}

	jobCount, workerCount, err := a.DB.GetPoolDemand(ctx, j.EntityID, labels)
	if err != nil {
		slog.Error("GetPoolDemand failed", "entity", e, "err", err)
		return false, nil
	}
	if jobCount <= workerCount {
		slog.Info("Demand met for entity",
			"entity", e, "labels", labels, "jobs_count", jobCount, "workers_count", workerCount)
		return false, nil
	}

	cfg, ok := internal.EntityConfigs[j.EntityID]
	maxWorkers := internal.DefaultMaxWorkers
	if ok && cfg.MaxWorkers != nil {
		maxWorkers = *cfg.MaxWorkers
	}
	if !ok || cfg.MaxWorkers != nil {
		count, err := a.DB.GetTotalWorkersForEntity(ctx, j.EntityID)
		if err != nil {
			slog.Error("GetTotalWorkersForEntity failed", "entity", e, "err", err)
			return false, nil
		}
		if count >= maxWorkers {
			slog.Info("Max workers allocated for entity",
				"entity", e, "labels", labels, "workers_count", count, "max_workers", maxWorkers)
			return false, nil
		}
	}

	runnerName, err := a.reserveRunnerName(ctx, j, labels)
	if err != nil {
		slog.Error("Failed to generate unique runner name",
			"entity", e, "k8s_selector", j.Selector(), "err", err)
		return false, nil
	}

	if err := a.provisionRunner(ctx, j, runnerName, labels); err != nil {
		if internal.IsRateLimited(err) {
			slog.Warn("Provisioning hit GitHub rate limit; backing off entity for this iteration",
				"entity", e, "runner_name", runnerName, "k8s_selector", j.Selector(), "err", err)
			info := internal.FailureInfoV2{Reason: internal.ReasonRateLimited}
			_ = a.DB.MarkWorkerFailed(ctx, runnerName, "", info, nil)
			// Row was created, slot is not consumed.
			return false, err
		}
		slog.Error("Failed to provision runner",
			"entity", e, "runner_name", runnerName, "k8s_selector", j.Selector(), "err", err)
		info := internal.FailureInfoV2{Reason: internal.ReasonPodAllocationFailure}
		_ = a.DB.MarkWorkerFailed(ctx, runnerName, "", info, nil)
		// Row was created, slot is consumed.
		return true, nil
	}

	slog.Info("Provisioned runner",
		"entity", e, "runner_name", runnerName, "k8s_selector", j.Selector())
	return true, nil
}

// reserveRunnerName picks a random name and persists it before the pod is
// created. workers.pod_name is the table's PK, so the INSERT doubles as a
// "is this name still free?" check across schedulers — avoiding name reuse
// is also what keeps k8s pod and GitHub runner registrations unambiguous.
// We retry on duplicate until we find a fresh suffix.
func (a *App) reserveRunnerName(ctx context.Context, j internal.Job, labels []string) (string, error) {
	e := j.Entity()
	repoFullName := j.RepoFullName
	var repoPtr *string
	if e.Type == internal.EntityUser {
		repoPtr = &repoFullName
	}
	for i := 0; i < 5; i++ {
		candidate := a.Config.NewPodName(internal.WorkloadCI)
		w := internal.Worker{
			PodName:        candidate,
			Provider:       j.Provider,
			EntityID:       j.EntityID,
			EntityName:     j.EntityName,
			EntityType:     j.EntityType,
			InstallationID: j.InstallationID,
			RepoFullName:   repoPtr,
			K8sSelector:    j.Selector(),
			K8sImage:       j.K8sImage,
		}
		err := a.DB.AddWorker(ctx, w, labels)
		if err == nil {
			return candidate, nil
		}
		if errors.Is(err, internal.ErrDuplicatePodName) {
			slog.Warn("Runner name collision, regenerating", "entity", e, "runner_name", candidate)
			continue
		}
		return "", err
	}
	return "", fmt.Errorf("exhausted retries")
}

// provisionRunner: auth → JIT config → k8s create. Org runners share one
// group (RUNNER_GROUP_NAME); user runners use the repo-default group (id=1).
func (a *App) provisionRunner(ctx context.Context, j internal.Job, runnerName string, labels []string) error {
	e := j.Entity()
	var timings []internal.RunnerTiming
	if j.JobCreatedAt != nil {
		timings = append(timings, internal.RunnerTiming{Step: "job-created", At: *j.JobCreatedAt})
	}
	timings = append(timings,
		internal.RunnerTiming{Step: "job-received", At: j.CreatedAt},
		internal.RunnerTiming{Step: "runner-requested", At: time.Now()})
	token, err := a.ghAuthenticate(ctx, j.InstallationID, e, authCtx{
		RepoFullName: j.RepoFullName,
	})
	if err != nil {
		return err
	}
	var jitConfig string
	switch e.Type {
	case internal.EntityOrganization:
		gid, err := a.GH.EnsureRunnerGroup(ctx, token, j.EntityName, a.Config.RunnerGroup)
		if err != nil {
			slog.Error("EnsureRunnerGroup failed", "entity", e, "group_name", a.Config.RunnerGroup, "err", err)
			return err
		}
		slog.Debug("Runner group ready", "entity", e, "group_name", a.Config.RunnerGroup, "group_id", gid)
		jitConfig, err = a.GH.CreateJITRunnerConfigOrg(ctx, token, j.EntityName, runnerName, gid, labels)
		if err != nil {
			slog.Error("CreateJITRunnerConfig failed", "entity", e, "runner_name", runnerName, "err", err)
			return err
		}
	case internal.EntityUser:
		jitConfig, err = a.GH.CreateJITRunnerConfigRepo(ctx, token, j.RepoFullName, runnerName, labels)
		if err != nil {
			slog.Error("CreateJITRunnerConfig failed", "entity", e, "runner_name", runnerName, "err", err)
			return err
		}
	default:
		panic("unhandled EntityType: " + string(e.Type))
	}
	slog.Debug("Created JIT runner config", "entity", e, "runner_name", runnerName)
	timings = append(timings, internal.RunnerTiming{Step: "runner-registered", At: time.Now()})
	return a.K8s.ProvisionCIRunner(ctx, internal.CIRunnerSpec{
		RunnerSpec: internal.RunnerSpec{
			Name:       runnerName,
			Image:      j.K8sImage,
			PullPolicy: internal.PullPolicyFor(j.K8sImage, a.Config.ImageUbuntu24),
			Selector:   j.Selector(),
		},
		JITConfig: jitConfig,
		Entity:    e,
		Timings:   timings,
	})
}

func parseLabels(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}
