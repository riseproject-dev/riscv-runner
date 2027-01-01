// SPDX-License-Identifier: MIT

package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v4"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestParseEntityType(t *testing.T) {
	cases := []struct {
		in      string
		want    EntityType
		wantErr bool
	}{
		{"Organization", EntityOrganization, false},
		{"User", EntityUser, false},
		{"", "", true},
		{"organization", "", true},
		{"Bot", "", true},
	}
	for _, c := range cases {
		got, err := ParseEntityType(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("%q: expected error", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: unexpected err %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("%q: got %v want %v", c.in, got, c.want)
		}
	}
}

func TestEntity_LogValue(t *testing.T) {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, nil)
	slog.New(h).Info("hi", "entity", Entity{Type: EntityOrganization, Name: "acme", ID: 42})
	s := buf.String()
	if !strings.Contains(s, "entity.type=Organization") {
		t.Errorf("type missing: %q", s)
	}
	if !strings.Contains(s, "entity.name=acme") {
		t.Errorf("name missing: %q", s)
	}
	if !strings.Contains(s, "entity.id=42") {
		t.Errorf("id missing: %q", s)
	}
}

func TestJob_Entity(t *testing.T) {
	j := Job{EntityID: 7, EntityName: "acme", EntityType: "Organization"}
	e := j.Entity()
	if e.ID != 7 || e.Name != "acme" || e.Type != EntityOrganization {
		t.Errorf("got %+v", e)
	}
}

func TestWorker_Entity(t *testing.T) {
	w := Worker{EntityID: 9, EntityName: "luhenry", EntityType: "User"}
	e := w.Entity()
	if e.ID != 9 || e.Name != "luhenry" || e.Type != EntityUser {
		t.Errorf("got %+v", e)
	}
}

func TestGitHubAPIError_Error(t *testing.T) {
	e := &GitHubAPIError{StatusCode: 404, Message: "Not Found"}
	if e.Error() != "Not Found" {
		t.Errorf("got %q", e.Error())
	}
}

func TestAgeSeconds(t *testing.T) {
	// nil pointer → +Inf-ish
	if got := AgeSeconds(nil); got < 1e100 {
		t.Errorf("nil should be huge, got %v", got)
	}

	t0 := time.Now().Add(-30 * time.Second)
	got := AgeSeconds(&t0)
	if math.Abs(got-30) > 5 {
		t.Errorf("expected ~30, got %v", got)
	}
}

func ghfeEnv() map[string]string {
	return map[string]string{
		"PROD_URL":                   "https://prod",
		"STAGING_URL":                "https://stg",
		"POSTGRES_URL":               "postgres://x",
		"TRACE_API_SECRET":           "tsec",
		"GHAPP_WEBHOOK_SECRET":       "old\nwsec\n",
		"GHAPP_ORG_PRIVATE_KEY":      "okey",
		"GHAPP_PERSONAL_PRIVATE_KEY": "pkey",
	}
}

func TestLoadGHFEConfig_Prod(t *testing.T) {
	env := ghfeEnv()
	env["PROD"] = "true"
	env["LOGLEVEL"] = "DEBUG"
	cfg, err := LoadGHFEConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !cfg.Prod || cfg.PostgresSchema != "prod" {
		t.Errorf("prod path off: %+v", cfg)
	}
	if p := cfg.PodPrefix(WorkloadCI); p != "riscv-runner-ci-" {
		t.Errorf("runner prefix: %q", p)
	}
	if !strings.Contains(cfg.ImageUbuntu24, "/ci/ubuntu-24.04:prod") {
		t.Errorf("image24: %q", cfg.ImageUbuntu24)
	}
	if !strings.Contains(cfg.ImageUbuntu26, "/ci/ubuntu-26.04:prod") {
		t.Errorf("image26: %q", cfg.ImageUbuntu26)
	}
	if cfg.LogLevel != "DEBUG" {
		t.Errorf("loglevel: %q", cfg.LogLevel)
	}
	if !slices.Equal(cfg.WebhookSecrets, []string{"old", "wsec"}) || !slices.Equal(cfg.TraceSecrets, []string{"tsec"}) {
		t.Errorf("secrets: %q %q", cfg.WebhookSecrets, cfg.TraceSecrets)
	}
}

func TestLoadGHFEConfig_StagingDefaults(t *testing.T) {
	env := ghfeEnv()
	cfg, err := LoadGHFEConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if cfg.Prod || cfg.PostgresSchema != "staging" {
		t.Errorf("expected staging: %+v", cfg)
	}
	if p := cfg.PodPrefix(WorkloadCI); p != "riscv-runner-ci-staging-" {
		t.Errorf("staging prefix: %q", p)
	}
	if cfg.LogLevel != "INFO" {
		t.Errorf("default loglevel should be INFO: %q", cfg.LogLevel)
	}
	if !strings.Contains(cfg.ImageUbuntu24, "/ci/ubuntu-24.04:staging") {
		t.Errorf("staging image24: %q", cfg.ImageUbuntu24)
	}
}

// Each binary must fail on the secrets it uses, and only on those.
func TestLoadCIConfig_MissingListed(t *testing.T) {
	none := func(string) string { return "" }
	shared := []string{"POSTGRES_URL", "GHAPP_ORG_PRIVATE_KEY", "GHAPP_PERSONAL_PRIVATE_KEY"}
	ghfeOnly := []string{"PROD_URL", "STAGING_URL", "TRACE_API_SECRET", "GHAPP_WEBHOOK_SECRET"}
	schedulerOnly := []string{"K8S_KUBECONFIG"}

	check := func(name string, err error, want, unwanted []string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error", name)
		}
		for _, k := range want {
			if !strings.Contains(err.Error(), k) {
				t.Errorf("%s: missing %q not mentioned: %v", name, k, err)
			}
		}
		for _, k := range unwanted {
			if strings.Contains(err.Error(), k) {
				t.Errorf("%s: %q should not be required: %v", name, k, err)
			}
		}
	}
	cfg, err := LoadGHFEConfig(none)
	check("ghfe", err, append(shared, ghfeOnly...), schedulerOnly)
	if cfg.PostgresSchema != "" {
		t.Errorf("cfg should be zero: %+v", cfg)
	}
	_, err = LoadSchedulerConfig(none)
	check("scheduler", err, append(shared, schedulerOnly...), ghfeOnly)
}

