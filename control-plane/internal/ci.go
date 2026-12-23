// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	corev1 "k8s.io/api/core/v1"
)

// This file holds what only the CI workload (ghfe + scheduler) uses.

const (
	// App ids point at the two GitHub Apps. The URLs in the comments are
	// the user-facing install pages.
	GHAppOrgID      int64 = 2167633 // https://github.com/apps/rise-risc-v-runners
	GHAppPersonalID int64 = 3131217 // https://github.com/apps/rise-risc-v-runners-personal

	// Organization / user IDs we special-case. Get a new one with:
	//   gh api orgs/<orgname> --jq '.id'
	//   gh api users/<username> --jq '.id'
	RiseprojectDevOrgID     int64 = 152654596 // github.com/riseproject-dev
	RiseprojectStagingOrgID int64 = 277861810 // github.com/riseproject-staging
	PyTorchOrgID            int64 = 21003710  // github.com/pytorch
	GGMLOrgID               int64 = 134263123 // github.com/ggml-org (for llama.cpp)
	RuyiAIOrgID             int64 = 257673382 // github.com/RuyiAI-Stack
	BuddyCompilerOrgID      int64 = 83105746  // github.com/buddy-compiler
	CondaForgeOrgID         int64 = 11897326  // github.com/conda-forge
	NumpyOrgID              int64 = 288276    // github.com/numpy
	LuhenryUserID           int64 = 660779    // github.com/luhenry
	MengZhuoUserID          int64 = 885662    // github.com/mengzhuo

	// Reconciliation timeouts. Each one watches a different failure mode:
	RunnerRegistrationTimeout = 120 * time.Second // pod Running but GH never sees the runner
	RunnerPendingTimeout      = 600 * time.Second // runner registered with GH but never picks up a job
	PodPendingTimeout         = 600 * time.Second // pod stuck Pending (no capacity, image pull, etc.)
	PodDeleteGrace            = 6 * time.Hour     // keep terminal pods around so operators can still kubectl logs them
	JobStuckQueuedMinAge      = 10 * time.Minute  // minimum job age before sync_jobs probes the parent run for a stuck-queued condition

	PollInterval = 15 * time.Second

	HookSignatureHeader = "X-Hub-Signature-256"
	HookEventHeader     = "X-Github-Event"
	HookAppIDHeader     = "X-GitHub-Hook-Installation-Target-Id"

	OrgAppInstallURL      = "https://github.com/apps/rise-risc-v-runners/installations/new"
	PersonalAppInstallURL = "https://github.com/apps/rise-risc-v-runners-personal/installations/new"
)

const (
	GitHubLabelUbuntu24            = "ubuntu-24.04-riscv"
	GitHubLabelUbuntu24RVA23       = "ubuntu-24.04-riscv-rva23"
	GitHubLabelUbuntu24RVA23XLarge = "ubuntu-24.04-riscv-rva23-xlarge"
	GitHubLabelUbuntu24RVV         = "ubuntu-24.04-riscv-rvv"
	GitHubLabelUbuntu26            = "ubuntu-26.04-riscv"
	GitHubLabelRVV                 = "rvv"
	GitHubLabelRVA23               = "rva23"
	GitHubLabelXL                  = "xlarge"
)

type LabelRoute struct {
	EntityIDs []int64
	Labels    []string
	Selector  NodeSelector
	Image     string
}

func LabelRoutes(cfg CIConfig) []LabelRoute {
	return []LabelRoute{
		{
			// [ubuntu-24.04-riscv], entity: ggml-org
			EntityIDs: []int64{GGMLOrgID},
			Labels:    []string{GitHubLabelUbuntu24},
			Selector:  NodeSelector{Board: BoardSpacemitK1, Provider: ProviderCloudV10x},
			Image:     cfg.ImageUbuntu24,
		},
		{
			// [ubuntu-24.04-riscv], entity: mengzhuo
			EntityIDs: []int64{MengZhuoUserID},
			Labels:    []string{GitHubLabelUbuntu24},
			Selector:  NodeSelector{Board: BoardSpacemitK1, Provider: ProviderMengZhuo},
			Image:     cfg.ImageUbuntu24,
		},
		{
			// [ubuntu-24.04-riscv, rva23, xlarge], entity: RuyiAI-Stack
			EntityIDs: []int64{RuyiAIOrgID},
			Labels:    []string{GitHubLabelUbuntu24, GitHubLabelRVA23, GitHubLabelXL},
			Selector:  NodeSelector{Board: BoardSpacemitV100, Provider: ProviderISCAS},
			Image:     cfg.ImageUbuntu24,
		},
		{
			// [ubuntu-24.04-riscv-rva23-xlarge], entity: RuyiAI-Stack, buddy-compiler, riseproject-dev
			EntityIDs: []int64{RuyiAIOrgID, BuddyCompilerOrgID, RiseprojectDevOrgID},
			Labels:    []string{GitHubLabelUbuntu24RVA23XLarge},
			Selector:  NodeSelector{Board: BoardSpacemitV100, Provider: ProviderISCAS},
			Image:     cfg.ImageUbuntu24,
		},
		{
			// [ubuntu-24.04-riscv-rva23], entity: RuyiAI-Stack, buddy-compiler, riseproject-dev
			EntityIDs: []int64{RuyiAIOrgID, BuddyCompilerOrgID, RiseprojectDevOrgID},
			Labels:    []string{GitHubLabelUbuntu24RVA23},
			Selector:  NodeSelector{Board: BoardSpacemitK3, Provider: ProviderISCAS},
			Image:     cfg.ImageUbuntu24,
		},
		{
			// [ubuntu-24.04-riscv-rvv], entity: RuyiAI-Stack, buddy-compiler, riseproject-dev
			EntityIDs: []int64{RuyiAIOrgID, BuddyCompilerOrgID, RiseprojectDevOrgID},
			Labels:    []string{GitHubLabelUbuntu24RVV},
			Selector:  NodeSelector{Board: BoardSpacemitK1, Provider: ProviderISCAS},
			Image:     cfg.ImageUbuntu24,
		},
		{
			// [ubuntu-24.04-riscv, ur], entity: conda-forge
			EntityIDs: []int64{CondaForgeOrgID},
			Labels:    []string{GitHubLabelUbuntu24, "ur"},
			Selector:  NodeSelector{Board: BoardUltrariscDp1000, Provider: ProviderOpenKylin},
			Image:     cfg.ImageUbuntu24,
		},
		{
			// [ubuntu-24.04-riscv-rvv], entity: riseproject-dev, riseproject-staging
			EntityIDs: []int64{RiseprojectDevOrgID, RiseprojectStagingOrgID},
			Labels:    []string{GitHubLabelUbuntu24RVV},
			Selector:  NodeSelector{Board: BoardZhiheA210, Provider: ProviderRISE},
			Image:     cfg.ImageUbuntu24,
		},
		{
			// [ubuntu-26.04-riscv], entity: riseproject-dev, riseproject-staging
			EntityIDs: []int64{RiseprojectDevOrgID, RiseprojectStagingOrgID},
			Labels:    []string{GitHubLabelUbuntu26},
			Selector:  NodeSelector{Board: BoardSpacemitK3, Provider: ProviderISCAS},
			Image:     cfg.ImageUbuntu26,
		},
		// Global fallthrough: every other entities fall through the following cases
		{
			// [ubuntu-24.04-riscv]
			Labels:   []string{GitHubLabelUbuntu24},
			Selector: NodeSelector{Board: BoardScalewayEMRV1, Provider: ProviderScaleway},
			Image:    cfg.ImageUbuntu24,
		},
		{
			// [ubuntu-24.04-riscv-rva23]
			Labels:   []string{GitHubLabelUbuntu24RVA23},
			Selector: NodeSelector{Board: BoardSpacemitK3, Provider: ProviderRISE},
			Image:    cfg.ImageUbuntu24,
		},
		{
			// [ubuntu-26.04-riscv]
			Labels:   []string{GitHubLabelUbuntu26},
			Selector: NodeSelector{Board: BoardSpacemitK3, Provider: ProviderRISE},
			Image:    cfg.ImageUbuntu26,
		},
	}
}

