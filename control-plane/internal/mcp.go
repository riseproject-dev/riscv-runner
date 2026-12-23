// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// MCPMachineStatus matches mcp_machine_status_enum.
type MCPMachineStatus string

const (
	MCPMachineProvisioning MCPMachineStatus = "provisioning"
	MCPMachineReady        MCPMachineStatus = "ready"
	MCPMachineFinished     MCPMachineStatus = "finished"
	MCPMachineFailed       MCPMachineStatus = "failed"
)

// Active machines are the only ones whose keys the jumpbox may accept.
func (s MCPMachineStatus) Active() bool {
	return s == MCPMachineProvisioning || s == MCPMachineReady
}

// MCPFinishReason is stored verbatim in mcp_machines.finish_reason.
type MCPFinishReason string

const (
	MCPFinishReleased     MCPFinishReason = "released"
	MCPFinishLeaseExpired MCPFinishReason = "lease_expired"
	MCPFinishMaxLifetime  MCPFinishReason = "max_lifetime"
	MCPFinishPodFailed    MCPFinishReason = "pod_failed"
	MCPFinishNoCapacity   MCPFinishReason = "no_capacity"
)

// MCPMachineConfig is one machine type offered by the allocation service.
type MCPMachineConfig struct {
	Name        string
	Description string
	Selector    NodeSelector
}

// MCPMachineConfigs lists what agents may allocate. Names are part of the public
// MCP contract (list_configs / allocate), so renaming one breaks clients.
var MCPMachineConfigs = []MCPMachineConfig{
	{
		Name:        BoardScalewayEMRV1,
		Description: "Scaleway Elastic Metal RV1 (T-Head TH1520, 4 cores, RV64GC)",
		Selector:    NodeSelector{Board: BoardScalewayEMRV1, Provider: ProviderScaleway},
	},
	{
		Name:        BoardSpacemitK3,
		Description: "SpacemiT K3 (RVA23)",
		Selector:    NodeSelector{Board: BoardSpacemitK3, Provider: ProviderRISE},
	},
}

// The jumpbox's public address. One process serves both stages, each on its
// own port, so stages never share a listener.
const (
	MCPJumpboxHost        = "347b1616-6284-463c-a350-d4525a71a792.pub.instances.scw.cloud"
	MCPJumpboxProdPort    = 2022
	MCPJumpboxStagingPort = 2222
)

// Secret file names inside the MCP pod secret volume.
const (
	MCPSecretPodKey             = "pod_key"
	MCPSecretPodToken           = "pod_token"
	MCPSecretSSHDHostKey        = "sshd_host_key"
	MCPSecretAgentAuthorizedKey = "agent_authorized_key"
	MCPSecretJBHostKeys         = "jb_host_keys"

	MCPSecretDir = "/etc/rise-riscv-runner/secret"
)

// MCPToken is one row of mcp_tokens.
type MCPToken struct {
	ID          string
	Description string
	MaxMachines int
	MaxLifetime time.Duration
	Disabled    bool
}

// MCPMachine is one row of mcp_machines.
type MCPMachine struct {
	PodName        string
	TokenID        string
	Config         string
	Status         MCPMachineStatus
	AgentKeyFP     string
	AgentPublicKey string
	PodKeyFP       string
	PodTokenHash   []byte
	HostPublicKey  string
	K8sNode        *string
	CreatedAt      time.Time
	ReadyAt        *time.Time
	TunnelSeenAt   *time.Time
	LeaseDeadline  time.Time
	HardDeadline   time.Time
	FinishedAt     *time.Time
	FinishReason   *MCPFinishReason
}

func (m MCPMachine) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("pod_name", m.PodName),
		slog.String("token_id", m.TokenID),
		slog.String("config", m.Config),
		slog.String("status", string(m.Status)),
	)
}

// MCPKeyRole is the role a fingerprint plays on the jumpbox.
type MCPKeyRole string

const (
	MCPKeyRoleAgent MCPKeyRole = "agent"
	MCPKeyRolePod   MCPKeyRole = "pod"
)

// MCPKeyBinding is what the jumpbox learns about one fingerprint.
type MCPKeyBinding struct {
	Role    MCPKeyRole `json:"role"`
	PodName string     `json:"pod_name"`
}

var (
	// ErrMCPQuotaExceeded is returned by InsertMachine when the token already
	// holds max_machines active machines.
	ErrMCPQuotaExceeded = errors.New("quota exceeded")
	// ErrMCPMachineNotActive is returned by lifecycle updates on a machine that
	// is finished, failed or unknown.
	ErrMCPMachineNotActive = errors.New("machine not active")
)