func TestLoadSchedulerConfig(t *testing.T) {
	env := map[string]string{
		"POSTGRES_URL":               "postgres://x",
		"K8S_KUBECONFIG":             "kube: yaml",
		"GHAPP_ORG_PRIVATE_KEY":      "okey",
		"GHAPP_PERSONAL_PRIVATE_KEY": "pkey",
	}
	cfg, err := LoadSchedulerConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if cfg.K8sKubeYAML != "kube: yaml" || cfg.GHAppOrgKey != "okey" || cfg.RunnerGroup == "" {
		t.Errorf("cfg = %+v", cfg)
	}
}

// newMockDB returns a pgCIDB wired to a pgxmock pool with regex query matching.
// Tests register expectations on the returned mock and call methods on pgCIDB.
func newMockDB(t *testing.T) (*pgCIDB, pgxmock.PgxPoolIface) {
	t.Helper()
	mock, err := pgxmock.NewPool(pgxmock.QueryMatcherOption(pgxmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(mock.Close)
	return &pgCIDB{pool: mock, schema: "staging"}, mock
}

// anyN returns n pgxmock.AnyArg() placeholders for tests that don't care
// about the literal arg values.
func anyN(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = pgxmock.AnyArg()
	}
	return out
}

// jobScanRow returns one row's worth of jobColumns-shaped values for ScanJobs.
func jobScanRow() []any {
	return []any{
		int64(1), "pending", []byte(`{}`), "github", int64(99), "acme",
		"Organization", "acme/r", int64(7), []byte(`["x"]`),
		[]byte(`{"riseproject.dev/board":"scaleway-em-rv1","riseproject.dev/provider":"scaleway"}`),
		"img", nil, nil, time.Now(), time.Now(),
		nil, nil, nil, nil, nil,
	}
}

func workerScanRow(name string, status string) []any {
	return []any{
		name, "github", int64(99), "acme", "Organization", int64(7), nil,
		[]byte(`["x"]`),
		[]byte(`{"riseproject.dev/board":"scaleway-em-rv1","riseproject.dev/provider":"scaleway"}`),
		"img", nil, status, nil,
		time.Now(), nil, nil, time.Now(),
	}
}

func jobColumns() []string {
	return []string{"job_id", "status", "failure_info", "provider", "entity_id",
		"entity_name", "entity_type", "repo_full_name", "installation_id",
		"job_labels", "k8s_selector", "k8s_image", "k8s_pod", "html_url",
		"created_at", "updated_at",
		"job_name", "job_conclusion", "job_created_at", "job_started_at", "job_completed_at"}
}

func workerColumns() []string {
	return []string{"pod_name", "provider", "entity_id", "entity_name", "entity_type",
		"installation_id", "repo_full_name", "job_labels", "k8s_selector", "k8s_image", "k8s_node",
		"status", "failure_info", "created_at", "running_at", "completed_at", "updated_at"}
}

func TestAddJob_InsertedAndNotifies(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectExec(`INSERT INTO jobs`).WithArgs(anyN(14)...).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	mock.ExpectExec(`NOTIFY staging_queue_event`).WithArgs(pgxmock.AnyArg()).
		WillReturnResult(pgxmock.NewResult("NOTIFY", 0))

	got, err := db.AddJob(context.Background(), GHJob{ID: 1},
		Entity{Type: EntityOrganization, Name: "acme", ID: 99},
		"github", "acme/r", 7, NodeSelector{Board: BoardScalewayEMRV1, Provider: ProviderScaleway}, "img", "", []string{"x"})
	if err != nil || !got {
		t.Fatalf("AddJob: got=%v err=%v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet: %v", err)
	}
}

func TestAddJob_DuplicateReturnsFalse(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectExec(`INSERT INTO jobs`).WithArgs(anyN(14)...).WillReturnResult(pgxmock.NewResult("INSERT", 0))
	got, err := db.AddJob(context.Background(), GHJob{ID: 1},
		Entity{Type: EntityUser}, "github", "", 0, NodeSelector{}, "", "", nil)
	if err != nil || got {
		t.Fatalf("AddJob duplicate: got=%v err=%v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet: %v", err)
	}
}

func TestAddJob_PropagatesError(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectExec(`INSERT INTO jobs`).WithArgs(anyN(14)...).WillReturnError(errors.New("dial"))
	_, err := db.AddJob(context.Background(), GHJob{ID: 1}, Entity{}, "", "", 0, NodeSelector{}, "", "", nil)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestMarkJobRunning_ReturnsPrevStatus(t *testing.T) {
	db, mock := newMockDB(t)
	prev := "pending"
	mock.ExpectQuery(`WITH prev AS .*UPDATE jobs.*status = 'running'`).
		WithArgs(int64(1), "runner-x", pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"prev_status"}).AddRow(&prev))
	prev, err := db.MarkJobRunning(context.Background(), GHJob{ID: 1, RunnerName: "runner-x"})
	if err != nil || prev != "pending" {
		t.Fatalf("prev=%q err=%v", prev, err)
	}
}