// EntityConfig caps how many concurrent workers an entity may have,
// and lists staging repos that proxy through to the staging environment.
type EntityConfig struct {
	MaxWorkers *int // nil = unlimited
	Staging    bool
}

// EntityConfigs is keyed by entity id (org id or user id).
var EntityConfigs = map[int64]EntityConfig{
	RiseprojectDevOrgID:     {MaxWorkers: intPtr(40)},
	RiseprojectStagingOrgID: {MaxWorkers: intPtr(20), Staging: true},
	CondaForgeOrgID:         {MaxWorkers: intPtr(30)},
}

// DefaultMaxWorkers applies when an entity has no entry in EntityConfigs.
const DefaultMaxWorkers = 20

func intPtr(v int) *int { return &v }

// CIConfig is the CI workload configuration: the shared Config plus the
// GitHub App and stage-derived CI settings.
type CIConfig struct {
	Config

	ProdURL       string
	StagingURL    string
	TraceSecret   string
	WebhookSecret string

	GHAppOrgKey      string
	GHAppPersonalKey string

	// Derived from Prod
	RunnerGroup   string
	ImageUbuntu24 string
	ImageUbuntu26 string
}

// LoadCIConfig reads required env vars and derives stage-dependent values.
// Returns an error listing every missing required variable; callers should
// exit with status 2 on a load failure.
func LoadCIConfig(getenv func(string) string) (CIConfig, error) {
	env := NewEnv(getenv)
	cfg := CIConfig{
		ProdURL:    env.Required("PROD_URL"),
		StagingURL: env.Required("STAGING_URL"),
	}
	cfg.Config = LoadConfig(env)
	cfg.TraceSecret = env.Required("TRACE_API_SECRET")
	cfg.WebhookSecret = env.Required("GHAPP_WEBHOOK_SECRET")
	cfg.GHAppOrgKey = env.Required("GHAPP_ORG_PRIVATE_KEY")
	cfg.GHAppPersonalKey = env.Required("GHAPP_PERSONAL_PRIVATE_KEY")
	if err := env.Err(); err != nil {
		return CIConfig{}, err
	}
	cfg.ApplyStage()
	return cfg, nil
}

// ApplyStage derives the shared and CI stage-dependent values from Prod.
func (cfg *CIConfig) ApplyStage() {
	cfg.Config.ApplyStage()
	if cfg.Prod {
		cfg.RunnerGroup = "RISE RISC-V Runners"
	} else {
		cfg.RunnerGroup = "RISE RISC-V Runners (staging)"
	}
	cfg.ImageUbuntu24 = fmt.Sprintf("%s/ci/ubuntu-24.04:%s", RunnerRegistry, cfg.Stage())
	cfg.ImageUbuntu26 = fmt.Sprintf("%s/ci/ubuntu-26.04:%s", RunnerRegistry, cfg.Stage())
}

// LoadCIConfigFromEnv is the production entry point; tests pass their own getenv.
func LoadCIConfigFromEnv() (CIConfig, error) { return LoadCIConfig(os.Getenv) }

// EntityType matches the SQL TEXT column on jobs / workers / installation_events.
type EntityType string

const (
	EntityOrganization EntityType = "Organization"
	EntityUser         EntityType = "User"
)

func ParseEntityType(s string) (EntityType, error) {
	switch s {
	case "Organization":
		return EntityOrganization, nil
	case "User":
		return EntityUser, nil
	default:
		return "", fmt.Errorf("unsupported entity type: %q", s)
	}
}

// Entity identifies a GitHub org or user. Jobs / workers / installation_events
// all hang off this trio; pass it together so log lines, auth context, and DB
// rows stay in sync.
type Entity struct {
	Type EntityType
	Name string
	ID   int64
}

// LogValue makes Entity an slog.LogValuer. Pass it as a single attr and the
// text handler emits entity.type / entity.name / entity.id (in that order).
func (e Entity) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("type", string(e.Type)),
		slog.String("name", e.Name),
		slog.Int64("id", e.ID),
	)
}

// WebhookOutcome is stored verbatim in installation_events.outcome.
type WebhookOutcome string

const (
	OutcomeOK                 WebhookOutcome = "ok"
	OutcomeJobStored          WebhookOutcome = "job_stored"
	OutcomeJobAlreadyExists   WebhookOutcome = "job_already_exists"
	OutcomeJobMarkedRunning   WebhookOutcome = "job_marked_running"
	OutcomeJobMarkedCompleted WebhookOutcome = "job_marked_completed"
	OutcomeJobNotFound        WebhookOutcome = "job_not_found"
	OutcomeIgnoredAction      WebhookOutcome = "ignored_action"
	OutcomeIgnoredNoLabel     WebhookOutcome = "ignored_no_label"
	OutcomeIgnoredEvent       WebhookOutcome = "ignored_event"
	OutcomeBannedEntity       WebhookOutcome = "banned_entity"
	OutcomeProxiedToStaging   WebhookOutcome = "proxied_to_staging"
	OutcomeAuth404            WebhookOutcome = "auth_404"
	OutcomeAuthOtherError     WebhookOutcome = "auth_other_error"
)

