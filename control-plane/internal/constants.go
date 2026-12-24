// SPDX-License-Identifier: MIT

// Package internal hosts the types, configuration and clients of every
// cmd/*. Files and identifiers prefixed CI or MCP belong to one workload;
// everything else is shared.
package internal

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
)

const (
	RunnerRegistry = "ghcr.io/riseproject-dev/riscv-runner"

	PostgresMaxConn = 10
	HTTPPort        = 8080

	// SecretIDSuffix turns a secret's variable name into the variable that
	// holds its Secret Manager ID.
	SecretIDSuffix = "_SECRET_ID"
)

const (
	LabelBoard    = "riseproject.dev/board"
	LabelProvider = "riseproject.dev/provider"

	// LabelWorkload splits CI and MCP pods, which otherwise share the
	// app=rise-riscv-runner label and the namespace.
	LabelWorkload = "riseproject.dev/workload"
	WorkloadCI    = "ci"
	WorkloadMCP   = "mcp"
)

// Board values must match the SoC names the device plugin writes to
// riseproject.dev/board (runner/device-plugin/pkg/soc/detect.go). A rename on
// either side strands jobs at available=0.
const (
	BoardScalewayEMRV1   = "scaleway-em-rv1"
	BoardSpacemitK1      = "spacemit-k1"
	BoardSpacemitK3      = "spacemit-k3"
	BoardSpacemitV100    = "spacemit-v100"
	BoardUltrariscDp1000 = "ultrarisc-dp-1000"
	BoardZhiheA210       = "zhihe-a210"
)

// Providers are applied to nodes by hand; nothing detects who owns a machine.
const (
	ProviderScaleway  = "scaleway"
	ProviderCloudV10x = "cloudv10x"
	ProviderISCAS     = "iscas"
	ProviderMengZhuo  = "mengzhuo"
	ProviderRISE      = "rise"
	ProviderOpenKylin = "openkylin"
)

// RunnerSuffixLen is the random part of a pod name.
const RunnerSuffixLen = 9

// RandSuffix returns a cryptographically-random [a-z0-9] string of length n.
func RandSuffix(n int) string {
	const suffixAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, n)
	max := big.NewInt(int64(len(suffixAlphabet)))
	for i := range out {
		x, _ := rand.Int(rand.Reader, max)
		out[i] = suffixAlphabet[x.Int64()]
	}
	return string(out)
}

// Config is the configuration both workloads read from the environment.
// Pass it by value; do not mutate after Load.
type Config struct {
	Prod        bool
	PostgresURL string
	// K8sKubeYAML is empty in ghfe, which never talks to Kubernetes.
	K8sKubeYAML string
	LogLevel    string

	// Derived from Prod
	PostgresSchema string
}

// Env reads configuration and collects every failure, so a load error
// reports them all at once.
type Env struct {
	getenv  func(string) string
	secrets SecretStore
	missing []string
	failed  []string
}

func NewEnv(getenv func(string) string) *Env { return &Env{getenv: getenv} }

func (e *Env) Required(name string) string {
	v := e.getenv(name)
	if v == "" && !slices.Contains(e.missing, name) {
		e.missing = append(e.missing, name)
	}
	return v
}

func (e *Env) Optional(name, def string) string {
	if v := e.getenv(name); v != "" {
		return v
	}
	return def
}

// Secret returns the variable when it is set (tests, local runs). Otherwise
// it reads the newest enabled version of the Secret Manager secret whose ID
// is in <name>_SECRET_ID.
func (e *Env) Secret(name string) string {
	if v := e.getenv(name); v != "" {
		return v
	}
	if vs := e.fetch(name, false); len(vs) > 0 {
		return vs[0]
	}
	return ""
}

// SecretValues is Secret for a value that must change without an outage: it
// returns every enabled version, so the old and the new value are both
// accepted until the old version is deleted. A variable holds one per line.
func (e *Env) SecretValues(name string) []string {
	if v := e.getenv(name); v != "" {
		return nonBlank(strings.Split(v, "\n"))
	}
	return e.fetch(name, true)
}

