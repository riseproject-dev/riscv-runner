// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// Tool error codes.
const (
	codeUnauthorized  = "unauthorized"
	codeUnknownConfig = "unknown_config"
	codeQuotaExceeded = "quota_exceeded"
	codeNoCapacity    = "no_capacity"
	codeNotFound      = "not_found"
	codeMachineEnded  = "machine_ended"
	codeInternal      = "internal"
)

const (
	leaseExtension    = 15 * time.Minute
	keepaliveMaxLease = 60 * time.Minute
)

// toolError is a tool error. Anything else a tool returns is reported as
// "internal" without its message, which may hold infrastructure details.
type toolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *toolError) Error() string { return e.Code + ": " + e.Message }

func errorf(code, format string, args ...any) *toolError {
	return &toolError{Code: code, Message: fmt.Sprintf(format, args...)}
}

func errorResult(err error) *mcp.CallToolResult {
	var te *toolError
	if !errors.As(err, &te) {
		te = errorf(codeInternal, "internal error, safe to retry")
	}
	sc, _ := json.Marshal(map[string]any{"error": te})
	res := &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: te.Error()}},
		StructuredContent: json.RawMessage(sc),
	}
	res.IsError = true
	return res
}

func wrap[In, Out any](tool string, fn func(ctx context.Context, req *mcp.CallToolRequest, in In) (Out, error)) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		start := time.Now()
		out, err := fn(ctx, req, in)
		logToolCall(tool, req, in, start, err)
		if err != nil {
			var zero Out
			return errorResult(err), zero, nil
		}
		return nil, out, nil
	}
}

type tokenInfoKey struct{}

// verifyAgentToken resolves the bearer token to a row of the tokens table:
// directly for a static token, through its grant for an OAuth access token.
// Only hashes are ever compared.
func (a *App) verifyAgentToken(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
	hash := hashToken(token)
	var expires time.Time
	t, ok, err := a.DB.GetTokenByHash(ctx, hash)
	if err == nil && !ok {
		t, expires, ok, err = a.DB.GetTokenByAccessHash(ctx, hash)
	}
	if err != nil {
		slog.Error("Agent token lookup failed", "err", err)
		return nil, fmt.Errorf("token lookup: %w", err)
	}
	if !ok || t.Disabled {
		slog.Warn("Agent token rejected", "token_fp", tokenFingerprint(token), "token_id", t.ID,
			"disabled", t.Disabled, "remote", remoteAddr(r))
		return nil, fmt.Errorf("%w: unknown or disabled token", auth.ErrInvalidToken)
	}
	// A static token is issued by hand: its quota is in its row and it may
	// use every board.
	t.Boards = internal.MCPBoards(a.Config.UserConfigs)
	if t.GitHubID != 0 {
		uc := internal.MCPUserConfigFor(a.Config.UserConfigs, t.GitHubID)
		t.MaxMachines, t.MaxLifetime, t.Boards = uc.MaxMachines, uc.MaxLifetime, uc.Boards
	}
	// Static tokens carry no expiration; the middleware enforces this one.
	return &auth.TokenInfo{UserID: t.ID, Expiration: expires, Extra: map[string]any{"token": t}}, nil
}

func tokenFrom(req *mcp.CallToolRequest) (internal.MCPToken, error) {
	if req != nil && req.Extra != nil && req.Extra.TokenInfo != nil {
		if t, ok := req.Extra.TokenInfo.Extra["token"].(internal.MCPToken); ok {
			return t, nil
		}
	}
	return internal.MCPToken{}, errorf(codeUnauthorized, "no valid agent token")
}

func (a *App) mcpHandler() http.Handler {
	srv := a.newMCPServer()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		// Scaleway's envoy sidecar reaches us over loopback with the public Host,
		// which trips the SDK's DNS-rebinding check. Bearer auth makes it moot.
		&mcp.StreamableHTTPOptions{Stateless: true, Logger: slog.Default(), DisableLocalhostProtection: true})
	return auth.RequireBearerToken(a.verifyAgentToken, &auth.RequireBearerTokenOptions{
		AllowMissingExpiration: true,
		ResourceMetadataURL:    a.resourceMetadataURL(),
	})(h)
}

type ListConfigsInput struct{}

type ConfigInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Free        int    `json:"free" jsonschema:"machines that can be allocated right now"`
	Total       int    `json:"total"`
}

type ListConfigsOutput struct {
	Configs []ConfigInfo `json:"configs"`
}