// FailureReason describes why a worker entered the failed state.
type FailureReason string

const (
	ReasonPodAllocationFailure  FailureReason = "pod_allocation_failure"
	ReasonPodFailed             FailureReason = "pod_failed"
	ReasonPodStuckPending       FailureReason = "pod_stuck_pending"
	ReasonRunnerNeverRegistered FailureReason = "runner_never_registered"
	ReasonRunnerIdle            FailureReason = "runner_idle"
	ReasonNodeUnreachable       FailureReason = "node_unreachable"
	ReasonRateLimited           FailureReason = "rate_limited"
)

// Job is one row of the jobs table.
type Job struct {
	JobID          int64           `db:"job_id" json:"job_id"`
	JobName        *string         `db:"job_name" json:"job_name,omitempty"`
	JobConclusion  *string         `db:"job_conclusion" json:"job_conclusion,omitempty"`
	JobCreatedAt   *time.Time      `db:"job_created_at" json:"job_created_at,omitempty"`
	JobStartedAt   *time.Time      `db:"job_started_at" json:"job_started_at,omitempty"`
	JobCompletedAt *time.Time      `db:"job_completed_at" json:"job_completed_at,omitempty"`
	Status         string          `db:"status" json:"status"`
	FailureInfo    json.RawMessage `db:"failure_info" json:"failure_info,omitempty"`
	Provider       string          `db:"provider" json:"provider"`
	EntityID       int64           `db:"entity_id" json:"entity_id"`
	EntityName     string          `db:"entity_name" json:"entity_name"`
	EntityType     string          `db:"entity_type" json:"entity_type"`
	RepoFullName   string          `db:"repo_full_name" json:"repo_full_name"`
	InstallationID int64           `db:"installation_id" json:"installation_id"`
	JobLabels      json.RawMessage `db:"job_labels" json:"job_labels"`
	K8sSelector    NodeSelector    `db:"k8s_selector" json:"k8s_selector"`
	K8sImage       string          `db:"k8s_image" json:"k8s_image"`
	K8sPod         *string         `db:"k8s_pod" json:"k8s_pod,omitempty"`
	HTMLURL        *string         `db:"html_url" json:"html_url,omitempty"`
	CreatedAt      time.Time       `db:"created_at" json:"created_at"`
	UpdatedAt      time.Time       `db:"updated_at" json:"updated_at"`
}

// WeeklyEntityUsage is one row of the weekly per-entity job-duration report.
type WeeklyEntityUsage struct {
	Week                 time.Time `db:"week" json:"week"`
	EntityName           string    `db:"entity_name" json:"entity_name"`
	TotalDurationMinutes int64     `db:"total_duration_minutes" json:"total_duration_minutes"`
	JobCount             int64     `db:"job_count" json:"job_count"`
}

// Entity bundles the three identifying fields. Keep the flat DB columns for
// the SQL roundtrip and JSON shape UI consumers depend on (invariant 1055cc8).
func (j Job) Entity() Entity {
	return Entity{Type: EntityType(j.EntityType), Name: j.EntityName, ID: j.EntityID}
}

// Selector returns the node labels this job must be placed on.
func (j Job) Selector() NodeSelector { return j.K8sSelector }

// LogValue groups the identifying GitHub-side facts so callers log `"job", j`
// once instead of repeating id/name/conclusion attrs at every call site.
func (j Job) LogValue() slog.Value {
	attrs := []slog.Attr{slog.Int64("id", j.JobID)}
	if j.JobName != nil && *j.JobName != "" {
		attrs = append(attrs, slog.String("name", *j.JobName))
	}
	if j.JobConclusion != nil && *j.JobConclusion != "" {
		attrs = append(attrs, slog.String("conclusion", *j.JobConclusion))
	}
	return slog.GroupValue(attrs...)
}

// Worker is one row of the workers table.
type Worker struct {
	PodName        string          `db:"pod_name" json:"pod_name"`
	Provider       string          `db:"provider" json:"provider"`
	EntityID       int64           `db:"entity_id" json:"entity_id"`
	EntityName     string          `db:"entity_name" json:"entity_name"`
	EntityType     string          `db:"entity_type" json:"entity_type"`
	InstallationID int64           `db:"installation_id" json:"installation_id"`
	RepoFullName   *string         `db:"repo_full_name" json:"repo_full_name,omitempty"`
	JobLabels      json.RawMessage `db:"job_labels" json:"job_labels"`
	K8sSelector    NodeSelector    `db:"k8s_selector" json:"k8s_selector"`
	K8sImage       string          `db:"k8s_image" json:"k8s_image"`
	K8sNode        *string         `db:"k8s_node" json:"k8s_node,omitempty"`
	Status         string          `db:"status" json:"status"`
	FailureInfo    json.RawMessage `db:"failure_info" json:"failure_info,omitempty"`
	CreatedAt      time.Time       `db:"created_at" json:"created_at"`
	RunningAt      *time.Time      `db:"running_at" json:"running_at,omitempty"`
	CompletedAt    *time.Time      `db:"completed_at" json:"completed_at,omitempty"`
	UpdatedAt      time.Time       `db:"updated_at" json:"updated_at"`
}

func (w Worker) Entity() Entity {
	return Entity{Type: EntityType(w.EntityType), Name: w.EntityName, ID: w.EntityID}
}

// Selector returns the node labels this worker's pod was placed on.
func (w Worker) Selector() NodeSelector { return w.K8sSelector }

// InstallationEvent is one row of installation_events (read shape).
type InstallationEvent struct {
	ID             int64           `db:"id" json:"id"`
	Source         string          `db:"source" json:"source"`
	Event          string          `db:"event" json:"event"`
	Outcome        string          `db:"outcome" json:"outcome"`
	InstallationID *int64          `db:"installation_id" json:"installation_id,omitempty"`
	AppID          *int64          `db:"app_id" json:"app_id,omitempty"`
	EntityType     *string         `db:"entity_type" json:"entity_type,omitempty"`
	EntityID       *int64          `db:"entity_id" json:"entity_id,omitempty"`
	EntityName     *string         `db:"entity_name" json:"entity_name,omitempty"`
	ReceivedAt     time.Time       `db:"received_at" json:"received_at"`
	JobID          *string         `db:"job_id" json:"job_id,omitempty"`
	RepoFullName   *string         `db:"repo_full_name" json:"repo_full_name,omitempty"`
	Payload        json.RawMessage `db:"payload" json:"-"`
}

