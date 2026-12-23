// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ErrMachineGone is the allocation service answering 410: the machine is finished or failed, so the pod
// exits cleanly and the AS deletes it.
var ErrMachineGone = errors.New("machine has ended (410)")

// AuthError is the allocation service answering 401 or 403. Retrying cannot fix it.
type AuthError struct{ Status int }

func (e *AuthError) Error() string {
	return fmt.Sprintf("allocation service rejected the pod token (%d)", e.Status)
}

func isFatal(err error) bool {
	var ae *AuthError
	return errors.Is(err, ErrMachineGone) || errors.As(err, &ae)
}

// exitCode maps the error that ended the entrypoint to its exit status.
func exitCode(err error) int {
	if err == nil || errors.Is(err, ErrMachineGone) {
		return 0
	}
	return 1
}

type API struct {
	BaseURL string
	Token   string
	PodName string
	Client  *http.Client
}

func newAPI(cfg Config, token string) *API {
	return &API{
		BaseURL: strings.TrimRight(cfg.ASURL, "/"),
		Token:   token,
		PodName: cfg.PodName,
		Client:  &http.Client{Timeout: 10 * time.Second},
	}
}

func (a *API) Ready(ctx context.Context) error {
	return a.post(ctx, "/runner/v1/ready", map[string]any{"pod_name": a.PodName})
}

func (a *API) Pulse(ctx context.Context, bytesIn, bytesOut int64) error {
	return a.post(ctx, "/runner/v1/pulse", map[string]any{
		"pod_name": a.PodName, "bytes_in": bytesIn, "bytes_out": bytesOut,
	})
}

// post returns nil on 200, ErrMachineGone or *AuthError for the fatal
// statuses, and a plain error for anything a retry might fix.
func (a *API) post(ctx context.Context, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.BaseURL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusGone:
		return ErrMachineGone
	case http.StatusUnauthorized, http.StatusForbidden:
		return &AuthError{Status: resp.StatusCode}
	default:
		return fmt.Errorf("POST %s: %s: %s", path, resp.Status, bytes.TrimSpace(msg))
	}
}
