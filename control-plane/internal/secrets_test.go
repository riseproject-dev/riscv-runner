// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSecretManager serves the two Secret Manager endpoints ScwSecrets
// calls. versions maps a secret ID to revision -> status and payload.
type fakeSecretManager struct {
	mu       sync.Mutex
	key      string
	versions map[string]map[int]fakeVersion
	// failures is how many requests get status failWith before real answers.
	failures int
	failWith int
	requests []string
}

type fakeVersion struct {
	status string
	data   string
}

func (f *fakeSecretManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.URL.RequestURI())
	if f.failures > 0 {
		f.failures--
		http.Error(w, `{"message":"try later"}`, f.failWith)
		return
	}
	if r.Header.Get("X-Auth-Token") != f.key {
		http.Error(w, `{"message":"authentication is denied"}`, http.StatusUnauthorized)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/secret-manager/v1beta1/regions/fr-par/secrets/"), "/")
	versions, ok := f.versions[parts[0]]
	if !ok || len(parts) < 2 || parts[1] != "versions" {
		http.Error(w, `{"message":"resource is not found"}`, http.StatusNotFound)
		return
	}
	if len(parts) == 2 {
		type version struct {
			Revision int    `json:"revision"`
			Status   string `json:"status"`
		}
		out := struct {
			Versions []version `json:"versions"`
		}{}
		for rev, v := range versions {
			out.Versions = append(out.Versions, version{rev, v.status})
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	rev := 0
	if parts[2] == "latest_enabled" {
		for r, v := range versions {
			if v.status == "enabled" && r > rev {
				rev = r
			}
		}
	} else {
		rev, _ = strconv.Atoi(parts[2])
	}
	v, ok := versions[rev]
	if !ok || v.status != "enabled" || len(parts) != 4 || parts[3] != "access" {
		http.Error(w, `{"message":"resource is not found"}`, http.StatusNotFound)
		return
	}
	fmt.Fprintf(w, `{"revision":%d,"data":%q}`, rev, base64.StdEncoding.EncodeToString([]byte(v.data)))
}

func newFakeSecretManager(t *testing.T) (*fakeSecretManager, *ScwSecrets) {
	t.Helper()
	f := &fakeSecretManager{key: "runtime-key", versions: map[string]map[int]fakeVersion{
		"one": {1: {"disabled", "leaked"}, 2: {"enabled", "current"}},
		"two": {3: {"enabled", "old"}, 4: {"disabled", "skipped"}, 10: {"enabled", "new"}},
		"off": {1: {"disabled", "leaked"}},
	}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	s := NewScwSecrets(f.key, "fr-par", srv.URL+"/")
	s.Backoff = []time.Duration{time.Millisecond, time.Millisecond}
	return f, s
}

func TestScwSecrets_Latest(t *testing.T) {
	_, s := newFakeSecretManager(t)
	if got, err := s.Latest(context.Background(), "one"); err != nil || got != "current" {
		t.Errorf("Latest = %q, %v", got, err)
	}
	if got, err := s.Latest(context.Background(), "two"); err != nil || got != "new" {
		t.Errorf("Latest = %q, %v", got, err)
	}
	for _, id := range []string{"off", "unknown"} {
		if got, err := s.Latest(context.Background(), id); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
			t.Errorf("Latest(%s) = %q, %v, want 404", id, got, err)
		}
	}
}

// A disabled version must never be accepted again, and revision 10 sorts after 3.
func TestScwSecrets_Enabled(t *testing.T) {
	_, s := newFakeSecretManager(t)
	got, err := s.Enabled(context.Background(), "two")
	if err != nil || !slices.Equal(got, []string{"old", "new"}) {
		t.Errorf("Enabled = %q, %v", got, err)
	}
	if got, err := s.Enabled(context.Background(), "off"); err == nil || !strings.Contains(err.Error(), "no enabled version") {
		t.Errorf("Enabled(off) = %q, %v", got, err)
	}
}

func TestScwSecrets_Retries(t *testing.T) {
	// A key created moments ago can be refused before IAM knows it.
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable} {
		f, s := newFakeSecretManager(t)
		f.failures, f.failWith = 2, status
		if got, err := s.Latest(context.Background(), "one"); err != nil || got != "current" {
			t.Errorf("status %d: Latest = %q, %v", status, got, err)
		}
	}

	f, s := newFakeSecretManager(t)
	f.failures, f.failWith = 3, http.StatusForbidden
	if _, err := s.Latest(context.Background(), "one"); err == nil || !strings.Contains(err.Error(), "HTTP 403 try later") {
		t.Errorf("want the 403 after the retries run out, got %v", err)
	}
	if len(f.requests) != 3 {
		t.Errorf("requests = %d, want 1 + 2 retries", len(f.requests))
	}

	f, s = newFakeSecretManager(t)
	if _, err := s.Latest(context.Background(), "unknown"); err == nil || len(f.requests) != 1 {
		t.Errorf("a 404 must not be retried: %v after %d requests", err, len(f.requests))
	}
}

// A refused key is retried once, not once per secret: a binary reads several
// secrets, and a deploy with a bad key should fail fast.
func TestScwSecrets_WrongKey(t *testing.T) {
	f, s := newFakeSecretManager(t)
	s.Key = "revoked"
	_, err := s.Latest(context.Background(), "one")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || strings.Contains(err.Error(), "revoked") {
		t.Errorf("err = %v, want a 401 that does not echo the key", err)
	}
	if len(f.requests) != 3 {
		t.Errorf("first secret: %d requests, want 1 + 2 retries", len(f.requests))
	}
	if _, err := s.Latest(context.Background(), "two"); err == nil || len(f.requests) != 4 {
		t.Errorf("second secret: %v after %d requests, want no retry", err, len(f.requests))
	}
}

// End to end: a binary configured with secret IDs only, as deployed.
func TestLoadConfig_FromSecretManager(t *testing.T) {
	f, s := newFakeSecretManager(t)
	f.versions = map[string]map[int]fakeVersion{
		"id-pg":       {1: {"enabled", "postgres://x\n"}},
		"id-org":      {1: {"disabled", "leaked"}, 2: {"enabled", "okey"}},
		"id-personal": {1: {"enabled", "pkey"}},
		"id-trace":    {1: {"enabled", "tsec"}},
		"id-webhook":  {1: {"enabled", "old"}, 2: {"enabled", "new"}},
		"id-kube":     {1: {"enabled", "kube: yaml"}},
	}
	vars := map[string]string{
		"SECRET_MANAGER_API_KEY":               f.key,
		"SECRET_MANAGER_API_URL":               s.BaseURL,
		"PROD_URL":                             "https://prod",
		"STAGING_URL":                          "https://stg",
		"POSTGRES_URL_SECRET_ID":               "id-pg",
		"GHAPP_ORG_PRIVATE_KEY_SECRET_ID":      "id-org",
		"GHAPP_PERSONAL_PRIVATE_KEY_SECRET_ID": "id-personal",
		"TRACE_API_SECRET_SECRET_ID":           "id-trace",
		"GHAPP_WEBHOOK_SECRET_SECRET_ID":       "id-webhook",
	}
	getenv := func(k string) string { return vars[k] }

	cfg, err := LoadGHFEConfig(getenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PostgresURL != "postgres://x" || cfg.GHAppOrgKey != "okey" || cfg.GHAppPersonalKey != "pkey" ||
		!slices.Equal(cfg.TraceSecrets, []string{"tsec"}) || !slices.Equal(cfg.WebhookSecrets, []string{"old", "new"}) {
		t.Errorf("cfg = %+v", cfg)
	}
	for _, req := range f.requests {
		if strings.Contains(req, "id-kube") {
			t.Errorf("ghfe read the kubeconfig: %s", req)
		}
	}

	if _, err := LoadSchedulerConfig(getenv); err == nil || !strings.Contains(err.Error(), "K8S_KUBECONFIG") {
		t.Errorf("scheduler without a kubeconfig: %v", err)
	}
	vars["K8S_KUBECONFIG_SECRET_ID"] = "id-kube"
	vars["DASHBOARD_URL"] = "https://dash"
	f.requests = nil
	sched, err := LoadSchedulerConfig(getenv)
	if err != nil || sched.K8sKubeYAML != "kube: yaml" {
		t.Errorf("scheduler: %+v, %v", sched, err)
	}
	for _, req := range f.requests {
		if strings.Contains(req, "id-webhook") || strings.Contains(req, "id-trace") {
			t.Errorf("scheduler read a ghfe secret: %s", req)
		}
	}

	f.requests = nil
	dash, err := LoadDashboardConfig(getenv)
	if err != nil || dash.PostgresURL != "postgres://x" || dash.K8sKubeYAML != "kube: yaml" || len(f.requests) != 2 {
		t.Errorf("dashboard: %+v, %v, requests %v", dash, err, f.requests)
	}
}