// FailureInfo is the sealed interface implemented by FailureInfoV1 and
// FailureInfoV2. Two on-disk schemas coexist for workers.failure_info /
// jobs.failure_info, and which one is correct depends on the failure
// mode:
//
//   - FailureInfoV1 (non-pod failures): {"version":1,"message":"..."} --
//     a free-form human message with no structured fields. Used by the
//     scheduler when the failure isn't a k8s pod outcome (installation
//     404, job missing on GitHub, run completed with a queued job, ...).
//   - FailureInfoV2 (pod failures): {"version":2, "reason":<enum>,
//     "pod_reason":..., "pod_message":..., "containers":..., "events":...}
//     populated from CollectCIPodFailureInfo. Reason is a typed enum value
//     (ReasonPodFailed, ReasonPodStuckPending, ...).
//
// DB.Mark{Job,Worker}Failed accept the interface so a caller can pass
// either variant; the on-disk shape is determined by the concrete type.
// Renderers must look at "version" in the parsed JSON first and pick
// the right branch.
type FailureInfo interface {
	isFailureInfo()
}

// FailureInfoV1 is the non-pod failure shape: a free-form message and
// nothing else. Marshals as {"version":1, "message":"..."}.
type FailureInfoV1 struct {
	Message string
}

// FailureInfoV2 is the structured pod-failure shape produced by
// CollectCIPodFailureInfo. Marshals as {"version":2, "reason":..., ...}.
type FailureInfoV2 struct {
	Reason       FailureReason
	PodReason    string
	PodMessage   string
	Containers   map[string]ContainerInfo
	Events       []EventInfo
	CollectError string
}

func (FailureInfoV1) isFailureInfo() {}

func (FailureInfoV2) isFailureInfo() {}

func (f FailureInfoV1) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Version int    `json:"version"`
		Message string `json:"message,omitempty"`
	}{1, f.Message})
}

func (f FailureInfoV2) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Version      int                      `json:"version"`
		Reason       FailureReason            `json:"reason"`
		PodReason    string                   `json:"pod_reason,omitempty"`
		PodMessage   string                   `json:"pod_message,omitempty"`
		Containers   map[string]ContainerInfo `json:"containers,omitempty"`
		Events       []EventInfo              `json:"events,omitempty"`
		CollectError string                   `json:"collect_error,omitempty"`
	}{2, f.Reason, f.PodReason, f.PodMessage, f.Containers, f.Events, f.CollectError})
}

// ContainerInfo holds termination details + optional logs for one container.
type ContainerInfo struct {
	ExitCode *int32 `json:"exit_code"`
	Reason   string `json:"reason"`
	Message  string `json:"message"`
	Logs     string `json:"logs,omitempty"`
}

// EventInfo captures one Kubernetes pod event.
type EventInfo struct {
	Type      string `json:"type"`
	Reason    string `json:"reason"`
	Message   string `json:"message"`
	Count     int32  `json:"count"`
	FirstSeen string `json:"first_seen,omitempty"`
	LastSeen  string `json:"last_seen,omitempty"`
}

// GHRunner is the GitHub Actions runner registration row.
type GHRunner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"` // online, offline, ...
	Busy   bool   `json:"busy"`
}

