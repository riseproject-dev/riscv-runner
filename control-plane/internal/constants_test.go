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

func TestLoadConfig_Stage(t *testing.T) {
	for prod, want := range map[string][2]string{
		"true": {"prod", "rise-riscv-runner-"},
		"":     {"staging", "rise-riscv-runner-staging-"},
	} {
		vars := map[string]string{"PROD": prod, "POSTGRES_URL": "p", "K8S_KUBECONFIG": "k"}
		env := NewEnv(func(k string) string { return vars[k] })
		cfg := LoadConfig(env)
		if env.Err() != nil || cfg.PostgresSchema != want[0] || cfg.Stage() != want[0] || cfg.RunnerPrefix != want[1] || cfg.LogLevel != "INFO" {
			t.Errorf("PROD=%q: %+v err=%v", prod, cfg, env.Err())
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
