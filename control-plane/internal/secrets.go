// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// ScwSecrets reads Scaleway Secret Manager with an IAM API key.
type ScwSecrets struct {
	HTTP    HTTPDoer
	BaseURL string
	Region  string
	Key     string
	// Backoff is the wait before each retry.
	Backoff []time.Duration

	// keySettled stops the retries on 401 and 403. They are only for a key the
	// deploy minted seconds ago, which IAM may not accept at once.
	keySettled atomic.Bool
}

// NewScwSecrets defaults baseURL to the public Scaleway API.
func NewScwSecrets(key, region, baseURL string) *ScwSecrets {
	if baseURL == "" {
		baseURL = "https://api.scaleway.com"
	}
	return &ScwSecrets{
		HTTP:    &http.Client{Timeout: 10 * time.Second},
		BaseURL: strings.TrimRight(baseURL, "/"),
		Region:  region,
		Key:     key,
		Backoff: []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second},
	}
}

func (s *ScwSecrets) Latest(ctx context.Context, id string) (string, error) {
	return s.access(ctx, id, "latest_enabled")
}

func (s *ScwSecrets) Enabled(ctx context.Context, id string) ([]string, error) {
	var list struct {
		Versions []struct {
			Revision uint32 `json:"revision"`
			Status   string `json:"status"`
		} `json:"versions"`
	}
	if err := s.get(ctx, id, "versions?status=enabled&page_size=100", &list); err != nil {
		return nil, fmt.Errorf("list versions: %w", err)
	}
	var revisions []uint32
	for _, v := range list.Versions {
		if v.Status == "enabled" {
			revisions = append(revisions, v.Revision)
		}
	}
	if len(revisions) == 0 {
		return nil, fmt.Errorf("no enabled version")
	}
	slices.Sort(revisions)
	values := make([]string, 0, len(revisions))
	for _, rev := range revisions {
		v, err := s.access(ctx, id, strconv.FormatUint(uint64(rev), 10))
		if err != nil {
			return nil, err
		}
		values = append(values, v)
	}
	return values, nil
}

func (s *ScwSecrets) access(ctx context.Context, id, revision string) (string, error) {
	var out struct {
		Data string `json:"data"`
	}
	if err := s.get(ctx, id, "versions/"+revision+"/access", &out); err != nil {
		return "", fmt.Errorf("access version %s: %w", revision, err)
	}
	data, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return "", fmt.Errorf("access version %s: decode payload: %w", revision, err)
	}
	return string(data), nil
}

func (s *ScwSecrets) get(ctx context.Context, id, path string, out any) error {
	u := fmt.Sprintf("%s/secret-manager/v1beta1/regions/%s/secrets/%s/%s",
		s.BaseURL, url.PathEscape(s.Region), url.PathEscape(id), path)
	for attempt := 0; ; attempt++ {
		retry, err := s.getOnce(ctx, u, out)
		if err == nil || !retry || attempt >= len(s.Backoff) {
			s.keySettled.Store(true)
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.Backoff[attempt]):
		}
	}
}

// getOnce never puts the body of a successful read in an error.
func (s *ScwSecrets) getOnce(ctx context.Context, u string, out any) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("X-Auth-Token", s.Key)
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return true, err
	}
	if resp.StatusCode != http.StatusOK {
		var apiErr struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &apiErr)
		switch {
		case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
			retry = !s.keySettled.Load()
		case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
			retry = true
		}
		return retry, fmt.Errorf("HTTP %d %s", resp.StatusCode, apiErr.Message)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return false, fmt.Errorf("decode response: %w", err)
	}
	return false, nil
}