// GHJob is the subset of the GitHub job-info response we use.
type GHJob struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Status      string     `json:"status"`     // queued, in_progress, completed
	Conclusion  *string    `json:"conclusion"` // null, success, failure, cancelled, ...
	RunnerName  string     `json:"runner_name"`
	RunID       int64      `json:"run_id"`
	CreatedAt   *time.Time `json:"created_at,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

// LogValue groups the identifying GitHub-side facts so callers log `"job", j`
// once instead of repeating id/name/conclusion attrs at every call site.
func (j GHJob) LogValue() slog.Value {
	attrs := []slog.Attr{slog.Int64("id", j.ID), slog.String("name", j.Name)}
	if j.Conclusion != nil && *j.Conclusion != "" {
		attrs = append(attrs, slog.String("conclusion", *j.Conclusion))
	}
	return slog.GroupValue(attrs...)
}

// GHRun is the subset of the GitHub workflow-run response we use.
// A run can finish (status=completed, conclusion!=null) while one of
// its jobs stays stuck in status=queued forever — that's the case the
// scheduler reconciles against.
type GHRun struct {
	Status     string  `json:"status"`
	Conclusion *string `json:"conclusion"`
}

// Installation is the parsed shape of GET /app/installations/{id}.
type Installation struct {
	ID      int64           `json:"id"`
	Account InstallAccount  `json:"account"`
	Raw     json.RawMessage `json:"-"`
}

type InstallAccount struct {
	Login string `json:"login"`
	Type  string `json:"type"`
	ID    int64  `json:"id"`
}

// GitHubAPIError carries the HTTP status code so callers can distinguish 404.
type GitHubAPIError struct {
	StatusCode int
	Message    string
}

func (e *GitHubAPIError) Error() string { return e.Message }

// IsRateLimited reports whether err is a GitHub rate-limit / secondary-limit
// rejection. GitHub answers primary limits with 403 and secondary limits with
// 403 or 429; both mean "back off this entity" (invariant: the token is scoped
// per installation, so one entity's limit says nothing about the others).
func IsRateLimited(err error) bool {
	var apiErr *GitHubAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == 429 || apiErr.StatusCode == 403
}

// SortedJSON returns labels as a JSONB-compatible string with stable sort.
// Used for jobs.job_labels / workers.job_labels write/match paths.
func SortedJSON(labels []string) string {
	sorted := append([]string{}, labels...)
	// simple sort; lengths are tiny (typically <5)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j-1] > sorted[j]; j-- {
			sorted[j-1], sorted[j] = sorted[j], sorted[j-1]
		}
	}
	b, _ := json.Marshal(sorted)
	return string(b)
}

// AgeSeconds returns seconds since t. nil → +Inf so timeout comparisons
// treat "never set" as stale.
func AgeSeconds(t *time.Time) float64 {
	if t == nil {
		return 1e308
	}
	return time.Since(*t).Seconds()
}

// CIRunnerSpec is a CI runner pod: the shared shape plus the GitHub JIT
// config and the entity labels.
type CIRunnerSpec struct {
	RunnerSpec
	JITConfig string
	Entity    Entity
}

// pgCIDB wires the CIDB interface to a pool. A separate connection (listenConn)
// holds the LISTEN session for the {schema}_queue_event channel.
type pgCIDB struct {
	pool       pgxPool
	schema     string
	listenConn listenConn
}

// listenConn is the subset of *pgx.Conn used for LISTEN/NOTIFY. Tests stub it.
type listenConn interface {
	WaitForNotification(ctx context.Context) (*pgconn.Notification, error)
	Close(ctx context.Context) error
}

// q picks the right queryer for ctx: pinned tx if WithWorkerLock is active,
// otherwise a fresh pool connection.
func (d *pgCIDB) q(ctx context.Context) queryer { return queryerFor(ctx, d.pool) }

// OpenCIDB creates the pool, sets default search_path on each conn, and opens
// the LISTEN connection. The returned DB satisfies the internal.CIDB interface.
func OpenCIDB(ctx context.Context, cfg Config) (CIDB, error) {
	schema := cfg.PostgresSchema
	pool, err := openPool(ctx, cfg, schema)
	if err != nil {
		return nil, err
	}

	lconn, err := pgx.Connect(ctx, cfg.PostgresURL)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("listen connect: %w", err)
	}
	if _, err := lconn.Exec(ctx, "SET search_path TO "+schema); err != nil {
		lconn.Close(ctx)
		pool.Close()
		return nil, fmt.Errorf("listen set search_path: %w", err)
	}
	if _, err := lconn.Exec(ctx, "LISTEN "+schema+"_queue_event"); err != nil {
		lconn.Close(ctx)
		pool.Close()
		return nil, fmt.Errorf("LISTEN: %w", err)
	}

	return &pgCIDB{pool: pool, schema: schema, listenConn: lconn}, nil
}

func (d *pgCIDB) Close() {
	if d.listenConn != nil {
		_ = d.listenConn.Close(context.Background())
	}
	d.pool.Close()
}

// WaitForJob blocks until a NOTIFY arrives on {schema}_queue_event or
// timeout elapses. Drains buffered notifications before returning so the
// scheduler isn't immediately re-woken for events captured while it was busy.
func (d *pgCIDB) WaitForJob(ctx context.Context, timeout time.Duration) error {
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := d.listenConn.WaitForNotification(wctx)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return err
	}
	// Drain any extras non-blockingly.
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer drainCancel()
	for {
		if _, err := d.listenConn.WaitForNotification(drainCtx); err != nil {
			return nil
		}
	}
}

// WithWorkerLock serializes demand-match across scheduler containers. The
// transaction holds LOCK TABLE workers IN EXCLUSIVE MODE for the full
// callback; the tx is attached to ctx so every nested write (mark_worker_*,
// add_worker, …) runs on the same conn and stays under the lock without
// self-deadlocking on the pool.
func (d *pgCIDB) WithWorkerLock(ctx context.Context, fn func(ctx context.Context) error) error {
	tx, err := d.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "LOCK TABLE workers IN EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("LOCK TABLE workers: %w", err)
	}
	if err := fn(withTx(ctx, tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// --- Job writes ---

// AddJob inserts a job row and emits NOTIFY on success. labels are sorted at
// write time so demand-match's equality query matches regardless of input
// order.
func (d *pgCIDB) AddJob(ctx context.Context, gh GHJob, entity Entity, provider, repoFullName string,
	installationID int64, k8sSelector NodeSelector, k8sImage, htmlURL string,
	labels []string) (bool, error) {
	j := Job{
		JobID:          gh.ID,
		JobName:        nilIfEmpty(gh.Name),
		JobCreatedAt:   gh.CreatedAt,
		Provider:       provider,
		EntityID:       entity.ID,
		EntityName:     entity.Name,
		EntityType:     string(entity.Type),
		RepoFullName:   repoFullName,
		InstallationID: installationID,
		K8sSelector:    k8sSelector,
		K8sImage:       k8sImage,
	}
	if htmlURL != "" {
		j.HTMLURL = &htmlURL
	}
	sortedLabels := SortedJSON(labels)
	now := time.Now().UTC()
	tag, err := d.q(ctx).Exec(ctx, `
		INSERT INTO jobs (job_id, status, provider, entity_id, entity_name, entity_type,
		                  repo_full_name, installation_id, job_labels, k8s_selector,
		                  k8s_image, html_url, created_at, updated_at,
		                  job_name, job_created_at)
		VALUES ($1, 'pending', $2, $3, $4, $5, $6, $7, $8::jsonb, $9::jsonb, $10, $11, $12, $12,
		        $13, $14)
		ON CONFLICT (job_id) DO NOTHING
	`, j.JobID, j.Provider, j.EntityID, j.EntityName, j.EntityType,
		j.RepoFullName, j.InstallationID, sortedLabels, j.K8sSelector, j.K8sImage, htmlURL, now,
		j.JobName, j.JobCreatedAt)
	if err != nil {
		return false, err
	}
	created := tag.RowsAffected() > 0
	if created {
		// NOTIFY is best-effort; the scheduler polls every PollInterval so a
		// missed wake-up at worst delays pickup by one tick.
		_, _ = d.q(ctx).Exec(ctx, fmt.Sprintf("NOTIFY %s_queue_event, $1", d.schema), fmt.Sprint(j.JobID))
	}
	return created, nil
}

// nilIfEmpty returns nil for "" and a pointer otherwise, for nullable text columns.
func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (d *pgCIDB) MarkJobRunning(ctx context.Context, gh GHJob) (string, error) {
	q := d.q(ctx)
	var prev *string
	err := q.QueryRow(ctx, `
		WITH prev AS (SELECT status FROM jobs WHERE job_id = $1)
		UPDATE jobs
		SET status = 'running',
		    k8s_pod = COALESCE(k8s_pod, $2),
		    job_started_at = COALESCE(job_started_at, $3),
		    updated_at = now()
		WHERE job_id = $1 AND status = 'pending'
		RETURNING (SELECT status::text FROM prev) AS prev_status
	`, gh.ID, gh.RunnerName, gh.StartedAt).Scan(&prev)
	if err == nil && prev != nil {
		return *prev, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	// UPDATE matched nothing — look up current status to return the right value.
	var current *string
	err = q.QueryRow(ctx, "SELECT status::text FROM jobs WHERE job_id = $1", gh.ID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) || current == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return *current, nil
}

func (d *pgCIDB) MarkJobCompleted(ctx context.Context, gh GHJob) (string, error) {
	q := d.q(ctx)
	var prev *string
	err := q.QueryRow(ctx, `
		WITH prev AS (SELECT status FROM jobs WHERE job_id = $1)
		UPDATE jobs
		SET status = 'completed',
		    k8s_pod = COALESCE(k8s_pod, $2),
		    job_started_at = COALESCE(job_started_at, $3),
		    job_completed_at = COALESCE(job_completed_at, $4),
		    job_conclusion = COALESCE(job_conclusion, $5),
		    updated_at = now()
		WHERE job_id = $1 AND (status = 'pending' OR status = 'running')
		RETURNING (SELECT status::text FROM prev) AS prev_status
	`, gh.ID, gh.RunnerName, gh.StartedAt, gh.CompletedAt, gh.Conclusion).Scan(&prev)
	if err == nil && prev != nil {
		return *prev, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var current *string
	err = q.QueryRow(ctx, "SELECT status::text FROM jobs WHERE job_id = $1", gh.ID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) || current == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return *current, nil
}

func (d *pgCIDB) MarkJobFailed(ctx context.Context, jobID int64, info FailureInfo) (string, error) {
	if info == nil {
		return "", errors.New("failure_info must not be nil")
	}
	infoJSON, err := json.Marshal(info)
	if err != nil {
		return "", err
	}
	q := d.q(ctx)
	var prev *string
	err = q.QueryRow(ctx, `
		WITH prev AS (SELECT status FROM jobs WHERE job_id = $1)
		UPDATE jobs SET status = 'failed', failure_info = $2::jsonb, updated_at = now()
		WHERE job_id = $1 AND (status = 'pending' OR status = 'running')
		RETURNING (SELECT status::text FROM prev) as prev_status
	`, jobID, string(infoJSON)).Scan(&prev)
	if err == nil && prev != nil {
		return *prev, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var current *string
	err = q.QueryRow(ctx, "SELECT status::text FROM jobs WHERE job_id = $1", jobID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) || current == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return *current, nil
}

// --- Job reads ---

func (d *pgCIDB) JobExistsForPod(ctx context.Context, podName string) (bool, error) {
	var x int
	err := d.q(ctx).QueryRow(ctx, "SELECT 1 FROM jobs WHERE k8s_pod = $1 LIMIT 1", podName).Scan(&x)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (d *pgCIDB) scanJobs(rows pgx.Rows) ([]Job, error) {
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.JobID, &j.Status, &j.FailureInfo, &j.Provider, &j.EntityID, &j.EntityName,
			&j.EntityType, &j.RepoFullName, &j.InstallationID, &j.JobLabels, &j.K8sSelector,
			&j.K8sImage, &j.K8sPod, &j.HTMLURL, &j.CreatedAt, &j.UpdatedAt,
			&j.JobName, &j.JobConclusion, &j.JobCreatedAt, &j.JobStartedAt, &j.JobCompletedAt); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (d *pgCIDB) GetActiveJobs(ctx context.Context) ([]Job, error) {
	rows, err := d.q(ctx).Query(ctx, `SELECT job_id, status, failure_info, provider, entity_id, entity_name,
			entity_type, repo_full_name, installation_id, job_labels, k8s_selector,
			k8s_image, k8s_pod, html_url, created_at, updated_at,
			job_name, job_conclusion, job_created_at, job_started_at, job_completed_at FROM jobs
		WHERE status = 'pending' OR status = 'running' ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	return d.scanJobs(rows)
}