func TestMarkJobRunning_NoOpReadsCurrent(t *testing.T) {
	db, mock := newMockDB(t)
	cur := "completed"
	mock.ExpectQuery(`UPDATE jobs.*status = 'running'`).
		WithArgs(int64(2), "rn", pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"prev_status"}).AddRow((*string)(nil)))
	mock.ExpectQuery(`SELECT status::text FROM jobs WHERE job_id`).
		WithArgs(int64(2)).
		WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow(&cur))
	prev, err := db.MarkJobRunning(context.Background(), GHJob{ID: 2, RunnerName: "rn"})
	if err != nil || prev != "completed" {
		t.Fatalf("prev=%q err=%v", prev, err)
	}
}

func TestMarkJobRunning_NotFoundReturnsEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`UPDATE jobs.*status = 'running'`).
		WithArgs(int64(3), "", pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"prev_status"}).AddRow((*string)(nil)))
	mock.ExpectQuery(`SELECT status::text FROM jobs WHERE job_id`).
		WithArgs(int64(3)).
		WillReturnError(pgx.ErrNoRows)
	prev, err := db.MarkJobRunning(context.Background(), GHJob{ID: 3})
	if err != nil || prev != "" {
		t.Fatalf("prev=%q err=%v", prev, err)
	}
}

func TestMarkJobCompleted_AcceptsRunningOrPending(t *testing.T) {
	db, mock := newMockDB(t)
	prev := "running"
	mock.ExpectQuery(`UPDATE jobs.*status = 'completed'`).
		WithArgs(int64(1), "rn", pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"prev_status"}).AddRow(&prev))
	prev, err := db.MarkJobCompleted(context.Background(), GHJob{ID: 1, RunnerName: "rn"})
	if err != nil || prev != "running" {
		t.Fatalf("prev=%q err=%v", prev, err)
	}
}

func TestMarkJobFailed_RequiresNonNil(t *testing.T) {
	db, _ := newMockDB(t)
	_, err := db.MarkJobFailed(context.Background(), 1, nil)
	if err == nil {
		t.Fatal("expected error on nil FailureInfo")
	}
}

func TestMarkJobFailed_Success(t *testing.T) {
	db, mock := newMockDB(t)
	prev := "running"
	mock.ExpectQuery(`UPDATE jobs SET status = 'failed'`).
		WithArgs(int64(1), pgxmock.AnyArg()).
		WillReturnRows(pgxmock.NewRows([]string{"prev_status"}).AddRow(&prev))
	prev, err := db.MarkJobFailed(context.Background(), 1, FailureInfoV2{Reason: ReasonPodFailed})
	if err != nil || prev != "running" {
		t.Fatalf("prev=%q err=%v", prev, err)
	}
}

func TestMarkJobFailed_NoMatchFallbackReadsCurrent(t *testing.T) {
	db, mock := newMockDB(t)
	// UPDATE matches nothing → first QueryRow returns nil-prev (no rows).
	mock.ExpectQuery(`UPDATE jobs SET status = 'failed'`).
		WithArgs(int64(1), pgxmock.AnyArg()).
		WillReturnError(pgx.ErrNoRows)
	cur := "completed"
	mock.ExpectQuery(`SELECT status::text FROM jobs WHERE job_id`).
		WithArgs(int64(1)).
		WillReturnRows(pgxmock.NewRows([]string{"status"}).AddRow(&cur))
	prev, err := db.MarkJobFailed(context.Background(), 1, FailureInfoV2{Reason: ReasonPodFailed})
	if err != nil || prev != "completed" {
		t.Fatalf("prev=%q err=%v", prev, err)
	}
}

func TestMarkJobFailed_NotFoundReturnsEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`UPDATE jobs SET status = 'failed'`).
		WithArgs(int64(99), pgxmock.AnyArg()).
		WillReturnError(pgx.ErrNoRows)
	mock.ExpectQuery(`SELECT status::text FROM jobs WHERE job_id`).
		WithArgs(int64(99)).
		WillReturnError(pgx.ErrNoRows)
	prev, err := db.MarkJobFailed(context.Background(), 99, FailureInfoV2{Reason: ReasonPodFailed})
	if err != nil || prev != "" {
		t.Fatalf("prev=%q err=%v", prev, err)
	}
}

func TestMarkJobFailed_UpdateErrorPropagates(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`UPDATE jobs SET status = 'failed'`).
		WithArgs(int64(1), pgxmock.AnyArg()).
		WillReturnError(errors.New("boom"))
	_, err := db.MarkJobFailed(context.Background(), 1, FailureInfoV2{Reason: ReasonPodFailed})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestJobExistsForPod(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT 1 FROM jobs WHERE k8s_pod`).
		WithArgs("pod-1").
		WillReturnRows(pgxmock.NewRows([]string{"x"}).AddRow(1))
	got, err := db.JobExistsForPod(context.Background(), "pod-1")
	if err != nil || !got {
		t.Fatalf("got=%v err=%v", got, err)
	}

	mock.ExpectQuery(`SELECT 1 FROM jobs WHERE k8s_pod`).
		WithArgs("nope").
		WillReturnError(pgx.ErrNoRows)
	got, err = db.JobExistsForPod(context.Background(), "nope")
	if err != nil || got {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

func TestGetActiveJobs(t *testing.T) {
	db, mock := newMockDB(t)
	rows := pgxmock.NewRows(jobColumns()).AddRow(jobScanRow()...)
	mock.ExpectQuery(`SELECT .* FROM jobs.*status = 'pending' OR status = 'running'`).WillReturnRows(rows)
	out, err := db.GetActiveJobs(context.Background())
	if err != nil || len(out) != 1 || out[0].JobID != 1 {
		t.Fatalf("got %+v err=%v", out, err)
	}
}

func TestGetPendingJobs(t *testing.T) {
	db, mock := newMockDB(t)
	rows := pgxmock.NewRows(jobColumns()).AddRow(jobScanRow()...)
	mock.ExpectQuery(`SELECT .* FROM jobs.*WHERE status = 'pending' ORDER BY created_at, job_id`).WillReturnRows(rows)
	out, err := db.GetPendingJobs(context.Background())
	if err != nil || len(out) != 1 {
		t.Fatalf("got %+v err=%v", out, err)
	}
}

func TestGetAllJobs_Paginated(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM jobs`).
		WillReturnRows(pgxmock.NewRows([]string{"c"}).AddRow(1))
	rows := pgxmock.NewRows(jobColumns()).AddRow(jobScanRow()...)
	mock.ExpectQuery(`SELECT .* FROM jobs.*LIMIT \$1 OFFSET \$2`).
		WithArgs(10, 0).WillReturnRows(rows)
	out, total, err := db.GetAllJobs(context.Background(), "", "", 0, 10)
	if err != nil || total != 1 || len(out) != 1 {
		t.Fatalf("got total=%d out=%+v err=%v", total, out, err)
	}
}