func (e *Env) fetch(name string, all bool) []string {
	id := e.getenv(name + SecretIDSuffix)
	if id == "" {
		e.Required(name + SecretIDSuffix)
		return nil
	}
	if e.secrets == nil {
		key := e.Required("SECRET_MANAGER_API_KEY")
		if key == "" {
			return nil
		}
		e.secrets = NewScwSecrets(key, e.Optional("SECRET_MANAGER_REGION", "fr-par"), e.getenv("SECRET_MANAGER_API_URL"))
	}
	var values []string
	var err error
	if all {
		values, err = e.secrets.Enabled(context.Background(), id)
	} else {
		var v string
		v, err = e.secrets.Latest(context.Background(), id)
		values = []string{v}
	}
	if err == nil {
		if values = nonBlank(values); len(values) == 0 {
			err = errors.New("empty value")
		}
	}
	if err != nil {
		e.failed = append(e.failed, fmt.Sprintf("%s (secret %s): %v", name, id, err))
		return nil
	}
	return values
}

func nonBlank(in []string) []string {
	var out []string
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// Err lists every missing variable and every secret that could not be read;
// callers should exit with status 2 on a load failure.
func (e *Env) Err() error {
	var parts []string
	if len(e.missing) > 0 {
		parts = append(parts, "missing required env: "+strings.Join(e.missing, ", "))
	}
	if len(e.failed) > 0 {
		parts = append(parts, "unreadable secrets: "+strings.Join(e.failed, "; "))
	}
	if len(parts) == 0 {
		return nil
	}
	return errors.New(strings.Join(parts, "; "))
}

// LoadConfig reads the variables every binary needs. Check env.Err() once
// the workload-specific ones are read too.
func LoadConfig(env *Env) Config {
	cfg := Config{
		Prod:        strings.EqualFold(env.getenv("PROD"), "true"),
		PostgresURL: env.Secret("POSTGRES_URL"),
		LogLevel:    env.Optional("LOGLEVEL", "INFO"),
	}
	cfg.ApplyStage()
	return cfg
}

// LoadKube reads the kubeconfig, for the binaries that talk to Kubernetes.
func (cfg *Config) LoadKube(env *Env) { cfg.K8sKubeYAML = env.Secret("K8S_KUBECONFIG") }

// Stage names the deployment: "prod" or "staging". It is also the CI schema
// and the image tag.
func (cfg Config) Stage() string {
	if cfg.Prod {
		return "prod"
	}
	return "staging"
}

// ApplyStage derives the schema from Prod.
func (cfg *Config) ApplyStage() {
	cfg.PostgresSchema = cfg.Stage()
}

// PodPrefix is the name prefix of this stage's pods for workload. Each
// workload and stage owns its names, so no insert checks another table.
func (cfg Config) PodPrefix(workload string) string {
	if cfg.Prod {
		return "riscv-runner-" + workload + "-"
	}
	return "riscv-runner-" + workload + "-staging-"
}

// NewPodName returns a random pod name for workload. CI also uses it as the
// GitHub runner name, MCP as the machine id.
func (cfg Config) NewPodName(workload string) string {
	return cfg.PodPrefix(workload) + RandSuffix(RunnerSuffixLen)
}

// OwnsPodName reports whether name has NewPodName's shape. A prefix test is
// not enough: the prod prefix is also a prefix of the staging names.
func (cfg Config) OwnsPodName(workload, name string) bool {
	suffix, ok := strings.CutPrefix(name, cfg.PodPrefix(workload))
	return ok && IsPodNameSuffix(suffix)
}

// IsPodNameSuffix reports whether s could have come from RandSuffix(RunnerSuffixLen).
func IsPodNameSuffix(s string) bool {
	if len(s) != RunnerSuffixLen {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