func (d *pgCIDB) GetPendingJobs(ctx context.Context) ([]Job, error) {
	rows, err := d.q(ctx).Query(ctx, `SELECT job_id, status, failure_info, provider, entity_id, entity_name,
			entity_type, repo_full_name, installation_id, job_labels, k8s_selector,
			k8s_image, k8s_pod, html_url, created_at, updated_at,
			job_name, job_conclusion, job_created_at, job_started_at, job_completed_at FROM jobs
		WHERE status = 'pending' ORDER BY created_at, job_id`)
	if err != nil {
		return nil, err
	}
	return d.scanJobs(rows)
}

func (d *pgCIDB) GetAllJobs(ctx context.Context, start, end string, page, perPage int) ([]Job, int, error) {
	where, args := buildDateWhere(start, end)
	var total int
	if err := d.q(ctx).QueryRow(ctx, "SELECT COUNT(*) FROM jobs "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	pageArgs := append(append([]any{}, args...), perPage, page*perPage)
	rows, err := d.q(ctx).Query(ctx, `SELECT job_id, status, failure_info, provider, entity_id, entity_name,
			entity_type, repo_full_name, installation_id, job_labels, k8s_selector,
			k8s_image, k8s_pod, html_url, created_at, updated_at,
			job_name, job_conclusion, job_created_at, job_started_at, job_completed_at FROM jobs `+where+`
		ORDER BY created_at DESC LIMIT $`+fmt.Sprint(len(args)+1)+` OFFSET $`+fmt.Sprint(len(args)+2),
		pageArgs...)
	if err != nil {
		return nil, 0, err
	}
	jobs, err := d.scanJobs(rows)
	return jobs, total, err
}

func (d *pgCIDB) GetWeeklyEntityUsage(ctx context.Context) ([]WeeklyEntityUsage, error) {
	rows, err := d.q(ctx).Query(ctx, `
		SELECT date_trunc('week', job_completed_at)::date AS week,
		       CASE WHEN entity_name = 'riseproject-dev'
		            THEN COALESCE(NULLIF(repo_full_name, ''), entity_name)
		            ELSE entity_name
		       END AS entity_name,
		       CEIL(EXTRACT(EPOCH FROM SUM(
		           -- Jobs that never got a runner: GitHub cancels them after 24h in the queue,
		           -- reporting started = created and completed ~1 day later (plus a few seconds of drift).
		           CASE WHEN status = 'completed'
		                     AND job_conclusion = 'cancelled'
		                     AND job_created_at = job_started_at
		                     AND job_completed_at BETWEEN job_started_at + interval '1 day'
		                                          AND job_started_at + interval '1 day 1 minute'
		                THEN interval '0'
		                ELSE job_completed_at - job_started_at
		           END
		       )) / 60)::bigint AS total_duration_minutes,
		       COUNT(*) AS job_count
		FROM jobs
		WHERE job_started_at IS NOT NULL AND job_completed_at IS NOT NULL
		GROUP BY 1, 2
		ORDER BY 1, 2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WeeklyEntityUsage
	for rows.Next() {
		var u WeeklyEntityUsage
		if err := rows.Scan(&u.Week, &u.EntityName, &u.TotalDurationMinutes, &u.JobCount); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// buildDateWhere returns the SQL fragment and args for the optional date filter
// used by /jobs and /workers paginated endpoints.
func buildDateWhere(start, end string) (string, []any) {
	var clauses []string
	var args []any
	if start != "" {
		args = append(args, start)
		clauses = append(clauses, fmt.Sprintf("created_at >= $%d::timestamptz", len(args)))
	}
	if end != "" {
		args = append(args, end)
		clauses = append(clauses, fmt.Sprintf("created_at < $%d::timestamptz", len(args)))
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return "WHERE " + strings.Join(clauses, " AND "), args
}

// --- Pool/capacity helpers ---

func (d *pgCIDB) GetPoolDemand(ctx context.Context, entityID int64, labels []string) (int, int, error) {
	sortedLabels := SortedJSON(labels)
	var jobCount, workerCount int
	err := d.q(ctx).QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*) FROM jobs
			 WHERE entity_id = $1 AND job_labels = $2::jsonb
			   AND (status = 'pending' OR status = 'running')) AS job_count,
			(SELECT COUNT(*) FROM workers
			 WHERE entity_id = $1 AND job_labels = $2::jsonb
			   AND (status = 'pending' OR status = 'running')) AS worker_count
	`, entityID, sortedLabels).Scan(&jobCount, &workerCount)
	return jobCount, workerCount, err
}

func (d *pgCIDB) GetTotalWorkersForEntity(ctx context.Context, entityID int64) (int, error) {
	var n int
	err := d.q(ctx).QueryRow(ctx, `
		SELECT COUNT(*) FROM workers
		WHERE entity_id = $1 AND (status = 'pending' OR status = 'running')
	`, entityID).Scan(&n)
	return n, err
}

// --- Workers ---

func (d *pgCIDB) mcpMachinesTable() string {
	return pgx.Identifier{MCPSchema(d.schema), "mcp_machines"}.Sanitize()
}

// AddWorker also refuses names held by an MCP machine: the reconcile loop
// matches pods to workers by name, so a shared name would let CI adopt and
// kill the MCP pod.
func (d *pgCIDB) AddWorker(ctx context.Context, w Worker, labels []string) error {
	sortedLabels := SortedJSON(labels)
	tag, err := d.q(ctx).Exec(ctx, `
		INSERT INTO workers (pod_name, provider, entity_id, entity_name, entity_type,
		                     installation_id, repo_full_name, k8s_selector, job_labels,
		                     k8s_image, status, created_at, updated_at)
		SELECT $1::text, $2::provider_enum, $3::bigint, $4::text, $5::text, $6::bigint, $7::text,
		       $8::jsonb, $9::jsonb, $10::text, 'pending', now(), now()
		WHERE NOT EXISTS (SELECT 1 FROM `+d.mcpMachinesTable()+` WHERE pod_name = $1)
		ON CONFLICT (pod_name) DO NOTHING
	`, w.PodName, w.Provider, w.EntityID, w.EntityName, w.EntityType,
		w.InstallationID, w.RepoFullName, w.K8sSelector, sortedLabels, w.K8sImage)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrDuplicatePodName
	}
	return nil
}