func TestGetAllJobs_WithDateFilter(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM jobs WHERE created_at >= \$1::timestamptz AND created_at < \$2::timestamptz`).
		WithArgs("2026-01-01", "2026-02-01").
		WillReturnRows(pgxmock.NewRows([]string{"c"}).AddRow(0))
	rows := pgxmock.NewRows(jobColumns())
	mock.ExpectQuery(`SELECT .* FROM jobs WHERE .*LIMIT \$3 OFFSET \$4`).
		WithArgs("2026-01-01", "2026-02-01", 50, 100).
		WillReturnRows(rows)
	_, total, err := db.GetAllJobs(context.Background(), "2026-01-01", "2026-02-01", 2, 50)
	if err != nil || total != 0 {
		t.Fatalf("total=%d err=%v", total, err)
	}
}

func TestGetWeeklyEntityUsage(t *testing.T) {
	db, mock := newMockDB(t)
	week := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	rows := pgxmock.NewRows([]string{"week", "entity_name", "total_duration_minutes", "job_count"}).
		AddRow(week, "acme", int64(42), int64(3)).
		AddRow(week, "riseproject-dev/riscv-runner", int64(84), int64(6))
	mock.ExpectQuery(`SELECT date_trunc\('week', job_completed_at\).*CASE WHEN entity_name = 'riseproject-dev'.*repo_full_name.*CASE WHEN status = 'completed'.*job_conclusion = 'cancelled'.*job_created_at = job_started_at.*job_completed_at BETWEEN job_started_at \+ interval '1 day'\s+AND job_started_at \+ interval '1 day 1 minute'.*THEN interval '0'.*FROM jobs`).WillReturnRows(rows)
	out, err := db.GetWeeklyEntityUsage(context.Background())
	if err != nil || len(out) != 2 {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if out[0].EntityName != "acme" || out[0].TotalDurationMinutes != 42 || out[0].JobCount != 3 {
		t.Fatalf("unexpected row: %+v", out[0])
	}
	if out[1].EntityName != "riseproject-dev/riscv-runner" || out[1].TotalDurationMinutes != 84 || out[1].JobCount != 6 {
		t.Fatalf("unexpected repository row: %+v", out[1])
	}
}

func TestGetPoolDemand(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT.*job_count.*worker_count`).
		WithArgs(int64(7), `["x"]`).
		WillReturnRows(pgxmock.NewRows([]string{"j", "w"}).AddRow(3, 1))
	j, w, err := db.GetPoolDemand(context.Background(), 7, []string{"x"})
	if err != nil || j != 3 || w != 1 {
		t.Fatalf("j=%d w=%d err=%v", j, w, err)
	}
}

func TestGetTotalWorkersForEntity(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM workers`).
		WithArgs(int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"c"}).AddRow(4))
	got, err := db.GetTotalWorkersForEntity(context.Background(), 7)
	if err != nil || got != 4 {
		t.Fatalf("got=%d err=%v", got, err)
	}
}

func TestAddWorker_DuplicateError(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectExec(`INSERT INTO workers`).WithArgs(anyN(10)...).
		WillReturnResult(pgxmock.NewResult("INSERT", 0))
	err := db.AddWorker(context.Background(), Worker{PodName: "p"}, nil)
	if !errors.Is(err, ErrDuplicatePodName) {
		t.Fatalf("expected ErrDuplicatePodName, got %v", err)
	}
}

func TestAddWorker_Success(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectExec(`INSERT INTO workers`).WithArgs(anyN(10)...).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	if err := db.AddWorker(context.Background(), Worker{PodName: "p"}, nil); err != nil {
		t.Fatalf("AddWorker: %v", err)
	}
}

func TestMarkWorkerRunning(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectExec(`UPDATE workers.*status = 'running'`).WithArgs(anyN(3)...).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	now := time.Now()
	if err := db.MarkWorkerRunning(context.Background(), "p", "node-1", &now); err != nil {
		t.Fatalf("MarkWorkerRunning: %v", err)
	}
}

func TestMarkWorkerCompleted(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectExec(`UPDATE workers.*status = 'completed'`).WithArgs(anyN(3)...).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	if err := db.MarkWorkerCompleted(context.Background(), "p", "node-1", nil); err != nil {
		t.Fatalf("MarkWorkerCompleted: %v", err)
	}
}

func TestMarkWorkerFailed_RequiresNonNil(t *testing.T) {
	db, _ := newMockDB(t)
	if err := db.MarkWorkerFailed(context.Background(), "p", "n", nil, nil); err == nil {
		t.Fatal("expected error on nil FailureInfo")
	}
}

func TestMarkWorkerFailed_Success(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectExec(`UPDATE workers.*status = 'failed'`).WithArgs(anyN(4)...).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	if err := db.MarkWorkerFailed(context.Background(), "p", "n",
		FailureInfoV2{Reason: ReasonPodFailed}, nil); err != nil {
		t.Fatalf("MarkWorkerFailed: %v", err)
	}
}

func TestMarkWorkerOrphaned(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectExec(`UPDATE workers\s+SET status = 'completed'`).WithArgs("p").
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))
	if err := db.MarkWorkerOrphaned(context.Background(), "p"); err != nil {
		t.Fatalf("MarkWorkerOrphaned: %v", err)
	}
}

func TestGetActiveJobsAndWorkers(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT .* FROM jobs`).
		WillReturnRows(pgxmock.NewRows(jobColumns()).AddRow(jobScanRow()...))
	mock.ExpectQuery(`SELECT .* FROM workers`).
		WillReturnRows(pgxmock.NewRows(workerColumns()).AddRow(workerScanRow("p", "pending")...))
	jobs, workers, err := db.GetActiveJobsAndWorkers(context.Background())
	if err != nil || len(jobs) != 1 || len(workers) != 1 {
		t.Fatalf("jobs=%d workers=%d err=%v", len(jobs), len(workers), err)
	}
}

