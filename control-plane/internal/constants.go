// SPDX-License-Identifier: MIT

// Package internal hosts the types, configuration and clients of every
// cmd/*. Files and identifiers prefixed CI or MCP belong to one workload;
// everything else is shared.
package internal

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
)

const (
	RunnerRegistry = "ghcr.io/riseproject-dev/riscv-runner"

	PostgresMaxConn = 10
	HTTPPort        = 8080
)

const (
	LabelBoard    = "riseproject.dev/board"
	LabelProvider = "riseproject.dev/provider"

	// LabelWorkload splits CI and MCP pods, which otherwise share the
	// app=rise-riscv-runner label, the namespace and the name format.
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

// RunnerSuffixLen is the random part of a pod name. CI workers and MCP
// machines share the format so names stay unique across both workloads.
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
	K8sKubeYAML string
	LogLevel    string

	// Derived from Prod
	PostgresSchema string
	RunnerPrefix   string
}

// Env reads environment variables and collects every missing required one,
// so a load failure reports them all at once.
type Env struct {
	getenv  func(string) string
	missing []string
}

func NewEnv(getenv func(string) string) *Env { return &Env{getenv: getenv} }

func (e *Env) Required(name string) string {
	v := e.getenv(name)
	if v == "" {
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

// Err lists every missing required variable; callers should exit with
// status 2 on a load failure.
func (e *Env) Err() error {
	if len(e.missing) == 0 {
		return nil
	}
	return fmt.Errorf("missing required env: %s", strings.Join(e.missing, ", "))
}

// LoadConfig reads the shared variables from env. Check env.Err() once the
// workload-specific variables are read too.
func LoadConfig(env *Env) Config {
	cfg := Config{
		Prod:        strings.EqualFold(env.getenv("PROD"), "true"),
		PostgresURL: env.Required("POSTGRES_URL"),
		K8sKubeYAML: env.Required("K8S_KUBECONFIG"),
		LogLevel:    env.Optional("LOGLEVEL", "INFO"),
	}
	cfg.ApplyStage()
	return cfg
}

// Stage names the deployment: "prod" or "staging". It is also the CI schema
// and the image tag.
func (cfg Config) Stage() string {
	if cfg.Prod {
		return "prod"
	}
	return "staging"
}

// ApplyStage derives the schema and pod-name prefix from Prod.
func (cfg *Config) ApplyStage() {
	cfg.PostgresSchema = cfg.Stage()
	if cfg.Prod {
		cfg.RunnerPrefix = "rise-riscv-runner-"
	} else {
		cfg.RunnerPrefix = "rise-riscv-runner-staging-"
	}
}