func (d *pgCIDB) MarkWorkerRunning(ctx context.Context, podName, node string, runningAt *time.Time) error {
	_, err := d.q(ctx).Exec(ctx, `
		UPDATE workers
		SET status = 'running',
		    k8s_node = $1,
		    running_at = COALESCE(running_at, $2, now()),
		    updated_at = now()
		WHERE pod_name = $3 AND status = 'pending'
	`, node, runningAt, podName)
	return err
}

func (d *pgCIDB) MarkWorkerCompleted(ctx context.Context, podName, node string, completedAt *time.Time) error {
	_, err := d.q(ctx).Exec(ctx, `
		UPDATE workers
		SET status = 'completed',
		    k8s_node = COALESCE(k8s_node, $1),
		    completed_at = COALESCE(completed_at, $2, now()),
		    updated_at = now()
		WHERE pod_name = $3 AND (status = 'pending' OR status = 'running')
	`, node, completedAt, podName)
	return err
}

func (d *pgCIDB) MarkWorkerFailed(ctx context.Context, podName, node string, info FailureInfo, completedAt *time.Time) error {
	if info == nil {
		return errors.New("failure_info must not be nil")
	}
	infoJSON, err := json.Marshal(info)
	if err != nil {
		return err
	}
	_, err = d.q(ctx).Exec(ctx, `
		UPDATE workers
		SET status = 'failed',
		    k8s_node = COALESCE(k8s_node, $1),
		    failure_info = $2::jsonb,
		    completed_at = COALESCE($3, now()),
		    updated_at = now()
		WHERE pod_name = $4 AND (status = 'pending' OR status = 'running')
	`, node, string(infoJSON), completedAt, podName)
	return err
}

func (d *pgCIDB) MarkWorkerOrphaned(ctx context.Context, podName string) error {
	_, err := d.q(ctx).Exec(ctx, `
		UPDATE workers
		SET status = 'completed',
		    completed_at = COALESCE(completed_at, now()),
		    updated_at = now()
		WHERE pod_name = $1 AND (status = 'pending' OR status = 'running')
	`, podName)
	return err
}

