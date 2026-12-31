// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// MCPMachineStatus matches machine_status_enum.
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

// MCPFinishReason is stored verbatim in the machines.finish_reason column.
type MCPFinishReason string

const (
	MCPFinishReleased     MCPFinishReason = "released"
	MCPFinishLeaseExpired MCPFinishReason = "lease_expired"
	MCPFinishMaxLifetime  MCPFinishReason = "max_lifetime"
	MCPFinishPodFailed    MCPFinishReason = "pod_failed"
	MCPFinishNoCapacity   MCPFinishReason = "no_capacity"
	MCPFinishQuota        MCPFinishReason = "quota_exceeded"
)

// MCPUserConfig is what a token may allocate: how many machines, for how
// long, and on which boards.
type MCPUserConfig struct {
	// UserID is the ID of a GitHub user, or of an organization for its
	// workflow runs. 0 is the entry of every one of them.
	UserID int64
	// MaxMachines and MaxLifetime fall back to the entry of every user when zero.
	MaxMachines int
	MaxLifetime time.Duration
	// Boards come on top of those of the entry of every user.
	Boards []NodeSelector
}

// MCPUserConfigs is the one table of who may allocate what. A board appears
// in list_configs under its Board name, which is part of the public MCP
// contract: two selectors of one board cannot both be listed, and renaming a
// board breaks clients.
var MCPUserConfigs = []MCPUserConfig{
	{
		UserID:      LuhenryUserID,
		MaxMachines: 5,
		MaxLifetime: 24 * time.Hour,
		Boards: []NodeSelector{
			{Board: BoardSpacemitK3, Provider: ProviderRISE},
			{Board: BoardSpacemitK3, Provider: ProviderISCAS},
			{Board: BoardSpacemitK1, Provider: ProviderISCAS},
		},
	},
	{
		// Workflow runs of github.com/riseproject-dev.
		UserID:      RiseprojectDevOrgID,
		MaxMachines: 8,
		MaxLifetime: 6 * time.Hour,
		Boards: []NodeSelector{
			{Board: BoardSpacemitK1, Provider: ProviderISCAS},
		},
	},
	{
		// Every user.
		MaxMachines: 1,
		MaxLifetime: 4 * time.Hour,
		Boards: []NodeSelector{
			{Board: BoardScalewayEMRV1, Provider: ProviderScaleway},
		},
	},
}

// MCPUserConfigFor resolves one GitHub user's quota and boards: their own
// entry, completed by the entry of every user.
func MCPUserConfigFor(configs []MCPUserConfig, userID int64) MCPUserConfig {
	find := func(id int64) MCPUserConfig {
		i := slices.IndexFunc(configs, func(c MCPUserConfig) bool { return c.UserID == id })
		if i < 0 {
			return MCPUserConfig{}
		}
		return configs[i]
	}
	out := find(0)
	out.UserID = userID
	if userID == 0 {
		return out
	}
	own := find(userID)
	if own.MaxMachines != 0 {
		out.MaxMachines = own.MaxMachines
	}
	if own.MaxLifetime != 0 {
		out.MaxLifetime = own.MaxLifetime
	}
	out.Boards = mcpAppendBoards(slices.Clone(out.Boards), own.Boards)
	return out
}

// MCPBoards lists every board of the table once, those of every user first.
func MCPBoards(configs []MCPUserConfig) []NodeSelector {
	out := slices.Clone(MCPUserConfigFor(configs, 0).Boards)
	for _, c := range configs {
		out = mcpAppendBoards(out, c.Boards)
	}
	return out
}

func mcpAppendBoards(dst, boards []NodeSelector) []NodeSelector {
	for _, b := range boards {
		if !slices.Contains(dst, b) {
			dst = append(dst, b)
		}
	}
	return dst
}

// MCPMachineConfig is a board as agents see it in list_configs and allocate.
type MCPMachineConfig struct {
	Name     string
	Selector NodeSelector
}

