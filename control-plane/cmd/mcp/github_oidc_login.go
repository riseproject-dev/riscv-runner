// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

const (
	grantTypeJWTBearer = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	// workflowClientID owns the grants of workflow runs, which register no
	// client of their own.
	workflowClientID = "github-actions"

	// A workflow cannot refresh its token, so it lasts as long as a job on a
	// GitHub-hosted runner can.
	workflowTokenTTL = 6 * time.Hour

	actionsIssuer  = "https://token.actions.githubusercontent.com"
	actionsJWKSURL = actionsIssuer + "/.well-known/jwks"
	// An unknown key ID triggers a new download of the keys, so anyone can
	// cause one: at most this often.
	jwksMinRefresh = time.Minute
	// A run that presents its OIDC token on each call would otherwise cost
	// one request to GitHub per call. Uninstalling the App takes this long
	// to cut such a run off.
	installationTTL = 5 * time.Minute
)

// errWorkflowRefused is a run that may not have a token. Its message goes to
// the workflow's log; any other error is ours or GitHub's.
var errWorkflowRefused = errors.New("workflow refused")

// WorkflowRun is the workflow run a token is issued to. The owner is the
// principal: its ID is stable, its login is not.
type WorkflowRun struct {
	Repository string
	Owner      string
	OwnerID    int64
	RunID      string
	// Expires is when the assertion stops being valid.
	Expires time.Time
}

// WorkflowProvider identifies the workflow run behind an assertion, and
// refuses those of repositories that did not opt in.
type WorkflowProvider interface {
	IdentifyWorkflow(ctx context.Context, assertion, audience string) (WorkflowRun, error)
}

var repositoryRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// GitHubActions accepts the OIDC token of a GitHub Actions run whose
// repository has the sign-in App installed.
type GitHubActions struct {
	HTTP internal.HTTPDoer
	Now  func() time.Time
	// ClientID and Key authenticate as the App. The App has no permission,
	// so they only tell where it is installed.
	ClientID string
	Key      *rsa.PrivateKey
	Issuer   string
	JWKSURL  string
	APIURL   string

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
	// installed is the account that installed the App for a repository, and
	// when GitHub said so. A repository without the App is asked about again.
	installed map[string]installedApp
}

type installedApp struct {
	accountID int64
	at        time.Time
}

func NewGitHubActions(clientID string, key *rsa.PrivateKey) *GitHubActions {
	return &GitHubActions{
		HTTP:     &http.Client{Timeout: 10 * time.Second},
		Now:      time.Now,
		ClientID: clientID,
		Key:      key,
		Issuer:   actionsIssuer,
		JWKSURL:  actionsJWKSURL,
		APIURL:   "https://api.github.com",
	}
}

func (g *GitHubActions) IdentifyWorkflow(ctx context.Context, assertion, audience string) (WorkflowRun, error) {
	claims := jwt.MapClaims{}
	var keyErr error
	_, err := jwt.NewParser(
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(g.Issuer),
		jwt.WithAudience(audience),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(g.Now),
	).ParseWithClaims(assertion, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		key, err := g.signingKey(ctx, kid)
		if err != nil {
			keyErr = err
		}
		return key, err
	})
	if keyErr != nil {
		return WorkflowRun{}, keyErr
	}
	if err != nil {
		return WorkflowRun{}, fmt.Errorf("%w: not a valid GitHub Actions token for audience %s: %v", errWorkflowRefused, audience, err)
	}
	run := WorkflowRun{
		Repository: claimString(claims, "repository"),
		Owner:      claimString(claims, "repository_owner"),
		RunID:      claimString(claims, "run_id"),
	}
	run.OwnerID, _ = strconv.ParseInt(claimString(claims, "repository_owner_id"), 10, 64)
	if !repositoryRE.MatchString(run.Repository) || run.Owner == "" || run.OwnerID <= 0 {
		return WorkflowRun{}, fmt.Errorf("%w: token names no repository", errWorkflowRefused)
	}
	if exp, err := claims.GetExpirationTime(); err == nil && exp != nil {
		run.Expires = exp.Time
	}
	accountID, installed, err := g.installation(ctx, run.Repository)
	if err != nil {
		return WorkflowRun{}, err
	}
	if !installed || accountID != run.OwnerID {
		return WorkflowRun{}, fmt.Errorf("%w: the GitHub App is not installed on %s", errWorkflowRefused, run.Repository)
	}
	return run, nil
}

