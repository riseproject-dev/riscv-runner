// SPDX-License-Identifier: MIT

package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

const (
	maxLookupFingerprints = 256
	maxAPIBody            = 64 << 10
	maxLookupClockSkew    = 5 * time.Minute
	maxLookupSignatures   = 8
)

func (a *App) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok"))
	})
	mux.Handle("/mcp", a.mcpHandler())
	if a.Login != nil {
		a.oauthRoutes(mux)
	}
	mux.HandleFunc("POST /jb/v1/lookup", a.handleLookup)
	mux.HandleFunc("POST /runner/v1/ready", a.handleRunner(false))
	mux.HandleFunc("POST /runner/v1/pulse", a.handleRunner(true))
	return withAccessLog(mux)
}

func bearerToken(r *http.Request) string {
	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(tok)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Debug("Write response failed", "err", err)
	}
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAPIBody)).Decode(v); err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return false
	}
	return true
}

type lookupRequest struct {
	Fingerprints []string `json:"fingerprints"`
}

type lookupResponse struct {
	Keys map[string]internal.MCPKeyBinding `json:"keys"`
}

// lookupSigningInput must match the jumpbox. The prefix keeps the signature
// apart from the SSH handshake ones made with the same key.
func lookupSigningInput(stage, timestamp string, body []byte) []byte {
	return fmt.Appendf(nil, "rise-riscv-runner-jb-lookup\n%s\n%s\n%s", stage, timestamp, body)
}

// signedByJumpbox reports whether a jumpbox host key signed this stage, a
// recent timestamp and the body. The jumpbox signs with every host key it
// holds; one trusted signature is enough. The reason is for the log only.
func (a *App) signedByJumpbox(r *http.Request, body []byte) (ok bool, reason string) {
	timestamp := r.Header.Get("X-Jumpbox-Timestamp")
	unix, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false, "missing or malformed timestamp"
	}
	if skew := a.Now().Sub(time.Unix(unix, 0)); skew.Abs() > maxLookupClockSkew {
		return false, fmt.Sprintf("timestamp off by %s", skew.Round(time.Second))
	}
	sigs := r.Header.Values("X-Jumpbox-Signature")
	if len(sigs) == 0 {
		return false, "no signature"
	}
	if len(sigs) > maxLookupSignatures {
		return false, "too many signatures"
	}
	msg := lookupSigningInput(a.Config.Stage(), timestamp, body)
	// Every signature is checked against every key, with no early exit, so
	// timing does not reveal which one matched.
	for _, encoded := range sigs {
		raw, err := base64.StdEncoding.DecodeString(encoded)
		var sig ssh.Signature
		// Verify would accept SHA-1 ssh-rsa signatures.
		if err != nil || ssh.Unmarshal(raw, &sig) != nil || sig.Format == ssh.KeyAlgoRSA {
			continue
		}
		for _, line := range a.Config.JBHostKeys {
			key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
			if err == nil && key.Verify(msg, &sig) == nil {
				ok = true
			}
		}
	}
	if !ok {
		return false, "no signature from a key in MCP_JB_HOST_KEYS for this stage"
	}
	return true, ""
}

// handleLookup serves the jumpbox key lookup. The jumpbox fails closed on any non-200, so errors
// here only ever deny access.
func (a *App) handleLookup(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAPIBody))
	if err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	a.counters.lookups.Add(1)
	if ok, reason := a.signedByJumpbox(r, body); !ok {
		a.counters.lookupsDenied.Add(1)
		slog.Warn("Key lookup rejected", "reason", reason, "signatures", len(r.Header.Values("X-Jumpbox-Signature")),
			"remote", remoteAddr(r))
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req lookupRequest
	if json.Unmarshal(body, &req) != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	if len(req.Fingerprints) == 0 || len(req.Fingerprints) > maxLookupFingerprints {
		http.Error(w, "want 1..256 fingerprints", http.StatusBadRequest)
		return
	}
	keys, err := a.DB.LookupKeys(r.Context(), req.Fingerprints)
	if err != nil {
		slog.Error("Key lookup failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	slog.Debug("Key lookup", "fingerprints", len(req.Fingerprints), "found", len(keys))
	writeJSON(w, http.StatusOK, lookupResponse{Keys: keys})
}

type runnerRequest struct {
	PodName  string `json:"pod_name"`
	BytesIn  int64  `json:"bytes_in"`
	BytesOut int64  `json:"bytes_out"`
}

type runnerResponse struct {
	Status        string `json:"status"`
	LeaseDeadline string `json:"lease_deadline"`
	HardDeadline  string `json:"hard_deadline"`
}

// handleRunner serves the pod readiness API: /ready (pulse=false) and /pulse (pulse=true). The
// pod token alone identifies the machine.
func (a *App) handleRunner(pulse bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearerToken(r)
		if tok == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		m, ok, err := a.DB.GetMachineByPodTokenHash(r.Context(), hashToken(tok))
		if err != nil {
			slog.Error("Pod token lookup failed", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !ok {
			slog.Warn("Unknown pod token on runner API", "path", r.URL.Path, "token_fp", tokenFingerprint(tok),
				"remote", remoteAddr(r))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req runnerRequest
		if !decodeBody(w, r, &req) {
			return
		}
		if req.PodName != m.PodName {
			slog.Warn("Pod name mismatch on runner API", "machine", m, "claimed", req.PodName)
			http.Error(w, "pod_name does not match token", http.StatusForbidden)
			return
		}
		if !m.Status.Active() {
			slog.Info("Runner API call from ended machine", "machine", m, "path", r.URL.Path)
			http.Error(w, "machine ended", http.StatusGone)
			return
		}
		now := a.Now()
		prev := m
		if pulse {
			a.counters.pulses.Add(1)
			m, err = a.DB.RenewLease(r.Context(), m.PodName, now.Add(leaseExtension), true, now)
			if err == nil {
				slog.Debug("Machine pulse", "machine", m, "bytes_in", req.BytesIn, "bytes_out", req.BytesOut,
					"lease_deadline", formatTime(m.LeaseDeadline))
			}
		} else {
			m, err = a.DB.MarkReady(r.Context(), m.PodName, now)
			switch {
			case err != nil:
			case prev.Status != internal.MCPMachineReady:
				slog.Info("Machine ready", "machine", m, "boot", now.Sub(m.CreatedAt).Round(time.Second))
			default:
				slog.Info("Machine tunnel re-registered", "machine", m)
			}
		}
		if errors.Is(err, internal.ErrMCPMachineNotActive) {
			slog.Info("Runner API call from ended machine", "machine", prev, "path", r.URL.Path)
			http.Error(w, "machine ended", http.StatusGone)
			return
		}
		if err != nil {
			slog.Error("Runner API update failed", "machine", prev, "pulse", pulse, "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, runnerResponse{
			Status:        string(m.Status),
			LeaseDeadline: formatTime(m.LeaseDeadline),
			HardDeadline:  formatTime(m.HardDeadline),
		})
	}
}
