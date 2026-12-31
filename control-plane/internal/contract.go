// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"fmt"
	"time"
)

type PullPolicy string

const (
	// PullAlways means that kubelet always attempts to pull the latest image. Container will fail If the pull fails.
	PullAlways PullPolicy = "Always"
	// PullIfNotPresent means that kubelet pulls if the image isn't present on disk. Container will fail if the image isn't present and the pull fails.
	PullIfNotPresent PullPolicy = "IfNotPresent"
)

// Node is the subset of K8s node state we consume.
type Node struct {
	Name     string
	Arch     string
	Board    string // "" until the device plugin has labelled the node
	Provider string // "" until someone has labelled the node by hand
	Kernel   string
	Taints   []NodeTaint
	Cordoned bool
	Ready    bool
	// ReadySince is when Ready last changed, nil when never reported.
	ReadySince *time.Time
	// Slots is the allocatable runner resource. It is 0 when the device
	// plugin is not running.
	Slots int
}

// IsRunner tells the RISC-V machines from the control plane nodes.
func (n Node) IsRunner() bool { return n.Arch == "riscv64" || n.Board != "" }

// NodeTaint mirrors corev1.Taint but stays caller-typed.
type NodeTaint struct {
	Key    string
	Value  string
	Effect string
}

// IsUnreachable returns true when the node controller has marked the node
// unreachable (kubelet has stopped reporting past the controller grace
// period). The same key is added with both NoSchedule and NoExecute effects.
func (n Node) IsUnreachable() bool {
	for _, t := range n.Taints {
		if t.Key == "node.kubernetes.io/unreachable" {
			return true
		}
	}
	return false
}

// Pod is the subset of K8s pod state we consume; KubeClient returns this shape
// so callers don't have to depend on client-go types.
type Pod struct {
	Name            string
	Workload        string // riseproject.dev/workload label: WorkloadCI, WorkloadMCP or "" for older CI pods
	Phase           string // Pending, Running, Succeeded, Failed
	NodeName        string
	Message         string
	Reason          string
	CreationTime    time.Time
	Containers      []ContainerStatus
	InitContainers  []ContainerStatus
	ReadyTransition *time.Time
}

// ContainerStatus is the subset of v1.ContainerStatus the scheduler reads.
type ContainerStatus struct {
	Name           string
	Running        bool
	RunningStarted *time.Time
	Terminated     bool
	TerminatedAt   *time.Time
	ExitCode       *int32
	Reason         string
	Message        string
	Waiting        bool
	WaitingReason  string
	WaitingMessage string
}

// FinishedAt returns the latest container termination time across all
// containers (main + init), or nil when no container has terminated.
func (p Pod) FinishedAt() *time.Time {
	var latest *time.Time
	for _, cs := range append(append([]ContainerStatus{}, p.Containers...), p.InitContainers...) {
		if cs.Terminated && cs.TerminatedAt != nil {
			if latest == nil || cs.TerminatedAt.After(*latest) {
				t := *cs.TerminatedAt
				latest = &t
			}
		}
	}
	return latest
}

// RunnerStartedAt returns when the 'runner' container actually began running,
// falling back to the pod's Ready transition.
func (p Pod) RunnerStartedAt() *time.Time {
	for _, cs := range p.Containers {
		if cs.Name == "runner" && cs.Running && cs.RunningStarted != nil {
			t := *cs.RunningStarted
			return &t
		}
	}
	if p.ReadyTransition != nil {
		t := *p.ReadyTransition
		return &t
	}
	return nil
}

// PodEvent is the trimmed view of v1.Event we surface to callers.
type PodEvent struct {
	Type      string
	Reason    string
	Message   string
	Count     int32
	FirstSeen *time.Time
	LastSeen  *time.Time
}

// --- Client interfaces ---
// Every cmd/* takes these by interface so tests can fake them.