func (d *pgCIDB) scanWorkers(rows pgx.Rows) ([]Worker, error) {
	defer rows.Close()
	var out []Worker
	for rows.Next() {
		var w Worker
		if err := rows.Scan(&w.PodName, &w.Provider, &w.EntityID, &w.EntityName, &w.EntityType,
			&w.InstallationID, &w.RepoFullName, &w.JobLabels, &w.K8sSelector, &w.K8sImage, &w.K8sNode,
			&w.Status, &w.FailureInfo, &w.CreatedAt, &w.RunningAt, &w.CompletedAt, &w.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (d *pgCIDB) GetActiveJobsAndWorkers(ctx context.Context) ([]Job, []Worker, error) {
	jobs, err := d.GetActiveJobs(ctx)
	if err != nil {
		return nil, nil, err
	}
	workers, err := d.GetActiveWorkers(ctx)
	return jobs, workers, err
}

func (d *pgCIDB) GetActiveWorkers(ctx context.Context) ([]Worker, error) {
	rows, err := d.q(ctx).Query(ctx, `SELECT pod_name, provider, entity_id, entity_name, entity_type,
			installation_id, repo_full_name, job_labels, k8s_selector, k8s_image, k8s_node,
			status, failure_info, created_at, running_at, completed_at, updated_at FROM workers
		WHERE status = 'pending' OR status = 'running' ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	return d.scanWorkers(rows)
}

func (d *pgCIDB) GetAllWorkers(ctx context.Context, start, end string, page, perPage int) ([]Worker, int, error) {
	where, args := buildDateWhere(start, end)
	var total int
	if err := d.q(ctx).QueryRow(ctx, "SELECT COUNT(*) FROM workers "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	pageArgs := append(append([]any{}, args...), perPage, page*perPage)
	rows, err := d.q(ctx).Query(ctx, `SELECT pod_name, provider, entity_id, entity_name, entity_type,
			installation_id, repo_full_name, job_labels, k8s_selector, k8s_image, k8s_node,
			status, failure_info, created_at, running_at, completed_at, updated_at FROM workers `+where+`
		ORDER BY created_at DESC LIMIT $`+fmt.Sprint(len(args)+1)+` OFFSET $`+fmt.Sprint(len(args)+2),
		pageArgs...)
	if err != nil {
		return nil, 0, err
	}
	workers, err := d.scanWorkers(rows)
	return workers, total, err
}

func (d *pgCIDB) GetWorkersForReconcile(ctx context.Context, terminalLookback time.Duration) ([]Worker, error) {
	rows, err := d.q(ctx).Query(ctx, `
		SELECT pod_name, provider, entity_id, entity_name, entity_type,
			installation_id, repo_full_name, job_labels, k8s_selector, k8s_image, k8s_node,
			status, failure_info, created_at, running_at, completed_at, updated_at FROM workers
		WHERE status IN ('pending', 'running')
		   OR (status IN ('completed', 'failed')
		       AND completed_at IS NOT NULL
		       AND completed_at > now() - make_interval(secs => $1))
	`, terminalLookback.Seconds())
	if err != nil {
		return nil, err
	}
	return d.scanWorkers(rows)
}

// --- Installation events ---

func (d *pgCIDB) AddInstallationEvent(ctx context.Context, e InstallationEvent, payload []byte) (int64, error) {
	if payload == nil {
		payload = []byte("{}")
	}
	var id int64
	err := d.q(ctx).QueryRow(ctx, `
		INSERT INTO installation_events
			(source, event, outcome, installation_id, app_id, entity_type,
			 entity_id, entity_name, payload)
		VALUES ($1, $2, $3, $4, $5, $6::entity_type_enum, $7, $8, $9::jsonb)
		RETURNING id
	`, e.Source, e.Event, e.Outcome, e.InstallationID, e.AppID, e.EntityType,
		e.EntityID, e.EntityName, string(payload)).Scan(&id)
	return id, err
}

func (d *pgCIDB) GetEventsByEntityID(ctx context.Context, entityID int64) ([]InstallationEvent, error) {
	rows, err := d.q(ctx).Query(ctx, `
		SELECT id, source, event, outcome, installation_id, app_id, entity_type,
		       entity_id, entity_name, received_at,
		       CASE WHEN event LIKE 'workflow_job.%%'
		            THEN payload->'workflow_job'->>'id' END AS job_id,
		       CASE WHEN event LIKE 'workflow_job.%%'
		            THEN payload->'repository'->>'full_name' END AS repo_full_name
		FROM installation_events
		WHERE entity_id = $1
		ORDER BY received_at
	`, entityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InstallationEvent
	for rows.Next() {
		var e InstallationEvent
		if err := rows.Scan(&e.ID, &e.Source, &e.Event, &e.Outcome, &e.InstallationID, &e.AppID,
			&e.EntityType, &e.EntityID, &e.EntityName, &e.ReceivedAt, &e.JobID, &e.RepoFullName); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (d *pgCIDB) GetPayloadByID(ctx context.Context, eventID int64) ([]byte, error) {
	var payload []byte
	err := d.q(ctx).QueryRow(ctx, "SELECT payload FROM installation_events WHERE id = $1", eventID).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return payload, err
}

func (d *pgCIDB) GetEntityIDForInstallation(ctx context.Context, installationID int64) (int64, bool, error) {
	var eid int64
	err := d.q(ctx).QueryRow(ctx, `
		SELECT entity_id FROM installation_events
		WHERE installation_id = $1 AND entity_id IS NOT NULL
		ORDER BY received_at DESC LIMIT 1
	`, installationID).Scan(&eid)
	if err == nil {
		return eid, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, false, err
	}
	err = d.q(ctx).QueryRow(ctx, `
		SELECT entity_id FROM jobs WHERE installation_id = $1 ORDER BY created_at DESC LIMIT 1
	`, installationID).Scan(&eid)
	if err == nil {
		return eid, true, nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return 0, false, err
}

func (d *pgCIDB) GetEntityIDForJob(ctx context.Context, jobID int64) (int64, bool, error) {
	var eid int64
	err := d.q(ctx).QueryRow(ctx, "SELECT entity_id FROM jobs WHERE job_id = $1", jobID).Scan(&eid)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return eid, err == nil, err
}

// ProvisionCIRunner creates a CI runner pod from the shared shape plus the
// RUNNER_JITCONFIG env and the entity labels.
func (k *K8sClient) ProvisionCIRunner(ctx context.Context, spec CIRunnerSpec) error {
	if !spec.Selector.Valid() {
		return ErrEmptySelector
	}
	pod := newRunnerPod(spec.RunnerSpec, runnerPodOptions{
		Workload: WorkloadCI,
		Labels: map[string]string{
			"riseproject.dev/entity_id":   strconv.FormatInt(spec.Entity.ID, 10),
			"riseproject.dev/entity_name": spec.Entity.Name,
		},
		Env: []corev1.EnvVar{
			{Name: "RUNNER_WAIT_FOR_DOCKER_IN_SECONDS", Value: "60"},
			{Name: "RUNNER_JITCONFIG", Value: spec.JITConfig},
		},
		// 24h queue limit + 5d execution limit + 2h buffer = 525600s.
		ActiveDeadlineSeconds: 525600,
	})
	_, err := k.createRunnerPod(ctx, pod)
	return err
}

// CollectCIPodFailureInfo builds the FailureInfoV2 shape: container exit
// codes/messages/logs plus pod events. Best-effort — never returns an error.
func (k *K8sClient) CollectCIPodFailureInfo(ctx context.Context, p Pod, reason FailureReason) FailureInfoV2 {
	info := FailureInfoV2{
		Reason:     reason,
		Containers: map[string]ContainerInfo{},
		Events:     nil,
		PodMessage: p.Message,
		PodReason:  p.Reason,
	}
	collect := func(list []ContainerStatus) {
		for _, cs := range list {
			ci := ContainerInfo{
				ExitCode: cs.ExitCode,
				Reason:   cs.Reason,
				Message:  cs.Message,
			}
			if cs.Waiting && ci.Reason == "" && ci.Message == "" {
				ci.Reason = cs.WaitingReason
				ci.Message = cs.WaitingMessage
			}
			logs, _ := k.GetPodLogs(ctx, p.Name, cs.Name)
			ci.Logs = logs
			info.Containers[cs.Name] = ci
		}
	}
	collect(p.Containers)
	collect(p.InitContainers)
	evs, _ := k.GetPodEvents(ctx, p.Name) // best-effort; an empty Events slice is OK
	for _, ev := range evs {
		info.Events = append(info.Events, EventInfo{
			Type:      ev.Type,
			Reason:    ev.Reason,
			Message:   ev.Message,
			Count:     ev.Count,
			FirstSeen: optTime(ev.FirstSeen),
			LastSeen:  optTime(ev.LastSeen),
		})
	}
	return info
}

func optTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.RFC3339)
}