// The provider is in the name: two providers can offer the same board.
func MCPMachineConfigFor(sel NodeSelector) MCPMachineConfig {
	return MCPMachineConfig{Name: sel.Provider + "/" + sel.Board, Selector: sel}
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

// MCPToken is one row of the tokens table.
type MCPToken struct {
	ID          string
	Description string
	Disabled    bool
	GitHubID    int64
}

// MCPOAuthClient is one row of the oauth_clients table: an agent that
// registered itself to sign users in.
type MCPOAuthClient struct {
	ID           string
	Name         string
	RedirectURIs []string
	CreatedAt    time.Time
}

// MCPOAuthRequest is one row of the oauth_requests table: a sign-in on its
// way from the agent through GitHub and the consent page back to the agent.
type MCPOAuthRequest struct {
	StateHash     []byte
	BrowserHash   []byte
	ClientID      string
	RedirectURI   string
	ClientState   string
	CodeChallenge string
	// TokenID and GitHubLogin are empty until GitHub has identified the user.
	TokenID     string
	GitHubLogin string
	ExpiresAt   time.Time
}

// MCPOAuthGrant is one row of the oauth_grants table: the access and refresh
// token an agent holds for a user.
type MCPOAuthGrant struct {
	TokenID          string
	ClientID         string
	AccessHash       []byte
	AccessExpiresAt  time.Time
	RefreshHash      []byte
	RefreshExpiresAt time.Time
}

// MCPMachine is one row of the machines table.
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
	attrs := []slog.Attr{
		slog.String("pod_name", m.PodName),
		slog.String("token_id", m.TokenID),
		slog.String("config", m.Config),
		slog.String("status", string(m.Status)),
	}
	if m.K8sNode != nil {
		attrs = append(attrs, slog.String("node", *m.K8sNode))
	}
	return slog.GroupValue(attrs...)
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
	// holds maxMachines active machines.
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

// MCPSchema is the schema holding the MCP tables next to a CI schema, in the
// same database under the same credentials.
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
}

// OpenMCPDB creates a pool on the CI database with the MCP schema as the
// search_path, without the CI LISTEN connection.
func OpenMCPDB(ctx context.Context, cfg Config) (MCPDB, error) {
	pool, err := openPool(ctx, cfg, MCPSchema(cfg.PostgresSchema))
	if err != nil {
		return nil, err
	}
	return &pgMCPDB{pool: pool}, nil
}

func (d *pgMCPDB) Close() { d.pool.Close() }

func (d *pgMCPDB) q(ctx context.Context) queryer { return queryerFor(ctx, d.pool) }

// The keys are NULL on a refusal.
const machineColumns = `pod_name, token_id, config, status::text, COALESCE(agent_key_fp, ''), COALESCE(agent_public_key, ''),
	COALESCE(pod_key_fp, ''), pod_token_hash, COALESCE(host_public_key, ''), k8s_node, created_at, ready_at,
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

const mcpTokenDescriptionPrefix = "GitHub user "

const tokenColumns = `t.id, t.description, t.disabled, t.github_id`

func scanToken(row pgx.Row, extra ...any) (MCPToken, bool, error) {
	var t MCPToken
	err := row.Scan(append([]any{&t.ID, &t.Description, &t.Disabled, &t.GitHubID}, extra...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return MCPToken{}, false, nil
	}
	return t, err == nil, err
}

// The description follows the login, which a user can change.
func (d *pgMCPDB) EnsureGitHubToken(ctx context.Context, githubID int64, login string) (MCPToken, error) {
	t, _, err := scanToken(d.q(ctx).QueryRow(ctx, `
		INSERT INTO tokens AS t (id, github_id, description) VALUES ($1, $2, $3)
		ON CONFLICT (github_id) DO UPDATE SET description = EXCLUDED.description
		RETURNING `+tokenColumns,
		"gh-"+strconv.FormatInt(githubID, 10), githubID, mcpTokenDescriptionPrefix+login))
	return t, err
}

func (d *pgMCPDB) GetTokenByAccessHash(ctx context.Context, hash []byte) (MCPToken, time.Time, bool, error) {
	var expires time.Time
	t, ok, err := scanToken(d.q(ctx).QueryRow(ctx, `
		SELECT `+tokenColumns+`, g.access_expires_at
		FROM oauth_grants g JOIN tokens t ON t.id = g.token_id
		WHERE g.access_hash = $1
	`, hash), &expires)
	return t, expires, ok, err
}

func (d *pgMCPDB) InsertOAuthClient(ctx context.Context, c MCPOAuthClient) error {
	_, err := d.q(ctx).Exec(ctx, `
		INSERT INTO oauth_clients (id, name, redirect_uris, created_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (id) DO NOTHING
	`, c.ID, c.Name, c.RedirectURIs, c.CreatedAt)
	return err
}

func (d *pgMCPDB) GetOAuthClient(ctx context.Context, id string) (MCPOAuthClient, bool, error) {
	c := MCPOAuthClient{ID: id}
	err := d.q(ctx).QueryRow(ctx,
		`SELECT name, redirect_uris, created_at FROM oauth_clients WHERE id = $1`, id).
		Scan(&c.Name, &c.RedirectURIs, &c.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return MCPOAuthClient{}, false, nil
	}
	return c, err == nil, err
}

func (d *pgMCPDB) InsertOAuthRequest(ctx context.Context, r MCPOAuthRequest) error {
	_, err := d.q(ctx).Exec(ctx, `
		INSERT INTO oauth_requests (state_hash, browser_hash, client_id, redirect_uri, client_state,
		                            code_challenge, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, r.StateHash, r.BrowserHash, r.ClientID, r.RedirectURI, r.ClientState, r.CodeChallenge, r.ExpiresAt)
	return err
}

