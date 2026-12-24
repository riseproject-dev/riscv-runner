// SPDX-License-Identifier: MIT

package internal

import (
	"regexp"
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

func TestEnv_RequiredLines(t *testing.T) {
	vars := map[string]string{"TWO": " old \n\nnew\n", "BLANK": " \n"}
	env := NewEnv(func(k string) string { return vars[k] })
	if got := env.RequiredLines("TWO"); len(got) != 2 || got[0] != "old" || got[1] != "new" {
		t.Errorf("RequiredLines = %q", got)
	}
	if env.Err() != nil {
		t.Errorf("Err = %v", env.Err())
	}
	env.RequiredLines("BLANK")
	if err := env.Err(); err == nil || !strings.Contains(err.Error(), "BLANK") {
		t.Errorf("Err = %v, want BLANK missing", err)
	}
}

func TestLoadConfig_Stage(t *testing.T) {
	for prod, want := range map[string][3]string{
		"true": {"prod", "riscv-runner-ci-", "riscv-runner-mcp-"},
		"":     {"staging", "riscv-runner-ci-staging-", "riscv-runner-mcp-staging-"},
	} {
		vars := map[string]string{"PROD": prod, "POSTGRES_URL": "p", "K8S_KUBECONFIG": "k"}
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