type AllocateInput struct {
	Config string `json:"config" jsonschema:"a config name from list_configs"`
}

type AllocateOutput struct {
	Machine
	Connection *Connection `json:"connection" jsonschema:"SSH connection bundle, returned only once"`
}

type MachineInput struct {
	MachineID string `json:"machine_id" jsonschema:"the machine_id returned by allocate"`
}

type KeepaliveInput struct {
	MachineID string `json:"machine_id" jsonschema:"the machine_id returned by allocate"`
	Minutes   *int   `json:"minutes,omitempty" jsonschema:"lease length from now, 15 to 60 (default 15)"`
}

type ListMachinesInput struct{}

type ListMachinesOutput struct {
	Machines []Machine `json:"machines"`
}

const serverInstructions = `Allocates short-lived RISC-V machines reachable over SSH.
Call list_configs, then allocate with a config name. Follow the "instructions" field of the
returned connection: it is shown only once. A machine is reclaimed when its lease_deadline
passes: any status/keepalive call or SSH traffic renews it, up to hard_deadline. Call release
when done.`

func (a *App) newMCPServer() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "rise-riscv-runner", Version: "1"},
		&mcp.ServerOptions{Instructions: serverInstructions})
	srv.AddReceivingMiddleware(logMCPRequests)
	f := false

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_configs",
		Description: "List the RISC-V machine configs that can be allocated, with free and total counts.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &f},
	}, wrap("list_configs", a.listConfigs))

	mcp.AddTool(srv, &mcp.Tool{
		Name: "allocate",
		Description: "Allocate a RISC-V machine. Waits up to ~90 s for it to boot; if it is still " +
			"provisioning, poll status. The returned connection (SSH key, known_hosts, ssh_config) is " +
			"returned only by this call.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, OpenWorldHint: &f},
	}, wrap("allocate", a.allocate))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "status",
		Description: "Show a machine and renew its lease by 15 minutes if it is active.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: &f, OpenWorldHint: &f},
	}, wrap("status", a.status))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "keepalive",
		Description: "Renew a machine's lease to now + minutes (15 to 60). Never shortens the lease.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: &f, OpenWorldHint: &f},
		InputSchema: keepaliveSchema(),
	}, wrap("keepalive", a.keepalive))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "release",
		Description: "Release a machine. Its SSH key stops working and its pod is deleted.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, OpenWorldHint: &f},
	}, wrap("release", a.release))

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_machines",
		Description: "List the caller's active machines.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &f},
	}, wrap("list_machines", a.listMachines))

	return srv
}

func keepaliveSchema() *jsonschema.Schema {
	s, err := jsonschema.For[KeepaliveInput](nil)
	if err != nil {
		panic(err)
	}
	minV, maxV := 15.0, 60.0
	s.Properties["minutes"].Minimum = &minV
	s.Properties["minutes"].Maximum = &maxV
	return s
}

// findConfig hides the boards the token has no grant for behind the same
// miss as unknown names.
func findConfig(tok internal.MCPToken, name string) (internal.MCPMachineConfig, bool) {
	for _, b := range tok.Boards {
		if c := internal.MCPMachineConfigFor(b); c.Name == name {
			return c, true
		}
	}
	return internal.MCPMachineConfig{}, false
}

func (a *App) listConfigs(ctx context.Context, req *mcp.CallToolRequest, _ ListConfigsInput) (ListConfigsOutput, error) {
	tok, err := tokenFrom(req)
	if err != nil {
		return ListConfigsOutput{}, err
	}
	out := ListConfigsOutput{Configs: []ConfigInfo{}}
	for _, b := range tok.Boards {
		c := internal.MCPMachineConfigFor(b)
		capacity, err := a.Kube.AvailableSlots(ctx, c.Selector)
		if err != nil {
			return ListConfigsOutput{}, err
		}
		out.Configs = append(out.Configs, ConfigInfo{
			Name: c.Name, Description: c.Description, Free: max(capacity.Available, 0), Total: capacity.Total,
		})
	}
	return out, nil
}

// ownedMachine hides machines of other tokens behind the same not_found as
// unknown IDs, so their existence is not revealed.
func (a *App) ownedMachine(ctx context.Context, req *mcp.CallToolRequest, id string) (internal.MCPMachine, error) {
	tok, err := tokenFrom(req)
	if err != nil {
		return internal.MCPMachine{}, err
	}
	if !a.Config.OwnsPodName(internal.WorkloadMCP, id) {
		return internal.MCPMachine{}, errorf(codeNotFound, "no machine %q", id)
	}
	m, ok, err := a.DB.GetMachine(ctx, id)
	if err != nil {
		return internal.MCPMachine{}, err
	}
	if !ok || m.TokenID != tok.ID {
		return internal.MCPMachine{}, errorf(codeNotFound, "no machine %q", id)
	}
	return m, nil
}

