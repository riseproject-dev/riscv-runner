// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	RoleAgent = "agent"
	RolePod   = "pod"

	lookupTimeout   = 5 * time.Second
	maxLookupBatch  = 256
	maxLookupAnswer = 1 << 20
)

var podNameRe = regexp.MustCompile(`^riscv-runner-mcp-(staging-)?[a-z0-9]{9}$`)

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

// MCPClient calls the key lookup API of the mcp service. Requests are signed
// with every host key, and mcp accepts any whose public half it knows.
type MCPClient struct {
	URL      string
	Stage    string
	HostKeys []ssh.Signer
	HTTP     *http.Client
}

func NewMCPClient(baseURL, stage string, hostKeys []ssh.Signer) *MCPClient {
	return &MCPClient{
		URL:      baseURL + "/jb/v1/lookup",
		Stage:    stage,
		HostKeys: hostKeys,
		HTTP:     &http.Client{Timeout: lookupTimeout},
	}
}

// lookupSigningInput must match the mcp service. The prefix keeps the
// signature apart from the SSH handshake ones made with the same key.
func lookupSigningInput(stage, timestamp string, body []byte) []byte {
	return fmt.Appendf(nil, "rise-riscv-runner-jb-lookup\n%s\n%s\n%s", stage, timestamp, body)
}

func (c *MCPClient) sign(req *http.Request, body []byte) error {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("X-Jumpbox-Timestamp", ts)
	msg := lookupSigningInput(c.Stage, ts, body)
	for _, hostKey := range c.HostKeys {
		// Plain Sign would use SHA-1 with an RSA key.
		key, ok := hostKey.(ssh.MultiAlgorithmSigner)
		if !ok || len(key.Algorithms()) == 0 {
			return fmt.Errorf("host key cannot select a signature algorithm")
		}
		sig, err := key.SignWithAlgorithm(rand.Reader, msg, key.Algorithms()[0])
		if err != nil {
			return err
		}
		req.Header.Add("X-Jumpbox-Signature", base64.StdEncoding.EncodeToString(ssh.Marshal(sig)))
	}
	return nil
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
	if err := c.sign(req, body); err != nil {
		return nil, fmt.Errorf("lookup: sign: %w", err)
	}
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