// MCPRunnerSpec is an MCP runner pod: the shared shape plus the pod env and
// the secret volume.
type MCPRunnerSpec struct {
	RunnerSpec
	HardDeadline time.Time
	JBAddr       string
	ASURL        string
	// Secret holds the pod secret files keyed by file name.
	Secret map[string][]byte
}

// MCPSchema is the schema holding the MCP tables next to a CI schema. Both
// live in one database under the same credentials, so each workload can
// check the other's pod names.
func MCPSchema(ciSchema string) string { return "mcp-" + ciSchema }

// MCPRenewedLease is the lease arithmetic of every renewal: never shorter than
// the current lease, never past the hard deadline. MCPDB.RenewLease applies
// the same rule in SQL.
func MCPRenewedLease(lease, hard, until time.Time) time.Time {
	if until.After(hard) {
		until = hard
	}
	if lease.After(until) {
		return lease
	}
	return until
}

// pgMCPDB implements MCPDB on the mcp-{prod,staging} schema. Only the
// allocation service opens it, and it needs no LISTEN connection.
type pgMCPDB struct {
	pool pgxPool
	// ciSchema is where the CI workers table lives, for the name check.
	ciSchema string
}

// OpenMCPDB creates a pool on the CI database with the MCP schema as the
// search_path, without the CI LISTEN connection.
func OpenMCPDB(ctx context.Context, cfg Config) (MCPDB, error) {
	pool, err := openPool(ctx, cfg, MCPSchema(cfg.PostgresSchema))
	if err != nil {
		return nil, err
	}
	return &pgMCPDB{pool: pool, ciSchema: cfg.PostgresSchema}, nil
}

func (d *pgMCPDB) Close() { d.pool.Close() }

func (d *pgMCPDB) q(ctx context.Context) queryer { return queryerFor(ctx, d.pool) }

const machineColumns = `pod_name, token_id, config, status::text, agent_key_fp, agent_public_key,
	pod_key_fp, pod_token_hash, host_public_key, k8s_node, created_at, ready_at,
	tunnel_seen_at, lease_deadline, hard_deadline, finished_at, finish_reason`

const activeMachine = `status IN ('provisioning', 'ready')`

func scanMachine(row pgx.Row) (MCPMachine, error) {
	var m MCPMachine
	var status string
	var reason *string
	err := row.Scan(&m.PodName, &m.TokenID, &m.Config, &status, &m.AgentKeyFP, &m.AgentPublicKey,
		&m.PodKeyFP, &m.PodTokenHash, &m.HostPublicKey, &m.K8sNode, &m.CreatedAt, &m.ReadyAt,
		&m.TunnelSeenAt, &m.LeaseDeadline, &m.HardDeadline, &m.FinishedAt, &reason)
	if err != nil {
		return MCPMachine{}, err
	}
	m.Status = MCPMachineStatus(status)
	if reason != nil {
		r := MCPFinishReason(*reason)
		m.FinishReason = &r
	}
	return m, nil
}