// CIDB is the persistence surface of the CI workload (ghfe and scheduler).
type CIDB interface {
	// Lifecycle
	Close()
	WaitForJob(ctx context.Context, timeout time.Duration) error

	// Job writes
	AddJob(ctx context.Context, gh GHJob, entity Entity, provider, repoFullName string,
		installationID int64, k8sSelector NodeSelector, k8sImage, htmlURL string,
		labels []string) (bool, error)
	MarkJobRunning(ctx context.Context, gh GHJob) (string, error)
	MarkJobCompleted(ctx context.Context, gh GHJob) (string, error)
	MarkJobFailed(ctx context.Context, jobID int64, info FailureInfo) (string, error)

	// Job reads
	JobExistsForPod(ctx context.Context, podName string) (bool, error)
	GetActiveJobs(ctx context.Context) ([]Job, error)
	GetPendingJobs(ctx context.Context) ([]Job, error)

	// Pool / capacity helpers
	GetPoolDemand(ctx context.Context, entityID int64, labels []string) (int, int, error)
	GetTotalWorkersForEntity(ctx context.Context, entityID int64) (int, error)

	// Workers
	AddWorker(ctx context.Context, w Worker, labels []string) error // returns ErrDuplicatePodName on collision
	MarkWorkerRunning(ctx context.Context, podName, node string, runningAt *time.Time) error
	MarkWorkerCompleted(ctx context.Context, podName, node string, completedAt *time.Time) error
	MarkWorkerFailed(ctx context.Context, podName, node string, info FailureInfo, completedAt *time.Time) error
	MarkWorkerOrphaned(ctx context.Context, podName string) error
	GetWorkersForReconcile(ctx context.Context, terminalLookback time.Duration) ([]Worker, error)

	// Installation events
	AddInstallationEvent(ctx context.Context, e InstallationEvent, payload []byte) (int64, error)
	GetEventsByEntityID(ctx context.Context, entityID int64) ([]InstallationEvent, error)
	GetPayloadByID(ctx context.Context, eventID int64) ([]byte, error)
	GetEntityIDForInstallation(ctx context.Context, installationID int64) (int64, bool, error)
	GetEntityIDForJob(ctx context.Context, jobID int64) (int64, bool, error)

	// Scheduler critical section: LOCK TABLE workers IN EXCLUSIVE MODE for the
	// duration of fn. Nested DB calls on the same DB run within that transaction.
	WithWorkerLock(ctx context.Context, fn func(ctx context.Context) error) error
}

// DashboardDB is the read-only persistence surface of the dashboard, over the
// tables of both workloads.
type DashboardDB interface {
	Close()

	GetActiveJobsAndWorkers(ctx context.Context) ([]Job, []Worker, error)
	GetAllJobs(ctx context.Context, start, end string, page, perPage int) ([]Job, int, error)
	GetAllWorkers(ctx context.Context, start, end string, page, perPage int) ([]Worker, int, error)
	GetWeeklyEntityUsage(ctx context.Context) ([]WeeklyEntityUsage, error)

	GetActiveMachines(ctx context.Context) ([]DashboardMachine, error)
	GetJobsByPods(ctx context.Context, podNames []string) ([]Job, error)
	GetWorkersByPods(ctx context.Context, podNames []string) ([]Worker, error)
	GetMachinesByPods(ctx context.Context, podNames []string) ([]DashboardMachine, error)
	// GetNodeRuns returns the workers and machines created since then on a
	// node, newest first.
	GetNodeRuns(ctx context.Context, node string, since time.Time, limit int) ([]NodeRun, error)
}

// DashboardKube is the read-only part of KubeClient, all that the dashboard's
// kubeconfig allows.
type DashboardKube interface {
	ListPods(ctx context.Context) ([]Pod, error)
	ListNodes(ctx context.Context) ([]Node, error)
	GetPodEvents(ctx context.Context, podName string) ([]PodEvent, error)
}