const oauthRequestColumns = `state_hash, browser_hash, client_id, redirect_uri, client_state,
	code_challenge, COALESCE(token_id, ''), COALESCE(github_login, ''), expires_at`

func scanOAuthRequest(row pgx.Row) (MCPOAuthRequest, bool, error) {
	var r MCPOAuthRequest
	err := row.Scan(&r.StateHash, &r.BrowserHash, &r.ClientID, &r.RedirectURI, &r.ClientState,
		&r.CodeChallenge, &r.TokenID, &r.GitHubLogin, &r.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return MCPOAuthRequest{}, false, nil
	}
	return r, err == nil, err
}

func (d *pgMCPDB) GetOAuthRequest(ctx context.Context, stateHash []byte, now time.Time) (MCPOAuthRequest, bool, error) {
	return scanOAuthRequest(d.q(ctx).QueryRow(ctx, `
		SELECT `+oauthRequestColumns+` FROM oauth_requests
		WHERE state_hash = $1 AND code_hash IS NULL AND expires_at > $2
	`, stateHash, now))
}

func (d *pgMCPDB) SetOAuthRequestUser(ctx context.Context, stateHash []byte, tokenID, githubLogin string, now time.Time) (bool, error) {
	tag, err := d.q(ctx).Exec(ctx, `
		UPDATE oauth_requests SET token_id = $2, github_login = $3
		WHERE state_hash = $1 AND token_id IS NULL AND expires_at > $4
	`, stateHash, tokenID, githubLogin, now)
	return err == nil && tag.RowsAffected() == 1, err
}

func (d *pgMCPDB) SetOAuthRequestCode(ctx context.Context, stateHash, codeHash []byte, expiresAt, now time.Time) (bool, error) {
	tag, err := d.q(ctx).Exec(ctx, `
		UPDATE oauth_requests SET code_hash = $2, expires_at = $3
		WHERE state_hash = $1 AND token_id IS NOT NULL AND code_hash IS NULL AND expires_at > $4
	`, stateHash, codeHash, expiresAt, now)
	return err == nil && tag.RowsAffected() == 1, err
}

func (d *pgMCPDB) DeleteOAuthRequest(ctx context.Context, stateHash []byte) error {
	_, err := d.q(ctx).Exec(ctx, `DELETE FROM oauth_requests WHERE state_hash = $1`, stateHash)
	return err
}