func TestGetActiveWorkers(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT .* FROM workers`).
		WillReturnRows(pgxmock.NewRows(workerColumns()).AddRow(workerScanRow("p", "running")...))
	out, err := db.GetActiveWorkers(context.Background())
	if err != nil || len(out) != 1 {
		t.Fatalf("got %+v err=%v", out, err)
	}
}

func TestGetAllWorkers_Paginated(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM workers`).
		WillReturnRows(pgxmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectQuery(`SELECT .* FROM workers`).WithArgs(10, 0).
		WillReturnRows(pgxmock.NewRows(workerColumns()))
	_, total, err := db.GetAllWorkers(context.Background(), "", "", 0, 10)
	if err != nil || total != 0 {
		t.Fatalf("total=%d err=%v", total, err)
	}
}

func TestGetWorkersForReconcile(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT .* FROM workers\s+WHERE status IN`).
		WithArgs(3600.0).
		WillReturnRows(pgxmock.NewRows(workerColumns()).AddRow(workerScanRow("p", "running")...))
	out, err := db.GetWorkersForReconcile(context.Background(), time.Hour)
	if err != nil || len(out) != 1 {
		t.Fatalf("got %+v err=%v", out, err)
	}
}

func TestAddInstallationEvent(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`INSERT INTO installation_events`).WithArgs(anyN(9)...).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(99)))
	id, err := db.AddInstallationEvent(context.Background(),
		InstallationEvent{Source: "webhook", Event: "ping", Outcome: "ok"},
		[]byte(`{"zen":"hi"}`))
	if err != nil || id != 99 {
		t.Fatalf("id=%d err=%v", id, err)
	}
}

func TestAddInstallationEvent_DefaultEmptyPayload(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`INSERT INTO installation_events`).
		WithArgs("webhook", "x", "ok", (*int64)(nil), (*int64)(nil),
			(*string)(nil), (*int64)(nil), (*string)(nil), "{}").
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(1)))
	_, err := db.AddInstallationEvent(context.Background(),
		InstallationEvent{Source: "webhook", Event: "x", Outcome: "ok"}, nil)
	if err != nil {
		t.Fatalf("AddInstallationEvent: %v", err)
	}
}

func TestGetEventsByEntityID(t *testing.T) {
	db, mock := newMockDB(t)
	now := time.Now()
	jobIDStr, repo := "42", "acme/r"
	mock.ExpectQuery(`SELECT.*FROM installation_events.*WHERE entity_id`).
		WithArgs(int64(7)).
		WillReturnRows(pgxmock.NewRows([]string{"id", "source", "event", "outcome",
			"installation_id", "app_id", "entity_type", "entity_id", "entity_name",
			"received_at", "job_id", "repo_full_name"}).
			AddRow(int64(1), "webhook", "workflow_job.queued", "job_stored",
				(*int64)(nil), (*int64)(nil), (*string)(nil), (*int64)(nil), (*string)(nil),
				now, &jobIDStr, &repo))
	out, err := db.GetEventsByEntityID(context.Background(), 7)
	if err != nil || len(out) != 1 || *out[0].JobID != "42" {
		t.Fatalf("got %+v err=%v", out, err)
	}
}

func TestGetPayloadByID(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT payload FROM installation_events`).
		WithArgs(int64(5)).
		WillReturnRows(pgxmock.NewRows([]string{"payload"}).AddRow([]byte(`{"hi":1}`)))
	body, err := db.GetPayloadByID(context.Background(), 5)
	if err != nil || string(body) != `{"hi":1}` {
		t.Fatalf("got %s err=%v", body, err)
	}

	mock.ExpectQuery(`SELECT payload FROM installation_events`).
		WithArgs(int64(0)).WillReturnError(pgx.ErrNoRows)
	body, err = db.GetPayloadByID(context.Background(), 0)
	if err != nil || body != nil {
		t.Fatalf("got %s err=%v", body, err)
	}
}

func TestGetEntityIDForInstallation_FromEvents(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT entity_id FROM installation_events`).
		WithArgs(int64(11)).
		WillReturnRows(pgxmock.NewRows([]string{"entity_id"}).AddRow(int64(99)))
	id, ok, err := db.GetEntityIDForInstallation(context.Background(), 11)
	if err != nil || !ok || id != 99 {
		t.Fatalf("got id=%d ok=%v err=%v", id, ok, err)
	}
}

func TestGetEntityIDForInstallation_FallsBackToJobs(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT entity_id FROM installation_events`).
		WithArgs(int64(11)).
		WillReturnError(pgx.ErrNoRows)
	mock.ExpectQuery(`SELECT entity_id FROM jobs`).
		WithArgs(int64(11)).
		WillReturnRows(pgxmock.NewRows([]string{"entity_id"}).AddRow(int64(99)))
	id, ok, err := db.GetEntityIDForInstallation(context.Background(), 11)
	if err != nil || !ok || id != 99 {
		t.Fatalf("got id=%d ok=%v err=%v", id, ok, err)
	}
}