func (g *GitHubActions) installation(ctx context.Context, repository string) (int64, bool, error) {
	g.mu.Lock()
	known, ok := g.installed[repository]
	g.mu.Unlock()
	if ok && g.Now().Sub(known.at) < installationTTL {
		return known.accountID, true, nil
	}
	accountID, installed, err := g.lookupInstallation(ctx, repository)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil || !installed {
		delete(g.installed, repository)
		return accountID, installed, err
	}
	if g.installed == nil {
		g.installed = map[string]installedApp{}
	}
	g.installed[repository] = installedApp{accountID: accountID, at: g.Now()}
	return accountID, true, nil
}

// claimString reads a claim GitHub sends as a string or as a number.
func claimString(claims jwt.MapClaims, name string) string {
	switch v := claims[name].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatInt(int64(v), 10)
	}
	return ""
}

var errUnknownSigningKey = fmt.Errorf("%w: token signed with an unknown key", errWorkflowRefused)

func (g *GitHubActions) signingKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if key, ok := g.keys[kid]; ok {
		return key, nil
	}
	if !g.fetchedAt.IsZero() && g.Now().Sub(g.fetchedAt) < jwksMinRefresh {
		return nil, errUnknownSigningKey
	}
	keys, err := g.fetchKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch signing keys: %w", err)
	}
	g.keys, g.fetchedAt = keys, g.Now()
	if key, ok := keys[kid]; ok {
		return key, nil
	}
	return nil, errUnknownSigningKey
}

func (g *GitHubActions) fetchKeys(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if status, err := g.getJSON(ctx, g.JWKSURL, "", &set); err != nil || status != http.StatusOK {
		return nil, fmt.Errorf("status %d: %v", status, err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if k.Kty != "RSA" || k.Kid == "" || err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	if len(keys) == 0 {
		return nil, errors.New("no usable key")
	}
	return keys, nil
}

// lookupInstallation asks GitHub, as the App, which account installed it for
// the repository.
func (g *GitHubActions) lookupInstallation(ctx context.Context, repository string) (int64, bool, error) {
	now := g.Now()
	appJWT, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": g.ClientID,
		// Backdated for clock drift, as GitHub recommends.
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(5 * time.Minute).Unix(),
	}).SignedString(g.Key)
	if err != nil {
		return 0, false, fmt.Errorf("sign app token: %w", err)
	}
	owner, name, _ := strings.Cut(repository, "/")
	owner = url.PathEscape(owner)
	accountID, installed, found, err := g.getInstallation(ctx, appJWT, "/repos/"+owner+"/"+url.PathEscape(name), false)
	if err != nil || found {
		return accountID, installed, err
	}
	// An App without repository permissions has no repositories attached,
	// so its installation is only visible on the account. One with such
	// permissions keeps the choice of repositories made at installation.
	for _, account := range []string{"/orgs/" + owner, "/users/" + owner} {
		accountID, installed, found, err = g.getInstallation(ctx, appJWT, account, true)
		if err != nil || found {
			return accountID, installed, err
		}
	}
	return 0, false, nil
}

func (g *GitHubActions) getInstallation(ctx context.Context, appJWT, of string, wholeAccount bool) (accountID int64, installed, found bool, err error) {
	var inst struct {
		Account struct {
			ID int64 `json:"id"`
		} `json:"account"`
		Permissions map[string]string `json:"permissions"`
		SuspendedAt *string           `json:"suspended_at"`
	}
	status, err := g.getJSON(ctx, g.APIURL+of+"/installation", appJWT, &inst)
	switch {
	case status == http.StatusNotFound:
		return 0, false, false, nil
	case err != nil || status != http.StatusOK:
		return 0, false, false, fmt.Errorf("installation lookup for %s: status %d: %v", of, status, err)
	}
	installed = inst.SuspendedAt == nil && (!wholeAccount || len(inst.Permissions) == 0)
	return inst.Account.ID, installed, true, nil
}