func (d *pgMCPDB) TakeOAuthRequestByCode(ctx context.Context, codeHash []byte, now time.Time) (MCPOAuthRequest, bool, error) {
	r, ok, err := scanOAuthRequest(d.q(ctx).QueryRow(ctx, `
		DELETE FROM oauth_requests WHERE code_hash = $1
		RETURNING `+oauthRequestColumns, codeHash))
	if ok && !r.ExpiresAt.After(now) {
		return MCPOAuthRequest{}, false, nil
	}
	return r, ok, err
}

func (d *pgMCPDB) InsertOAuthGrant(ctx context.Context, g MCPOAuthGrant, now time.Time) error {
	tag, err := d.q(ctx).Exec(ctx, `
		INSERT INTO oauth_grants (token_id, client_id, access_hash, access_expires_at,
		                          refresh_hash, refresh_expires_at, created_at)
		SELECT t.id, $2, $3, $4, $5, $6, $7 FROM tokens t WHERE t.id = $1 AND NOT t.disabled
	`, g.TokenID, g.ClientID, g.AccessHash, g.AccessExpiresAt, g.RefreshHash, g.RefreshExpiresAt, now)
	if err == nil && tag.RowsAffected() == 0 {
		return fmt.Errorf("token %q not found or disabled", g.TokenID)
	}
	return err
}

func (d *pgMCPDB) RotateOAuthGrant(ctx context.Context, refreshHash []byte, g MCPOAuthGrant, now time.Time) (bool, error) {
	tag, err := d.q(ctx).Exec(ctx, `
		UPDATE oauth_grants g
		SET access_hash = $3, access_expires_at = $4, refresh_hash = $5, refresh_expires_at = $6
		WHERE g.refresh_hash = $1 AND g.client_id = $2 AND g.refresh_expires_at > $7
		  AND EXISTS (SELECT 1 FROM tokens t WHERE t.id = g.token_id AND NOT t.disabled)
	`, refreshHash, g.ClientID, g.AccessHash, g.AccessExpiresAt, g.RefreshHash, g.RefreshExpiresAt, now)
	return err == nil && tag.RowsAffected() == 1, err
}

func (d *pgMCPDB) PruneOAuth(ctx context.Context, now, clientsBefore time.Time) error {
	if _, err := d.q(ctx).Exec(ctx, `DELETE FROM oauth_requests WHERE expires_at <= $1`, now); err != nil {
		return err
	}
	if _, err := d.q(ctx).Exec(ctx, `DELETE FROM oauth_grants WHERE refresh_expires_at <= $1`, now); err != nil {
		return err
	}
	_, err := d.q(ctx).Exec(ctx, `
		DELETE FROM oauth_clients c
		WHERE c.created_at < $1
		  AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = c.id)
		  AND NOT EXISTS (SELECT 1 FROM oauth_requests r WHERE r.client_id = c.id)
	`, clientsBefore)
	return err
}

func (d *pgMCPDB) CountActiveMachines(ctx context.Context, tokenID string) (int, error) {
	var n int
	err := d.q(ctx).QueryRow(ctx,
		`SELECT COUNT(*) FROM machines WHERE token_id = $1 AND `+activeMachine, tokenID).Scan(&n)
	return n, err
}

