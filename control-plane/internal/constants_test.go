// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestEnv(t *testing.T) {
	vars := map[string]string{"SET": "v"}
	env := NewEnv(func(k string) string { return vars[k] })
	if got := env.Optional("UNSET", "fallback"); got != "fallback" {
		t.Errorf("Optional unset: %q", got)
	}
	if got := env.Optional("SET", "fallback"); got != "v" {
		t.Errorf("Optional set: %q", got)
	}
	if got := env.Required("SET"); got != "v" || env.Err() != nil {
		t.Errorf("Required set: %q %v", got, env.Err())
	}
	env.Required("A")
	env.Required("B")
	if err := env.Err(); err == nil || !strings.Contains(err.Error(), "A, B") {
		t.Errorf("Err = %v, want both missing names", err)
	}
}

// fakeSecrets is a SecretStore over a map of enabled versions, oldest first.
type fakeSecrets map[string][]string

func (f fakeSecrets) Latest(_ context.Context, id string) (string, error) {
	if vs := f[id]; len(vs) > 0 {
		return vs[len(vs)-1], nil
	}
	return "", errors.New("HTTP 404")
}

func (f fakeSecrets) Enabled(_ context.Context, id string) ([]string, error) {
	if vs := f[id]; len(vs) > 0 {
		return vs, nil
	}
	return nil, errors.New("HTTP 404")
}

func TestEnv_Secret(t *testing.T) {
	vars := map[string]string{
		"FROM_ENV":               "env-value",
		"FROM_ENV_SECRET_ID":     "ignored",
		"LINES":                  " old \n\nnew\n",
		"ONE_SECRET_ID":          "id-one",
		"TWO_SECRET_ID":          "id-two",
		"PEM_SECRET_ID":          "id-pem",
		"GONE_SECRET_ID":         "id-gone",
		"BLANK_SECRET_ID":        "id-blank",
		"SECRET_MANAGER_API_KEY": "key",
		"SECRET_MANAGER_REGION":  "fr-par",
		"UNRELATED_SECRET_ID":    "",
	}
	env := NewEnv(func(k string) string { return vars[k] })
	env.secrets = fakeSecrets{
		"id-one":   {"v1\n"},
		"id-two":   {"old", " new\n"},
		"id-pem":   {"-----BEGIN-----\nabc\n-----END-----\n"},
		"id-blank": {" \n"},
	}
	if got := env.Secret("FROM_ENV"); got != "env-value" {
		t.Errorf("variable should win: %q", got)
	}
	if got := env.SecretValues("LINES"); !slices.Equal(got, []string{"old", "new"}) {
		t.Errorf("lines = %q", got)
	}
	if got := env.Secret("ONE"); got != "v1" {
		t.Errorf("ONE = %q", got)
	}
	if got := env.Secret("TWO"); got != "new" {
		t.Errorf("Secret should return the newest version: %q", got)
	}
	if got := env.SecretValues("TWO"); !slices.Equal(got, []string{"old", "new"}) {
		t.Errorf("SecretValues should return every enabled version: %q", got)
	}
	if got := env.Secret("PEM"); got != "-----BEGIN-----\nabc\n-----END-----" {
		t.Errorf("inner newlines must survive: %q", got)
	}
	if env.Err() != nil {
		t.Fatalf("Err = %v", env.Err())
	}

	env.Secret("GONE")
	env.SecretValues("BLANK")
	env.Secret("UNSET")
	err := env.Err()
	for _, want := range []string{"GONE (secret id-gone): HTTP 404", "BLANK (secret id-blank): empty value", "missing required env: UNSET"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Err = %v, want %q", err, want)
		}
	}
}

func TestEnv_SecretNeedsKey(t *testing.T) {
	vars := map[string]string{"A_SECRET_ID": "a", "B_SECRET_ID": "b"}
	env := NewEnv(func(k string) string { return vars[k] })
	env.Secret("A")
	env.Secret("B")
	if err := env.Err(); err == nil || strings.Count(err.Error(), "SECRET_MANAGER_API_KEY") != 1 {
		t.Errorf("Err = %v, want SECRET_MANAGER_API_KEY missing once", err)
	}
}

func TestLoadConfig_Stage(t *testing.T) {
	for prod, want := range map[string][3]string{
		"true": {"prod", "riscv-runner-ci-", "riscv-runner-mcp-"},
		"":     {"staging", "riscv-runner-ci-staging-", "riscv-runner-mcp-staging-"},
	} {
		vars := map[string]string{"PROD": prod, "POSTGRES_URL": "p"}
		env := NewEnv(func(k string) string { return vars[k] })
		cfg := LoadConfig(env)
		if env.Err() != nil || cfg.PostgresSchema != want[0] || cfg.Stage() != want[0] ||
			cfg.PodPrefix(WorkloadCI) != want[1] || cfg.PodPrefix(WorkloadMCP) != want[2] || cfg.LogLevel != "INFO" {
			t.Errorf("PROD=%q: %+v err=%v", prod, cfg, env.Err())
		}
	}
}

func TestOwnsPodName(t *testing.T) {
	prod, staging := Config{Prod: true}, Config{}
	for _, c := range []struct {
		cfg      Config
		workload string
		name     string
		want     bool
	}{
		{prod, WorkloadCI, prod.NewPodName(WorkloadCI), true},
		{staging, WorkloadCI, staging.NewPodName(WorkloadCI), true},
		{prod, WorkloadMCP, prod.NewPodName(WorkloadMCP), true},
		// The prod prefix is also a prefix of the staging names.
		{prod, WorkloadCI, staging.NewPodName(WorkloadCI), false},
		{staging, WorkloadCI, prod.NewPodName(WorkloadCI), false},
		{prod, WorkloadCI, prod.NewPodName(WorkloadMCP), false},
		{prod, WorkloadMCP, prod.NewPodName(WorkloadCI), false},
		{prod, WorkloadCI, "riscv-runner-ci-abc", false},
		{prod, WorkloadCI, "riscv-runner-ci-ABCDEFGHI", false},
		{prod, WorkloadCI, "rise-riscv-runner-abcdefghi", false},
		{prod, WorkloadCI, "my-own-runner", false},
	} {
		if got := c.cfg.OwnsPodName(c.workload, c.name); got != c.want {
			t.Errorf("Prod=%v OwnsPodName(%s, %q) = %v", c.cfg.Prod, c.workload, c.name, got)
		}
	}
}

func TestRandSuffix(t *testing.T) {
	re := regexp.MustCompile(`^[a-z0-9]{9}$`)
	seen := map[string]bool{}
	for range 100 {
		s := RandSuffix(RunnerSuffixLen)
		if !re.MatchString(s) || seen[s] {
			t.Fatalf("bad or repeated suffix %q", s)
		}
		seen[s] = true
	}
}