func collectMachines(rows pgx.Rows, err error) ([]MCPMachine, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MCPMachine
	for rows.Next() {
		m, err := scanMachine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// updateMachine runs an UPDATE ... RETURNING on one machine and maps "no row"
// to ErrMachineNotActive, since every lifecycle update filters on status.
func (d *pgMCPDB) updateMachine(ctx context.Context, sql string, args ...any) (MCPMachine, error) {
	m, err := scanMachine(d.q(ctx).QueryRow(ctx, sql, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return MCPMachine{}, ErrMCPMachineNotActive
	}
	return m, err
}

func (d *pgMCPDB) GetTokenByHash(ctx context.Context, hash []byte) (MCPToken, bool, error) {
	var t MCPToken
	var lifetimeSecs float64
	err := d.q(ctx).QueryRow(ctx, `
		SELECT id, description, max_machines, EXTRACT(EPOCH FROM max_lifetime)::float8, disabled
		FROM mcp_tokens WHERE token_hash = $1
	`, hash).Scan(&t.ID, &t.Description, &t.MaxMachines, &lifetimeSecs, &t.Disabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return MCPToken{}, false, nil
	}
	if err != nil {
		return MCPToken{}, false, err
	}
	t.MaxLifetime = time.Duration(lifetimeSecs * float64(time.Second))
	return t, true, nil
}

func (d *pgMCPDB) CountActiveMachines(ctx context.Context, tokenID string) (int, error) {
	var n int
	err := d.q(ctx).QueryRow(ctx,
		`SELECT COUNT(*) FROM mcp_machines WHERE token_id = $1 AND `+activeMachine, tokenID).Scan(&n)
	return n, err
}

func (d *pgMCPDB) InsertMachine(ctx context.Context, m MCPMachine) error {
	tx, err := d.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(context.Background())

	// The row lock serializes allocations per token, so two concurrent
	// allocate calls cannot both pass the quota check.
	var maxMachines int
	err = tx.QueryRow(ctx, `SELECT max_machines FROM mcp_tokens WHERE id = $1 AND NOT disabled FOR UPDATE`,
		m.TokenID).Scan(&maxMachines)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("token %q not found or disabled", m.TokenID)
	}
	if err != nil {
		return err
	}
	var active int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM mcp_machines WHERE token_id = $1 AND `+activeMachine,
		m.TokenID).Scan(&active); err != nil {
		return err
	}
	if active >= maxMachines {
		return ErrMCPQuotaExceeded
	}

	// The CI scheduler matches pods to workers rows by name, so a name it
	// has ever used must not be reused here.
	tag, err := tx.Exec(ctx, `
		INSERT INTO mcp_machines (pod_name, token_id, config, status, agent_key_fp, agent_public_key,
		                          pod_key_fp, pod_token_hash, host_public_key, created_at,
		                          lease_deadline, hard_deadline)
		SELECT $1::text, $2::text, $3::text, 'provisioning', $4::text, $5::text,
		       $6::text, $7::bytea, $8::text, $9::timestamptz, $10::timestamptz, $11::timestamptz
		WHERE NOT EXISTS (SELECT 1 FROM `+pgx.Identifier{d.ciSchema, "workers"}.Sanitize()+` WHERE pod_name = $1)
		ON CONFLICT (pod_name) DO NOTHING
	`, m.PodName, m.TokenID, m.Config, m.AgentKeyFP, m.AgentPublicKey,
		m.PodKeyFP, m.PodTokenHash, m.HostPublicKey, m.CreatedAt, m.LeaseDeadline, m.HardDeadline)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrDuplicatePodName
	}
	return tx.Commit(ctx)
}

func (d *pgMCPDB) GetMachine(ctx context.Context, podName string) (MCPMachine, bool, error) {
	m, err := scanMachine(d.q(ctx).QueryRow(ctx,
		`SELECT `+machineColumns+` FROM mcp_machines WHERE pod_name = $1`, podName))
	if errors.Is(err, pgx.ErrNoRows) {
		return MCPMachine{}, false, nil
	}
	return m, err == nil, err
}

func (d *pgMCPDB) GetMachineByPodTokenHash(ctx context.Context, hash []byte) (MCPMachine, bool, error) {
	m, err := scanMachine(d.q(ctx).QueryRow(ctx,
		`SELECT `+machineColumns+` FROM mcp_machines WHERE pod_token_hash = $1`, hash))
	if errors.Is(err, pgx.ErrNoRows) {
		return MCPMachine{}, false, nil
	}
	return m, err == nil, err
}

func (d *pgMCPDB) ListActiveMachines(ctx context.Context, tokenID string) ([]MCPMachine, error) {
	return collectMachines(d.q(ctx).Query(ctx,
		`SELECT `+machineColumns+` FROM mcp_machines WHERE token_id = $1 AND `+activeMachine+
			` ORDER BY created_at`, tokenID))
}

func (d *pgMCPDB) ListActivePodNames(ctx context.Context) (map[string]bool, error) {
	rows, err := d.q(ctx).Query(ctx, `SELECT pod_name FROM mcp_machines WHERE `+activeMachine)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

func (d *pgMCPDB) RenewLease(ctx context.Context, podName string, until time.Time, touchTunnel bool, now time.Time) (MCPMachine, error) {
	return d.updateMachine(ctx, `
		UPDATE mcp_machines
		SET lease_deadline = GREATEST(lease_deadline, LEAST($2::timestamptz, hard_deadline)),
		    tunnel_seen_at = CASE WHEN $3::boolean THEN $4::timestamptz ELSE tunnel_seen_at END
		WHERE pod_name = $1 AND `+activeMachine+`
		RETURNING `+machineColumns, podName, until, touchTunnel, now)
}

func (d *pgMCPDB) MarkReady(ctx context.Context, podName string, now time.Time) (MCPMachine, error) {
	return d.updateMachine(ctx, `
		UPDATE mcp_machines
		SET status = 'ready',
		    ready_at = COALESCE(ready_at, $2::timestamptz),
		    tunnel_seen_at = $2::timestamptz
		WHERE pod_name = $1 AND `+activeMachine+`
		RETURNING `+machineColumns, podName, now)
}

func (d *pgMCPDB) FinishMachine(ctx context.Context, podName string, status MCPMachineStatus, reason MCPFinishReason, now time.Time) (MCPMachine, error) {
	if status.Active() {
		return MCPMachine{}, fmt.Errorf("FinishMachine: %q is not a terminal status", status)
	}
	return d.updateMachine(ctx, `
		UPDATE mcp_machines
		SET status = $2::text::mcp_machine_status_enum,
		    finish_reason = $3::text,
		    finished_at = $4::timestamptz
		WHERE pod_name = $1 AND `+activeMachine+`
		RETURNING `+machineColumns, podName, string(status), string(reason), now)
}

func (d *pgMCPDB) SetMachineNode(ctx context.Context, podName, node string) error {
	_, err := d.q(ctx).Exec(ctx, `
		UPDATE mcp_machines SET k8s_node = $2::text
		WHERE pod_name = $1 AND k8s_node IS DISTINCT FROM $2::text
	`, podName, node)
	return err
}

func (d *pgMCPDB) LookupKeys(ctx context.Context, fingerprints []string) (map[string]MCPKeyBinding, error) {
	rows, err := d.q(ctx).Query(ctx, `
		SELECT pod_name, agent_key_fp, pod_key_fp FROM mcp_machines
		WHERE `+activeMachine+`
		  AND (agent_key_fp = ANY($1::text[]) OR pod_key_fp = ANY($1::text[]))
	`, fingerprints)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	want := make(map[string]bool, len(fingerprints))
	for _, fp := range fingerprints {
		want[fp] = true
	}
	out := map[string]MCPKeyBinding{}
	for rows.Next() {
		var podName, agentFP, podFP string
		if err := rows.Scan(&podName, &agentFP, &podFP); err != nil {
			return nil, err
		}
		if want[agentFP] {
			out[agentFP] = MCPKeyBinding{Role: MCPKeyRoleAgent, PodName: podName}
		}
		if want[podFP] {
			out[podFP] = MCPKeyBinding{Role: MCPKeyRolePod, PodName: podName}
		}
	}
	return out, rows.Err()
}

func (d *pgMCPDB) WithClaimedMachines(ctx context.Context, fn func(ctx context.Context, machines []MCPMachine) error) error {
	tx, err := d.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(context.Background())
	machines, err := collectMachines(tx.Query(ctx,
		`SELECT `+machineColumns+` FROM mcp_machines WHERE `+activeMachine+` FOR UPDATE SKIP LOCKED`))
	if err != nil {
		return err
	}
	if err := fn(withTx(ctx, tx), machines); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

var _ MCPDB = (*pgMCPDB)(nil)

// ProvisionMCPRunner creates an MCP runner pod from the shared shape plus the
// pod env and secret volume, then its Secret owner-referenced to the pod so
// Kubernetes deletes both together. The pod waits in ContainerCreating until
// the Secret exists.
func (k *K8sClient) ProvisionMCPRunner(ctx context.Context, spec MCPRunnerSpec) error {
	if !spec.Selector.Valid() {
		return ErrEmptySelector
	}
	deadline := max(int64(math.Ceil(time.Until(spec.HardDeadline).Seconds())), 1)
	pod := newRunnerPod(spec.RunnerSpec, runnerPodOptions{
		Workload: WorkloadMCP,
		Env: []corev1.EnvVar{
			{Name: "RISE_RISCV_RUNNER_POD_NAME", ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
			}},
			{Name: "RISE_RISCV_RUNNER_JB_ADDR", Value: spec.JBAddr},
			{Name: "RISE_RISCV_RUNNER_AS_URL", Value: spec.ASURL},
			{Name: "RISE_RISCV_RUNNER_SECRET_DIR", Value: MCPSecretDir},
		},
		ActiveDeadlineSeconds:         deadline,
		TerminationGracePeriodSeconds: ptr.To(int64(10)),
		Volumes: []corev1.Volume{{
			Name: "secret",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  spec.Name,
				DefaultMode: ptr.To(int32(0o400)),
			}},
		}},
		VolumeMounts: []corev1.VolumeMount{{Name: "secret", MountPath: MCPSecretDir, ReadOnly: true}},
	})
	created, err := k.createRunnerPod(ctx, pod)
	if err != nil {
		return err
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:   spec.Name,
			Labels: map[string]string{"app": "rise-riscv-runner", LabelWorkload: WorkloadMCP},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "Pod",
				Name:       created.Name,
				UID:        created.UID,
			}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: spec.Secret,
	}
	if _, err := k.cs.CoreV1().Secrets(k.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		if derr := k.DeletePod(context.WithoutCancel(ctx), spec.Name); derr != nil {
			return fmt.Errorf("create secret: %w (and delete pod: %v)", err, derr)
		}
		return fmt.Errorf("create secret: %w", err)
	}
	return nil
}