func (d *pgMCPDB) InsertMachine(ctx context.Context, m MCPMachine, maxMachines int) error {
	tx, err := d.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(context.Background())

	// The row lock serializes allocations per token, so two concurrent
	// allocate calls cannot both pass the quota check.
	var locked string
	err = tx.QueryRow(ctx, `SELECT id FROM tokens WHERE id = $1 AND NOT disabled FOR UPDATE`,
		m.TokenID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("token %q not found or disabled", m.TokenID)
	}
	if err != nil {
		return err
	}
	var active int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM machines WHERE token_id = $1 AND `+activeMachine,
		m.TokenID).Scan(&active); err != nil {
		return err
	}
	if active >= maxMachines {
		return ErrMCPQuotaExceeded
	}

	tag, err := tx.Exec(ctx, `
		INSERT INTO machines (pod_name, token_id, config, status, agent_key_fp, agent_public_key,
		                          pod_key_fp, pod_token_hash, host_public_key, created_at,
		                          lease_deadline, hard_deadline)
		VALUES ($1, $2, $3, 'provisioning', $4, $5, $6, $7, $8, $9, $10, $11)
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

func (d *pgMCPDB) InsertRefusal(ctx context.Context, podName, tokenID, config string, reason MCPFinishReason, now time.Time) error {
	_, err := d.q(ctx).Exec(ctx, `
		INSERT INTO machines (pod_name, token_id, config, status, created_at, lease_deadline,
		                      hard_deadline, finished_at, finish_reason)
		VALUES ($1, $2, $3, 'failed', $4, $4, $4, $4, $5)
	`, podName, tokenID, config, now, string(reason))
	return err
}

func (d *pgMCPDB) PruneRefusals(ctx context.Context, before time.Time) error {
	_, err := d.q(ctx).Exec(ctx, `
		DELETE FROM machines WHERE status = 'failed' AND agent_key_fp IS NULL AND created_at < $1
	`, before)
	return err
}

func (d *pgMCPDB) GetMachine(ctx context.Context, podName string) (MCPMachine, bool, error) {
	m, err := scanMachine(d.q(ctx).QueryRow(ctx,
		`SELECT `+machineColumns+` FROM machines WHERE pod_name = $1`, podName))
	if errors.Is(err, pgx.ErrNoRows) {
		return MCPMachine{}, false, nil
	}
	return m, err == nil, err
}

func (d *pgMCPDB) GetMachineByPodTokenHash(ctx context.Context, hash []byte) (MCPMachine, bool, error) {
	m, err := scanMachine(d.q(ctx).QueryRow(ctx,
		`SELECT `+machineColumns+` FROM machines WHERE pod_token_hash = $1`, hash))
	if errors.Is(err, pgx.ErrNoRows) {
		return MCPMachine{}, false, nil
	}
	return m, err == nil, err
}

func (d *pgMCPDB) ListActiveMachines(ctx context.Context, tokenID string) ([]MCPMachine, error) {
	return collectMachines(d.q(ctx).Query(ctx,
		`SELECT `+machineColumns+` FROM machines WHERE token_id = $1 AND `+activeMachine+
			` ORDER BY created_at`, tokenID))
}

func (d *pgMCPDB) ListActivePodNames(ctx context.Context) (map[string]bool, error) {
	rows, err := d.q(ctx).Query(ctx, `SELECT pod_name FROM machines WHERE `+activeMachine)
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
		UPDATE machines
		SET lease_deadline = GREATEST(lease_deadline, LEAST($2::timestamptz, hard_deadline)),
		    tunnel_seen_at = CASE WHEN $3::boolean THEN $4::timestamptz ELSE tunnel_seen_at END
		WHERE pod_name = $1 AND `+activeMachine+`
		RETURNING `+machineColumns, podName, until, touchTunnel, now)
}

func (d *pgMCPDB) MarkReady(ctx context.Context, podName string, now time.Time) (MCPMachine, error) {
	return d.updateMachine(ctx, `
		UPDATE machines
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
		UPDATE machines
		SET status = $2::text::machine_status_enum,
		    finish_reason = $3::text,
		    finished_at = $4::timestamptz
		WHERE pod_name = $1 AND `+activeMachine+`
		RETURNING `+machineColumns, podName, string(status), string(reason), now)
}

func (d *pgMCPDB) SetMachineNode(ctx context.Context, podName, node string) error {
	_, err := d.q(ctx).Exec(ctx, `
		UPDATE machines SET k8s_node = $2::text
		WHERE pod_name = $1 AND k8s_node IS DISTINCT FROM $2::text
	`, podName, node)
	return err
}

func (d *pgMCPDB) LookupKeys(ctx context.Context, fingerprints []string) (map[string]MCPKeyBinding, error) {
	rows, err := d.q(ctx).Query(ctx, `
		SELECT pod_name, agent_key_fp, pod_key_fp FROM machines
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
		`SELECT `+machineColumns+` FROM machines WHERE `+activeMachine+` FOR UPDATE SKIP LOCKED`))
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