func TestGetEntityIDForInstallation_NotFound(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT entity_id FROM installation_events`).
		WithArgs(int64(0)).
		WillReturnError(pgx.ErrNoRows)
	mock.ExpectQuery(`SELECT entity_id FROM jobs`).
		WithArgs(int64(0)).
		WillReturnError(pgx.ErrNoRows)
	_, ok, err := db.GetEntityIDForInstallation(context.Background(), 0)
	if err != nil || ok {
		t.Fatalf("expected not found, got ok=%v err=%v", ok, err)
	}
}

func TestGetEntityIDForJob(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(`SELECT entity_id FROM jobs WHERE job_id`).
		WithArgs(int64(1)).
		WillReturnRows(pgxmock.NewRows([]string{"entity_id"}).AddRow(int64(7)))
	id, ok, err := db.GetEntityIDForJob(context.Background(), 1)
	if err != nil || !ok || id != 7 {
		t.Fatalf("got id=%d ok=%v err=%v", id, ok, err)
	}

	mock.ExpectQuery(`SELECT entity_id FROM jobs WHERE job_id`).
		WithArgs(int64(0)).
		WillReturnError(pgx.ErrNoRows)
	_, ok, err = db.GetEntityIDForJob(context.Background(), 0)
	if err != nil || ok {
		t.Fatalf("expected not found")
	}
}

func TestWithWorkerLock_CommitsOnSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectBegin()
	mock.ExpectExec(`LOCK TABLE workers IN EXCLUSIVE MODE`).
		WillReturnResult(pgxmock.NewResult("LOCK", 0))
	mock.ExpectCommit()

	called := false
	err := db.WithWorkerLock(context.Background(), func(ctx context.Context) error {
		called = true
		if _, ok := ctx.Value(txCtxKey{}).(pgx.Tx); !ok {
			t.Error("tx not attached to ctx")
		}
		return nil
	})
	if err != nil || !called {
		t.Fatalf("WithWorkerLock: called=%v err=%v", called, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet: %v", err)
	}
}

func TestWithWorkerLock_RollsBackOnFnError(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectBegin()
	mock.ExpectExec(`LOCK TABLE workers`).WillReturnResult(pgxmock.NewResult("LOCK", 0))
	mock.ExpectRollback()
	err := db.WithWorkerLock(context.Background(), func(ctx context.Context) error {
		return errors.New("fn boom")
	})
	if err == nil || err.Error() != "fn boom" {
		t.Fatalf("expected fn boom, got %v", err)
	}
}

func TestWithWorkerLock_LockFailureBubbles(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectBegin()
	mock.ExpectExec(`LOCK TABLE workers`).WillReturnError(errors.New("locked"))
	mock.ExpectRollback()
	err := db.WithWorkerLock(context.Background(), func(ctx context.Context) error {
		t.Fatal("fn should not run")
		return nil
	})
	if err == nil {
		t.Fatal("expected lock error")
	}
}

// fakeListenConn lets WaitForJob run without a real Postgres LISTEN socket.
type fakeListenConn struct {
	wait    func(ctx context.Context) (*pgconn.Notification, error)
	closeOk bool
}

func (f *fakeListenConn) WaitForNotification(ctx context.Context) (*pgconn.Notification, error) {
	return f.wait(ctx)
}
func (f *fakeListenConn) Close(ctx context.Context) error {
	f.closeOk = true
	return nil
}

func TestWaitForJob_DeadlineIsSuccess(t *testing.T) {
	db, _ := newMockDB(t)
	db.listenConn = &fakeListenConn{wait: func(ctx context.Context) (*pgconn.Notification, error) {
		<-ctx.Done()
		return nil, context.DeadlineExceeded
	}}
	if err := db.WaitForJob(context.Background(), 5*time.Millisecond); err != nil {
		t.Errorf("DeadlineExceeded should be nil, got %v", err)
	}
}

func TestWaitForJob_NotificationReturns(t *testing.T) {
	db, _ := newMockDB(t)
	calls := 0
	db.listenConn = &fakeListenConn{wait: func(ctx context.Context) (*pgconn.Notification, error) {
		calls++
		if calls == 1 {
			return &pgconn.Notification{Channel: "staging_queue_event", Payload: "1"}, nil
		}
		<-ctx.Done()
		return nil, context.DeadlineExceeded
	}}
	if err := db.WaitForJob(context.Background(), 50*time.Millisecond); err != nil {
		t.Errorf("expected nil, got %v", err)
	}
	if calls < 1 {
		t.Errorf("expected at least one wait call, got %d", calls)
	}
}

func TestClose_TolerantOfMissingListenConn(t *testing.T) {
	db, _ := newMockDB(t)
	db.listenConn = &fakeListenConn{wait: func(ctx context.Context) (*pgconn.Notification, error) { return nil, nil }}
	db.Close() // shouldn't panic
}

func TestSortedJSON_StableOrder(t *testing.T) {
	got := SortedJSON([]string{"b", "a", "c"})
	var arr []string
	_ = json.Unmarshal([]byte(got), &arr)
	if len(arr) != 3 || arr[0] != "a" || arr[1] != "b" || arr[2] != "c" {
		t.Errorf("not sorted: %v", arr)
	}
}

func ciSpec(name string, pp PullPolicy, sel NodeSelector, e Entity) CIRunnerSpec {
	return CIRunnerSpec{
		RunnerSpec: RunnerSpec{Name: name, Image: "img", PullPolicy: pp, Selector: sel},
		JITConfig:  "jit",
		Entity:     e,
	}
}

// TestProvisionCIRunner_UsesHostNetwork asserts pod.spec.hostNetwork=true on every
// pool — invariant 9de4c35.
func TestProvisionCIRunner_UsesHostNetwork(t *testing.T) {
	for _, pool := range []string{"scaleway-em-rv1", "spacemit-k1"} {
		k := NewK8sClientFromInterface(fake.NewSimpleClientset())
		if err := k.ProvisionCIRunner(context.Background(), ciSpec("runner-"+pool, PullIfNotPresent, NodeSelector{Board: pool}, Entity{ID: 1, Name: "ent"})); err != nil {
			t.Fatalf("provision: %v", err)
		}
		p := fakePod(t, k, "runner-"+pool)
		if !p.Spec.HostNetwork {
			t.Errorf("pool=%s expected HostNetwork=true", pool)
		}
	}
}

// TestProvisionCIRunner_EmptyDirVolumes asserts the two emptyDir volumes for
// /var/lib/docker and /var/lib/k0s exist on every pool (invariants 0028278/653a5ba).
func TestProvisionCIRunner_EmptyDirVolumes(t *testing.T) {
	k := NewK8sClientFromInterface(fake.NewSimpleClientset())
	if err := k.ProvisionCIRunner(context.Background(), ciSpec("r", PullIfNotPresent, NodeSelector{Board: "scaleway-em-rv1", Provider: ProviderScaleway}, Entity{ID: 1, Name: "ent"})); err != nil {
		t.Fatalf("provision: %v", err)
	}
	p := fakePod(t, k, "r")
	type mount struct {
		name string
		path string
	}
	want := []mount{{"docker-graph", "/var/lib/docker"}, {"k0s", "/var/lib/k0s"}}
	if len(p.Spec.Containers) != 1 {
		t.Fatalf("expected single container, got %d", len(p.Spec.Containers))
	}
	for _, m := range want {
		var foundVolume, foundMount bool
		for _, v := range p.Spec.Volumes {
			if v.Name == m.name && v.EmptyDir != nil {
				foundVolume = true
			}
		}
		for _, vm := range p.Spec.Containers[0].VolumeMounts {
			if vm.Name == m.name && vm.MountPath == m.path {
				foundMount = true
			}
		}
		if !foundVolume {
			t.Errorf("volume %s emptyDir not found", m.name)
		}
		if !foundMount {
			t.Errorf("volumeMount %s at %s not found", m.name, m.path)
		}
	}
}

// TestProvisionCIRunner_DiskLimitsOnlyOnScalewayEM asserts ephemeral-storage=90Gi
// only on the scaleway-em-rv1 board (invariant 3286cf6).
func TestProvisionCIRunner_DiskLimitsOnlyOnScalewayEM(t *testing.T) {
	tests := []struct {
		pool     string
		wantDisk bool
	}{
		{BoardScalewayEMRV1, true},
		{BoardSpacemitK1, false},
		{BoardSpacemitK3, false},
	}
	for _, tc := range tests {
		k := NewK8sClientFromInterface(fake.NewSimpleClientset())
		if err := k.ProvisionCIRunner(context.Background(), ciSpec("r-"+tc.pool, PullIfNotPresent, NodeSelector{Board: tc.pool}, Entity{ID: 1, Name: "ent"})); err != nil {
			t.Fatalf("[%s] provision: %v", tc.pool, err)
		}
		p := fakePod(t, k, "r-"+tc.pool)
		limits := p.Spec.Containers[0].Resources.Limits
		_, has := limits["ephemeral-storage"]
		if has != tc.wantDisk {
			t.Errorf("pool=%s ephemeral-storage present=%v want=%v", tc.pool, has, tc.wantDisk)
		}
		if has {
			q := limits["ephemeral-storage"]
			want := resource.MustParse("90Gi")
			if q.Cmp(want) != 0 {
				t.Errorf("pool=%s ephemeral-storage=%s want 90Gi", tc.pool, q.String())
			}
		}
		if _, has := limits["riseproject.com/runner"]; !has {
			t.Errorf("pool=%s runner limit missing", tc.pool)
		}
	}
}

// TestProvisionCIRunner_NoSidecar asserts pod has exactly one container, no
// docker-certs volume, no DOCKER_* env (invariant 5c5004f).
func TestProvisionCIRunner_NoSidecar(t *testing.T) {
	k := NewK8sClientFromInterface(fake.NewSimpleClientset())
	if err := k.ProvisionCIRunner(context.Background(), ciSpec("r", PullIfNotPresent, NodeSelector{Board: "scaleway-em-rv1", Provider: ProviderScaleway}, Entity{ID: 1, Name: "ent"})); err != nil {
		t.Fatalf("provision: %v", err)
	}
	p := fakePod(t, k, "r")
	if len(p.Spec.Containers) != 1 {
		t.Fatalf("expected single container, got %d", len(p.Spec.Containers))
	}
	for _, v := range p.Spec.Volumes {
		if strings.Contains(v.Name, "docker-cert") {
			t.Errorf("docker-certs volume %s leaked into spec", v.Name)
		}
	}
	for _, e := range p.Spec.Containers[0].Env {
		if strings.HasPrefix(e.Name, "DOCKER_") {
			t.Errorf("DOCKER_* env leaked: %s", e.Name)
		}
	}
	// Required env present
	mustHaveEnv(t, p.Spec.Containers[0].Env, "RUNNER_WAIT_FOR_DOCKER_IN_SECONDS", "60")
	mustHaveEnv(t, p.Spec.Containers[0].Env, "RUNNER_JITCONFIG", "jit")
}

// TestProvisionCIRunner_Labels asserts the CI pod labels are set.
func TestProvisionCIRunner_Labels(t *testing.T) {
	k := NewK8sClientFromInterface(fake.NewSimpleClientset())
	if err := k.ProvisionCIRunner(context.Background(), ciSpec("r", PullIfNotPresent, NodeSelector{Board: "scaleway-em-rv1", Provider: ProviderScaleway}, Entity{ID: 42, Name: "pytorch"})); err != nil {
		t.Fatalf("provision: %v", err)
	}
	p := fakePod(t, k, "r")
	want := map[string]string{
		"app":                         "rise-riscv-runner",
		"riseproject.dev/entity_id":   "42",
		"riseproject.dev/entity_name": "pytorch",
		"riseproject.dev/board":       "scaleway-em-rv1",
		"riseproject.dev/workload":    "ci",
	}
	for k, v := range want {
		if p.Labels[k] != v {
			t.Errorf("label %s=%q want %q", k, p.Labels[k], v)
		}
	}
	if p.Spec.NodeSelector["riseproject.dev/board"] != "scaleway-em-rv1" {
		t.Errorf("nodeSelector board mismatch: %v", p.Spec.NodeSelector)
	}
}

// TestProvisionCIRunner_TimeoutsAndPrivileged asserts the lesser invariants:
// activeDeadlineSeconds=525600, restartPolicy=Never, container privileged=true.
func TestProvisionCIRunner_TimeoutsAndPrivileged(t *testing.T) {
	k := NewK8sClientFromInterface(fake.NewSimpleClientset())
	if err := k.ProvisionCIRunner(context.Background(), ciSpec("r", PullIfNotPresent, NodeSelector{Board: "scaleway-em-rv1", Provider: ProviderScaleway}, Entity{ID: 1, Name: "ent"})); err != nil {
		t.Fatalf("provision: %v", err)
	}
	p := fakePod(t, k, "r")
	if p.Spec.ActiveDeadlineSeconds == nil || *p.Spec.ActiveDeadlineSeconds != 525600 {
		t.Errorf("activeDeadlineSeconds=%v want 525600", p.Spec.ActiveDeadlineSeconds)
	}
	if p.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("restartPolicy=%v want Never", p.Spec.RestartPolicy)
	}
	sc := p.Spec.Containers[0].SecurityContext
	if sc == nil || sc.Privileged == nil || !*sc.Privileged {
		t.Errorf("container not privileged")
	}
}

func TestCollectPodFailureInfo_BuildsV2Shape(t *testing.T) {
	exit := int32(1)
	terminatedAt := time.Now()
	pod := Pod{
		Name: "p", Message: "msg", Reason: "BadStuff",
		Containers: []ContainerStatus{{
			Name: "runner", Terminated: true, TerminatedAt: &terminatedAt,
			ExitCode: &exit, Reason: "Error", Message: "boom",
		}, {
			Name: "waiting", Waiting: true,
			WaitingReason: "ImagePull", WaitingMessage: "pulling",
		}},
	}
	cs := fake.NewSimpleClientset(
		&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e1", Namespace: "default"},
			InvolvedObject: corev1.ObjectReference{Name: "p"},
			Type:           "Warning", Reason: "Failed", Message: "uh-oh", Count: 1,
		},
	)
	k := NewK8sClientFromInterface(cs)
	info := k.CollectPodFailureInfo(context.Background(), pod, ReasonPodFailed)
	if info.Reason != ReasonPodFailed {
		t.Errorf("reason wrong: %+v", info)
	}
	if info.PodMessage != "msg" || info.PodReason != "BadStuff" {
		t.Errorf("pod fields lost: %+v", info)
	}
	runner, ok := info.Containers["runner"]
	if !ok || runner.ExitCode == nil || *runner.ExitCode != 1 || runner.Reason != "Error" {
		t.Errorf("runner container wrong: %+v", runner)
	}
	waiting := info.Containers["waiting"]
	if waiting.Reason != "ImagePull" || waiting.Message != "pulling" {
		t.Errorf("waiting container falls back to waiting fields: %+v", waiting)
	}
	if len(info.Events) != 1 || info.Events[0].Reason != "Failed" {
		t.Errorf("events not collected: %+v", info.Events)
	}
}

func TestProvisionCIRunner_ImagePullPolicy(t *testing.T) {
	for _, pp := range []PullPolicy{PullIfNotPresent, PullAlways} {
		k := NewK8sClientFromInterface(fake.NewSimpleClientset())
		if err := k.ProvisionCIRunner(context.Background(), ciSpec("r", pp, NodeSelector{Board: "scaleway-em-rv1", Provider: ProviderScaleway}, Entity{ID: 1, Name: "ent"})); err != nil {
			t.Fatalf("provision: %v", err)
		}
		if got := fakePod(t, k, "r").Spec.Containers[0].ImagePullPolicy; string(got) != string(pp) {
			t.Errorf("imagePullPolicy=%v want %v", got, pp)
		}
	}
}

// TestProvisionCIRunner_Timings asserts the scheduler's timings reach the pod
// in the format the entrypoint parses, with pod-created appended last.
func TestProvisionCIRunner_Timings(t *testing.T) {
	k := NewK8sClientFromInterface(fake.NewSimpleClientset())
	spec := ciSpec("r", PullIfNotPresent, NodeSelector{Board: "scaleway-em-rv1", Provider: ProviderScaleway}, Entity{ID: 1, Name: "ent"})
	spec.Timings = []RunnerTiming{
		{Step: "job-created", At: time.UnixMilli(1000)},
		{Step: "job-received", At: time.UnixMilli(2500)},
	}
	before := time.Now().UnixMilli()
	if err := k.ProvisionCIRunner(context.Background(), spec); err != nil {
		t.Fatalf("provision: %v", err)
	}
	env := map[string]string{}
	for _, e := range fakePod(t, k, "r").Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["RUNNER_BOARD"] != ProviderScaleway+"/scaleway-em-rv1" {
		t.Errorf("RUNNER_BOARD=%q", env["RUNNER_BOARD"])
	}
	rest, ok := strings.CutPrefix(env["RUNNER_TIMINGS"], "job-created=1000,job-received=2500,pod-created=")
	if !ok {
		t.Fatalf("RUNNER_TIMINGS=%q", env["RUNNER_TIMINGS"])
	}
	created, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || created < before {
		t.Errorf("pod-created=%q, want a timestamp >= %d", rest, before)
	}
	if len(spec.Timings) != 2 {
		t.Errorf("spec.Timings was mutated: %v", spec.Timings)
	}
}
