// SPDX-License-Identifier: MIT

package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

const (
	maxLookupFingerprints = 256
	maxAPIBody            = 64 << 10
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

// handleLookup serves the jumpbox key lookup. The jumpbox fails closed on any non-200, so errors
// here only ever deny access.
func (a *App) handleLookup(w http.ResponseWriter, r *http.Request) {
	tok := bearerToken(r)
	if tok == "" || subtle.ConstantTimeCompare(hashToken(tok), a.Config.JBTokenHash) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req lookupRequest
	if !decodeBody(w, r, &req) {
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