// MCPDB is the persistence surface of the MCP workload, on the
// mcp-{prod,staging} schema.
type MCPDB interface {
	Close()

	// EnsureGitHubToken returns the row of a GitHub user, creating it at
	// the first sign-in.
	EnsureGitHubToken(ctx context.Context, githubID int64, login string) (MCPToken, error)
	// GetTokenByAccessHash resolves an OAuth access token to its user and
	// its expiry. The caller checks the expiry and the disabled flag.
	GetTokenByAccessHash(ctx context.Context, hash []byte) (MCPToken, time.Time, bool, error)

	// InsertOAuthClient keeps the row of an ID that is already registered.
	InsertOAuthClient(ctx context.Context, c MCPOAuthClient) error
	GetOAuthClient(ctx context.Context, id string) (MCPOAuthClient, bool, error)

	InsertOAuthRequest(ctx context.Context, r MCPOAuthRequest) error
	// GetOAuthRequest returns a live request that has no code yet.
	GetOAuthRequest(ctx context.Context, stateHash []byte, now time.Time) (MCPOAuthRequest, bool, error)
	// SetOAuthRequestUser records who GitHub says the user is. It reports
	// false when the request is gone, expired or already has a user.
	SetOAuthRequestUser(ctx context.Context, stateHash []byte, tokenID, githubLogin string, now time.Time) (bool, error)
	// SetOAuthRequestCode records the user's consent as an authorization
	// code. It reports false unless the request has a user and no code.
	SetOAuthRequestCode(ctx context.Context, stateHash, codeHash []byte, expiresAt, now time.Time) (bool, error)
	DeleteOAuthRequest(ctx context.Context, stateHash []byte) error
	// TakeOAuthRequestByCode deletes the request and returns it, so a code
	// is redeemed at most once.
	TakeOAuthRequestByCode(ctx context.Context, codeHash []byte, now time.Time) (MCPOAuthRequest, bool, error)

	// InsertOAuthGrant fails when the user's token row is disabled.
	InsertOAuthGrant(ctx context.Context, g MCPOAuthGrant, now time.Time) error
	// RotateOAuthGrant replaces both tokens of the grant that holds
	// refreshHash for g.ClientID. It reports false when there is no such
	// live grant or its user is disabled.
	RotateOAuthGrant(ctx context.Context, refreshHash []byte, g MCPOAuthGrant, now time.Time) (bool, error)
	// PruneOAuth deletes expired requests and grants, and the clients
	// registered before clientsBefore that hold neither.
	PruneOAuth(ctx context.Context, now, clientsBefore time.Time) error

	CountActiveMachines(ctx context.Context, tokenID string) (int, error)

	// InsertMachine reserves m.PodName. Returns ErrDuplicatePodName when the
	// name is taken by either workload, ErrQuotaExceeded when the token is
	// at maxMachines (checked under a lock on the token row).
	InsertMachine(ctx context.Context, m MCPMachine, maxMachines int) error
	// InsertRefusal records an allocation refused before it had keys or a pod.
	InsertRefusal(ctx context.Context, podName, tokenID, config string, reason MCPFinishReason, now time.Time) error
	PruneRefusals(ctx context.Context, before time.Time) error

	GetMachine(ctx context.Context, podName string) (MCPMachine, bool, error)
	GetMachineByPodTokenHash(ctx context.Context, hash []byte) (MCPMachine, bool, error)
	ListActiveMachines(ctx context.Context, tokenID string) ([]MCPMachine, error)
	ListActivePodNames(ctx context.Context) (map[string]bool, error)

	// RenewLease moves lease_deadline to max(lease_deadline, min(until,
	// hard_deadline)) on an active machine; touchTunnel also sets
	// tunnel_seen_at = now. Returns ErrMachineNotActive otherwise.
	RenewLease(ctx context.Context, podName string, until time.Time, touchTunnel bool, now time.Time) (MCPMachine, error)
	// MarkReady moves provisioning to ready (first call only) and sets
	// tunnel_seen_at. Returns ErrMachineNotActive on an ended machine.
	MarkReady(ctx context.Context, podName string, now time.Time) (MCPMachine, error)
	// FinishMachine moves an active machine to status/reason. Returns
	// ErrMachineNotActive when it had already ended.
	FinishMachine(ctx context.Context, podName string, status MCPMachineStatus, reason MCPFinishReason, now time.Time) (MCPMachine, error)
	SetMachineNode(ctx context.Context, podName, node string) error

	// LookupKeys returns the bindings of the fingerprints that belong to an
	// active machine. Unknown and ended fingerprints are absent.
	LookupKeys(ctx context.Context, fingerprints []string) (map[string]MCPKeyBinding, error)

	// WithClaimedMachines locks the active rows no other transaction holds
	// (FOR UPDATE SKIP LOCKED) and runs fn inside that transaction.
	WithClaimedMachines(ctx context.Context, fn func(ctx context.Context, machines []MCPMachine) error) error
}

