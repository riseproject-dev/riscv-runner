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
	mux.HandleFunc("POST /jb/v1/lookup", a.handleLookup)
	mux.HandleFunc("POST /runner/v1/ready", a.handleRunner(false))
	mux.HandleFunc("POST /runner/v1/pulse", a.handleRunner(true))
	return mux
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
// holds; one trusted signature is enough.
func (a *App) signedByJumpbox(r *http.Request, body []byte) bool {
	timestamp := r.Header.Get("X-Jumpbox-Timestamp")
	unix, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || a.Now().Sub(time.Unix(unix, 0)).Abs() > maxLookupClockSkew {
		return false
	}
	sigs := r.Header.Values("X-Jumpbox-Signature")
	if len(sigs) > maxLookupSignatures {
		return false
	}
	msg := lookupSigningInput(a.Config.Stage(), timestamp, body)
	// Every signature is checked against every key, with no early exit, so
	// timing does not reveal which one matched.
	ok := false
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
	return ok
}

// handleLookup serves the jumpbox key lookup. The jumpbox fails closed on any non-200, so errors
// here only ever deny access.
func (a *App) handleLookup(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAPIBody))
	if err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	if !a.signedByJumpbox(r, body) {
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
			http.Error(w, "machine ended", http.StatusGone)
			return
		}
		now := a.Now()
		if pulse {
			m, err = a.DB.RenewLease(r.Context(), m.PodName, now.Add(leaseExtension), true, now)
			slog.Debug("Machine pulse", "machine", m, "bytes_in", req.BytesIn, "bytes_out", req.BytesOut)
		} else {
			wasReady := m.Status == internal.MCPMachineReady
			m, err = a.DB.MarkReady(r.Context(), m.PodName, now)
			if err == nil && !wasReady {
				slog.Info("Machine ready", "machine", m)
			}
		}
		if errors.Is(err, internal.ErrMCPMachineNotActive) {
			http.Error(w, "machine ended", http.StatusGone)
			return
		}
		if err != nil {
			slog.Error("Runner API update failed", "machine", m, "pulse", pulse, "err", err)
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
