// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

const fleetStatusEvery = 5 * time.Minute

// counters cover the calls too frequent to log one by one at INFO. The fleet
// status line reports and resets them.
type counters struct {
	lookups       atomic.Int64
	lookupsDenied atomic.Int64
	pulses        atomic.Int64
}

func elapsedMS(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000.0
}

// remoteAddr prefers the address Scaleway's proxy saw over the loopback peer.
func remoteAddr(r *http.Request) string {
	if fwd, _, _ := strings.Cut(r.Header.Get("X-Forwarded-For"), ","); strings.TrimSpace(fwd) != "" {
		return strings.TrimSpace(fwd)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// tokenFingerprint identifies a bearer token in logs without revealing it.
func tokenFingerprint(tok string) string {
	return hex.EncodeToString(hashToken(tok)[:4])
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach Flush, which the MCP SDK needs
// to stream progress.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// accessLevel keeps successful requests at DEBUG: the handlers log what they
// mean, and health checks, pulses and lookups are too frequent for INFO.
func accessLevel(status int) slog.Level {
	switch {
	case status >= 500:
		return slog.LevelError
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return slog.LevelWarn
	case status >= 400:
		return slog.LevelInfo
	}
	return slog.LevelDebug
}

func withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w}
		start := time.Now()
		next.ServeHTTP(sw, r)
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		slog.Log(r.Context(), accessLevel(sw.status), "HTTP request",
			"method", r.Method, "path", r.URL.Path, "status", sw.status,
			"elapsed_ms", elapsedMS(start), "bytes", sw.bytes, "remote", remoteAddr(r))
	})
}

func requestTokenID(req mcp.Request) string {
	if req == nil {
		return ""
	}
	if extra := req.GetExtra(); extra != nil && extra.TokenInfo != nil {
		return extra.TokenInfo.UserID
	}
	return ""
}

// logMCPRequests logs every MCP method except tools/call, which wrap logs
// with the tool's own outcome.
func logMCPRequests(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method == "tools/call" {
			return next(ctx, method, req)
		}
		start := time.Now()
		res, err := next(ctx, method, req)
		attrs := []any{"method", method, "token_id", requestTokenID(req), "elapsed_ms", elapsedMS(start)}
		if extra := req.GetExtra(); extra != nil && extra.Header != nil {
			attrs = append(attrs, "user_agent", extra.Header.Get("User-Agent"))
		}
		if init, ok := req.GetParams().(*mcp.InitializeParams); ok && init != nil {
			attrs = append(attrs, "protocol", init.ProtocolVersion)
			if c := init.ClientInfo; c != nil {
				attrs = append(attrs, "client", c.Name, "client_version", c.Version)
			}
		}
		switch {
		case err != nil:
			slog.Warn("MCP request failed", append(attrs, "err", err)...)
		case strings.HasPrefix(method, "notifications/"):
			slog.Debug("MCP request", attrs...)
		default:
			slog.Info("MCP request", attrs...)
		}
		return res, err
	}
}

// toolArgs is implemented by tool inputs worth logging. Tool outputs are
// never logged: allocate returns a private key.
type toolArgs interface{ logArgs() []any }

func (in AllocateInput) logArgs() []any { return []any{"config", in.Config} }
func (in MachineInput) logArgs() []any  { return []any{"machine_id", in.MachineID} }
func (in KeepaliveInput) logArgs() []any {
	if in.Minutes == nil {
		return []any{"machine_id", in.MachineID}
	}
	return []any{"machine_id", in.MachineID, "minutes", *in.Minutes}
}

func logToolCall(tool string, req *mcp.CallToolRequest, in any, start time.Time, err error) {
	attrs := []any{"tool", tool}
	if tok, terr := tokenFrom(req); terr == nil {
		attrs = append(attrs, "token_id", tok.ID)
	}
	if la, ok := in.(toolArgs); ok {
		attrs = append(attrs, la.logArgs()...)
	}
	attrs = append(attrs, "elapsed_ms", elapsedMS(start))
	var te *toolError
	switch {
	case err == nil:
		slog.Info("Tool call", append(attrs, "code", "ok")...)
	case errors.As(err, &te):
		slog.Warn("Tool call refused", append(attrs, "code", te.Code, "reason", te.Message)...)
	case errors.Is(err, context.Canceled):
		slog.Warn("Tool call cancelled by client", attrs...)
	default:
		slog.Error("Tool call failed", append(attrs, "code", codeInternal, "err", err)...)
	}
}

// podAttr describes the pod the reaper judged a machine by.
func podAttr(pod *internal.Pod) slog.Attr {
	if pod == nil {
		return slog.String("pod", "missing")
	}
	attrs := []any{"phase", pod.Phase, "node", pod.NodeName}
	if !pod.CreationTime.IsZero() {
		attrs = append(attrs, "age", time.Since(pod.CreationTime).Round(time.Second))
	}
	if pod.Reason != "" {
		attrs = append(attrs, "reason", pod.Reason)
	}
	for _, c := range pod.Containers {
		if c.Waiting {
			attrs = append(attrs, "waiting", c.WaitingReason)
			break
		}
	}
	return slog.Group("pod", attrs...)
}

// logFleetStatus is the heartbeat: it shows the reaper, the database and
// Kubernetes are all reachable, and what the fleet looks like.
func (a *App) logFleetStatus(ctx context.Context, machines, pods int) {
	now := a.Now()
	if !a.lastFleetStatus.IsZero() && now.Sub(a.lastFleetStatus) < fleetStatusEvery {
		return
	}
	a.lastFleetStatus = now
	attrs := []any{
		"machines", machines, "pods", pods,
		"lookups", a.counters.lookups.Swap(0), "lookups_denied", a.counters.lookupsDenied.Swap(0),
		"pulses", a.counters.pulses.Swap(0),
	}
	for _, c := range a.Config.MachineConfigs() {
		capacity, err := a.Kube.AvailableSlots(ctx, c.Selector)
		if err != nil {
			slog.Warn("Capacity check failed", "config", c.Name, "err", err)
			continue
		}
		attrs = append(attrs, slog.Group(c.Name, "free", max(capacity.Available, 0), "total", capacity.Total))
	}
	slog.Info("Fleet status", attrs...)
}
