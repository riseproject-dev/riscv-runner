// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// This file holds what only the dashboard uses.

// LoadDashboardConfig reads the dashboard configuration, like LoadGHFEConfig.
func LoadDashboardConfig(getenv func(string) string) (Config, error) {
	env := NewEnv(getenv)
	cfg := LoadConfig(env)
	cfg.LoadKube(env)
	if err := env.Err(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// DashboardMachine is an MCP machine as the public pages show it. It must
// never carry a key, a fingerprint or a token ID.
type DashboardMachine struct {
	PodName       string       `json:"pod_name"`
	EntityID      int64        `json:"entity_id"`
	EntityName    string       `json:"entity_name"`
	K8sSelector   NodeSelector `json:"k8s_selector"`
	K8sNode       *string      `json:"k8s_node"`
	Status        string       `json:"status"`
	CreatedAt     time.Time    `json:"created_at"`
	ReadyAt       *time.Time   `json:"ready_at"`
	LastTrafficAt *time.Time   `json:"last_traffic_at"`
	LeaseDeadline time.Time    `json:"lease_deadline"`
	HardDeadline  time.Time    `json:"hard_deadline"`
	FinishedAt    *time.Time   `json:"finished_at,omitempty"`
}

// NodeRun is one CI worker or MCP machine that ran on a node.
type NodeRun struct {
	Workload   string     `json:"workload"`
	PodName    string     `json:"pod_name"`
	EntityID   int64      `json:"entity_id"`
	EntityName string     `json:"entity_name"`
	Status     string     `json:"status"`
	Reason     *string    `json:"reason"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at"`
	EndedAt    *time.Time `json:"ended_at"`
}

// pgDashboardDB reads the CI tables through pgCIDB's queries. The two schemas
// share no table name, so one search_path reaches both.
type pgDashboardDB struct {
	*pgCIDB
}

func OpenDashboardDB(ctx context.Context, cfg Config) (DashboardDB, error) {
	pool, err := openPool(ctx, cfg, cfg.PostgresSchema, MCPSchema(cfg.PostgresSchema))
	if err != nil {
		return nil, err
	}
	return &pgDashboardDB{&pgCIDB{pool: pool, schema: cfg.PostgresSchema}}, nil
}

const selectDashboardMachines = `
	SELECT m.pod_name, t.github_id, t.description, m.config, m.k8s_node, m.status::text, m.created_at,
	       m.ready_at, m.tunnel_seen_at, m.lease_deadline, m.hard_deadline, m.finished_at
	FROM machines m JOIN tokens t ON t.id = m.token_id `

func collectDashboardMachines(rows pgx.Rows, err error) ([]DashboardMachine, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DashboardMachine{}
	for rows.Next() {
		var m DashboardMachine
		var description, config string
		if err := rows.Scan(&m.PodName, &m.EntityID, &description, &config, &m.K8sNode, &m.Status, &m.CreatedAt,
			&m.ReadyAt, &m.LastTrafficAt, &m.LeaseDeadline, &m.HardDeadline, &m.FinishedAt); err != nil {
			return nil, err
		}
		m.EntityName = strings.TrimPrefix(description, mcpTokenDescriptionPrefix)
		m.K8sSelector = mcpConfigSelector(config)
		out = append(out, m)
	}
	return out, rows.Err()
}

// mcpConfigSelector reverses MCPMachineConfigFor. Old rows name the board only.
func mcpConfigSelector(config string) NodeSelector {
	provider, board, ok := strings.Cut(config, "/")
	if !ok {
		return NodeSelector{Board: config}
	}
	return NodeSelector{Board: board, Provider: provider}
}

func (d *pgDashboardDB) GetActiveMachines(ctx context.Context) ([]DashboardMachine, error) {
	return collectDashboardMachines(d.q(ctx).Query(ctx, selectDashboardMachines+
		`WHERE m.status IN ('provisioning', 'ready') ORDER BY m.created_at`))
}

func (d *pgDashboardDB) GetMachinesByPods(ctx context.Context, podNames []string) ([]DashboardMachine, error) {
	return collectDashboardMachines(d.q(ctx).Query(ctx, selectDashboardMachines+
		`WHERE m.pod_name = ANY($1::text[])`, podNames))
}

func (d *pgDashboardDB) GetJobsByPods(ctx context.Context, podNames []string) ([]Job, error) {
	rows, err := d.q(ctx).Query(ctx, `SELECT job_id, status, failure_info, provider, entity_id, entity_name,
			entity_type, repo_full_name, installation_id, job_labels, k8s_selector,
			k8s_image, k8s_pod, html_url, created_at, updated_at,
			job_name, job_conclusion, job_created_at, job_started_at, job_completed_at FROM jobs
		WHERE k8s_pod = ANY($1::text[]) ORDER BY created_at`, podNames)
	if err != nil {
		return nil, err
	}
	return d.scanJobs(rows)
}

func (d *pgDashboardDB) GetWorkersByPods(ctx context.Context, podNames []string) ([]Worker, error) {
	rows, err := d.q(ctx).Query(ctx, `SELECT pod_name, provider, entity_id, entity_name, entity_type,
			installation_id, repo_full_name, job_labels, k8s_selector, k8s_image, k8s_node,
			status, failure_info, created_at, running_at, completed_at, updated_at FROM workers
		WHERE pod_name = ANY($1::text[])`, podNames)
	if err != nil {
		return nil, err
	}
	return d.scanWorkers(rows)
}

func (d *pgDashboardDB) GetNodeRuns(ctx context.Context, node string, since time.Time, limit int) ([]NodeRun, error) {
	rows, err := d.q(ctx).Query(ctx, `
		(SELECT '`+WorkloadCI+`', pod_name, entity_id, entity_name, status::text, failure_info->>'reason',
		        created_at, running_at, completed_at
		 FROM workers WHERE k8s_node = $1 AND created_at >= $2 ORDER BY created_at DESC LIMIT $3)
		UNION ALL
		(SELECT '`+WorkloadMCP+`', m.pod_name, t.github_id, t.description, m.status::text, m.finish_reason,
		        m.created_at, m.ready_at, m.finished_at
		 FROM machines m JOIN tokens t ON t.id = m.token_id
		 WHERE m.k8s_node = $1 AND m.created_at >= $2 ORDER BY m.created_at DESC LIMIT $3)
		ORDER BY created_at DESC LIMIT $3
	`, node, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NodeRun{}
	for rows.Next() {
		var r NodeRun
		if err := rows.Scan(&r.Workload, &r.PodName, &r.EntityID, &r.EntityName, &r.Status, &r.Reason,
			&r.CreatedAt, &r.StartedAt, &r.EndedAt); err != nil {
			return nil, err
		}
		if r.Workload == WorkloadMCP {
			r.EntityName = strings.TrimPrefix(r.EntityName, mcpTokenDescriptionPrefix)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

var _ DashboardDB = (*pgDashboardDB)(nil)