// renew extends an active machine's lease. A machine that ended meanwhile
// is returned as it now stands.
func (a *App) renew(ctx context.Context, m internal.MCPMachine, d time.Duration) (internal.MCPMachine, error) {
	if !m.Status.Active() {
		return m, nil
	}
	now := a.Now()
	renewed, err := a.DB.RenewLease(ctx, m.PodName, now.Add(d), false, now)
	if errors.Is(err, internal.ErrMCPMachineNotActive) {
		cur, _, gerr := a.DB.GetMachine(ctx, m.PodName)
		return cur, gerr
	}
	if err == nil && renewed.LeaseDeadline.After(m.LeaseDeadline) {
		slog.Debug("Lease renewed", "machine", renewed, "lease_deadline", formatTime(renewed.LeaseDeadline),
			"hard_deadline", formatTime(renewed.HardDeadline))
	}
	return renewed, err
}

func (a *App) status(ctx context.Context, req *mcp.CallToolRequest, in MachineInput) (Machine, error) {
	m, err := a.ownedMachine(ctx, req, in.MachineID)
	if err != nil {
		return Machine{}, err
	}
	m, err = a.renew(ctx, m, leaseExtension)
	if err != nil {
		return Machine{}, err
	}
	return toMachine(m), nil
}

func (a *App) keepalive(ctx context.Context, req *mcp.CallToolRequest, in KeepaliveInput) (Machine, error) {
	m, err := a.ownedMachine(ctx, req, in.MachineID)
	if err != nil {
		return Machine{}, err
	}
	d := leaseExtension
	if in.Minutes != nil {
		d = min(max(time.Duration(*in.Minutes)*time.Minute, leaseExtension), keepaliveMaxLease)
	}
	if m.Status.Active() {
		m, err = a.renew(ctx, m, d)
		if err != nil {
			return Machine{}, err
		}
	}
	if !m.Status.Active() {
		return Machine{}, errorf(codeMachineEnded, "machine %s is %s", m.PodName, m.Status)
	}
	return toMachine(m), nil
}

func (a *App) release(ctx context.Context, req *mcp.CallToolRequest, in MachineInput) (Machine, error) {
	m, err := a.ownedMachine(ctx, req, in.MachineID)
	if err != nil {
		return Machine{}, err
	}
	if !m.Status.Active() {
		return toMachine(m), nil
	}
	m, err = a.finish(ctx, m.PodName, internal.MCPMachineFinished, internal.MCPFinishReleased)
	if err != nil {
		return Machine{}, err
	}
	return toMachine(m), nil
}

// finish ends a machine and deletes its pod. A failed delete is left to the
// reaper's orphan sweep, since the keys are already revoked.
func (a *App) finish(ctx context.Context, podName string, status internal.MCPMachineStatus, reason internal.MCPFinishReason) (internal.MCPMachine, error) {
	m, err := a.DB.FinishMachine(ctx, podName, status, reason, a.Now())
	if errors.Is(err, internal.ErrMCPMachineNotActive) {
		cur, _, gerr := a.DB.GetMachine(ctx, podName)
		return cur, gerr
	}
	if err != nil {
		return internal.MCPMachine{}, err
	}
	slog.Info("Machine finished", "machine", m, "reason", reason,
		"lifetime", a.Now().Sub(m.CreatedAt).Round(time.Second))
	if err := a.Kube.DeletePod(ctx, podName); err != nil {
		slog.Warn("Delete pod failed, reaper will retry", "machine", m, "err", err)
	}
	return m, nil
}

func (a *App) listMachines(ctx context.Context, req *mcp.CallToolRequest, _ ListMachinesInput) (ListMachinesOutput, error) {
	tok, err := tokenFrom(req)
	if err != nil {
		return ListMachinesOutput{}, err
	}
	ms, err := a.DB.ListActiveMachines(ctx, tok.ID)
	if err != nil {
		return ListMachinesOutput{}, err
	}
	out := ListMachinesOutput{Machines: make([]Machine, 0, len(ms))}
	for _, m := range ms {
		out.Machines = append(out.Machines, toMachine(m))
	}
	return out, nil
}
