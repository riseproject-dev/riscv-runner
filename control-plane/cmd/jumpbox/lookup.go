// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

const (
	RoleAgent = "agent"
	RolePod   = "pod"

	lookupTimeout   = 5 * time.Second
	maxLookupBatch  = 256
	maxLookupAnswer = 1 << 20
)

var podNameRe = regexp.MustCompile(`^rise-riscv-runner-(staging-)?[a-z0-9]{9}$`)

// Binding is what the MCP service knows about one key fingerprint.
type Binding struct {
	Role    string `json:"role"`
	PodName string `json:"pod_name"`
}

func (b Binding) valid() bool {
	return (b.Role == RoleAgent || b.Role == RolePod) && podNameRe.MatchString(b.PodName)
}

// KeyLookup answers which fingerprints are currently allowed. Absent
// fingerprints are unknown or revoked.
type KeyLookup interface {
	Lookup(ctx context.Context, fingerprints []string) (map[string]Binding, error)
}

// MCPClient calls the key lookup API of the mcp service.
type MCPClient struct {
	URL   string
	Token string
	HTTP  *http.Client
}

func NewMCPClient(baseURL, token string) *MCPClient {
	return &MCPClient{
		URL:   baseURL + "/jb/v1/lookup",
		Token: token,
		HTTP:  &http.Client{Timeout: lookupTimeout},
	}
}

func (c *MCPClient) Lookup(ctx context.Context, fingerprints []string) (map[string]Binding, error) {
	if len(fingerprints) == 0 || len(fingerprints) > maxLookupBatch {
		return nil, fmt.Errorf("lookup wants 1..%d fingerprints, got %d", maxLookupBatch, len(fingerprints))
	}
	body, err := json.Marshal(struct {
		Fingerprints []string `json:"fingerprints"`
	}{fingerprints})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lookup: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Keys map[string]Binding `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxLookupAnswer)).Decode(&out); err != nil {
		return nil, fmt.Errorf("lookup: decode: %w", err)
	}
	asked := make(map[string]bool, len(fingerprints))
	for _, fp := range fingerprints {
		asked[fp] = true
	}
	keys := make(map[string]Binding, len(out.Keys))
	for fp, b := range out.Keys {
		if asked[fp] && b.valid() {
			keys[fp] = b
		}
	}
	return keys, nil
}