func (g *GitHubActions) getJSON(ctx context.Context, endpoint, bearer string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		return resp.StatusCode, err
	}
	return resp.StatusCode, json.Unmarshal(body, out)
}

// isWorkflowAssertion tells a JWT from the opaque tokens mcp issues.
func isWorkflowAssertion(token string) bool {
	return !strings.HasPrefix(token, agentTokenPrefix) && strings.Count(token, ".") == 2
}

// workflowToken is the row of the account that owns the repository of the
// run: the principal of a workflow.
func (a *App) workflowToken(ctx context.Context, assertion string) (WorkflowRun, internal.MCPToken, error) {
	run, err := a.Workflows.IdentifyWorkflow(ctx, assertion, a.resourceURL())
	if err != nil {
		return WorkflowRun{}, internal.MCPToken{}, err
	}
	tok, err := a.DB.EnsureGitHubToken(ctx, run.OwnerID, run.Owner)
	if err != nil {
		return run, internal.MCPToken{}, fmt.Errorf("token row of %d: %w", run.OwnerID, err)
	}
	if tok.Disabled {
		return run, tok, fmt.Errorf("%w: this account may not use the service", errWorkflowRefused)
	}
	return run, tok, nil
}

// verifyWorkflowAssertion accepts the OIDC token of a run as the bearer of
// /mcp, for clients that send it as is and cannot exchange it first.
func (a *App) verifyWorkflowAssertion(ctx context.Context, assertion string, r *http.Request) (*auth.TokenInfo, error) {
	run, tok, err := a.workflowToken(ctx, assertion)
	if errors.Is(err, errWorkflowRefused) {
		slog.Warn("Workflow assertion rejected", "err", err, "repository", run.Repository, "remote", remoteAddr(r))
		return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
	}
	if err != nil {
		slog.Error("Workflow identification failed", "err", err)
		return nil, fmt.Errorf("workflow identification: %w", err)
	}
	slog.Debug("Workflow assertion accepted", "token_id", tok.ID, "repository", run.Repository, "run_id", run.RunID)
	return &auth.TokenInfo{UserID: tok.ID, Expiration: run.Expires, Extra: map[string]any{"token": tok}}, nil
}

// handleWorkflowToken exchanges the OIDC token of a GitHub Actions run for an
// access token of the account that owns the repository. There is no refresh
// token: a run asks again.
func (a *App) handleWorkflowToken(w http.ResponseWriter, r *http.Request, form url.Values) {
	ctx, now := r.Context(), a.Now()
	run, tok, err := a.workflowToken(ctx, form.Get("assertion"))
	if errors.Is(err, errWorkflowRefused) {
		slog.Warn("Workflow token refused", "err", err, "repository", run.Repository, "remote", remoteAddr(r))
		oauthError(w, http.StatusBadRequest, "invalid_grant", err.Error())
		return
	}
	if err != nil {
		slog.Error("Workflow identification failed", "err", err)
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "could not identify the workflow, retry later")
		return
	}
	access, accessHash, err1 := newSecret(agentTokenPrefix)
	// The grants table wants a refresh token. Nobody learns this one.
	_, unusedHash, err2 := newSecret(refreshTokenPrefix)
	if err1 != nil || err2 != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	client := internal.MCPOAuthClient{ID: workflowClientID, Name: "GitHub Actions", RedirectURIs: []string{}, CreatedAt: now}
	grant := internal.MCPOAuthGrant{
		TokenID:          tok.ID,
		ClientID:         client.ID,
		AccessHash:       accessHash,
		AccessExpiresAt:  now.Add(workflowTokenTTL),
		RefreshHash:      unusedHash,
		RefreshExpiresAt: now.Add(workflowTokenTTL),
	}
	err = a.DB.InsertOAuthClient(ctx, client)
	if err == nil {
		err = a.DB.InsertOAuthGrant(ctx, grant, now)
	}
	if err != nil {
		slog.Error("Workflow grant insert failed", "token_id", tok.ID, "err", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	slog.Info("Workflow token issued", "token_id", tok.ID, "repository", run.Repository, "run_id", run.RunID,
		"remote", remoteAddr(r))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access,
		"token_type":   "Bearer",
		"expires_in":   int(workflowTokenTTL.Seconds()),
	})
}