// ErrDuplicatePodName is returned when a pod name is already reserved by
// either workload (CIDB.AddWorker, MCPDB.InsertMachine).
var ErrDuplicatePodName = fmt.Errorf("duplicate pod name")

// ErrPodExists is returned by the Provision*Runner methods when Kubernetes
// already has a pod by that name.
var ErrPodExists = fmt.Errorf("pod already exists")

// SecretStore reads secret values by ID. A secret keeps one enabled version,
// except while it is being changed.
type SecretStore interface {
	// Latest returns the newest enabled version.
	Latest(ctx context.Context, id string) (string, error)
	// Enabled returns every enabled version, oldest first.
	Enabled(ctx context.Context, id string) ([]string, error)
}

// GitHubClient is the GitHub App + REST surface of the CI workload.
// Implementations must keep the 59-minute installation-token cache.
type GitHubClient interface {
	AuthenticateApp(ctx context.Context, installationID, appID int64) (string, error)
	GetInstallation(ctx context.Context, installationID int64, et EntityType) (Installation, error)

	EnsureRunnerGroup(ctx context.Context, token, orgName, groupName string) (int64, error)
	CreateJITRunnerConfigOrg(ctx context.Context, token, orgName, runnerName string, groupID int64, labels []string) (string, error)
	CreateJITRunnerConfigRepo(ctx context.Context, token, repoFullName, runnerName string, labels []string) (string, error)

	ListRunnersOrgGroup(ctx context.Context, token, orgName string, groupID int64) ([]GHRunner, error)
	ListRunnersRepo(ctx context.Context, token, repoFullName string) ([]GHRunner, error)
	DeleteRunnerOrg(ctx context.Context, token, orgName string, runnerID int64) error
	DeleteRunnerRepo(ctx context.Context, token, repoFullName string, runnerID int64) error

	GetJobInfo(ctx context.Context, token, repoFullName string, jobID int64) (GHJob, error)
	GetRunInfo(ctx context.Context, token, repoFullName string, runID int64) (GHRun, error)
}

// RunnerSpec is the part of a runner pod both workloads specify. The rest of
// the shape is fixed by the shared pod builder.
type RunnerSpec struct {
	Name       string
	Image      string
	PullPolicy PullPolicy
	Selector   NodeSelector
}

// Capacity is the AvailableSlots breakdown so callers can log every number
// that goes into the decision.
type Capacity struct {
	Total          int           // allocatable runner resource on matching nodes
	Active         int           // count of Pending|Running runner pods
	Available      int           // Total - Active
	ActiveByEntity map[int64]int // active runner pods keyed by entity ID
}

// KubeClient is the Kubernetes surface shared by the CI scheduler and the MCP
// allocation service. ListPods returns both workloads; filter on Pod.Workload.
type KubeClient interface {
	ProvisionCIRunner(ctx context.Context, spec CIRunnerSpec) error
	ProvisionMCPRunner(ctx context.Context, spec MCPRunnerSpec) error
	ListPods(ctx context.Context) ([]Pod, error)
	ListNodes(ctx context.Context) ([]Node, error)
	GetPodEvents(ctx context.Context, podName string) ([]PodEvent, error)
	GetPodLogs(ctx context.Context, podName, container string) (string, error)
	DeletePod(ctx context.Context, podName string) error
	ForceDeletePod(ctx context.Context, podName string) error
	KillPod(ctx context.Context, podName string) error
	AvailableSlots(ctx context.Context, sel NodeSelector) (Capacity, error)
	CollectPodFailureInfo(ctx context.Context, pod Pod, reason FailureReason) FailureInfoV2
}
