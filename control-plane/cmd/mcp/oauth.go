// SPDX-License-Identifier: MIT

package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

const (
	oauthRequestTTL = 10 * time.Minute
	oauthCodeTTL    = time.Minute
	accessTokenTTL  = time.Hour
	refreshTokenTTL = 30 * 24 * time.Hour
	// Registration is open to anyone, so a client that never completed a
	// sign-in, or whose last grant expired, is dropped after this long.
	oauthClientIdleTTL = 30 * 24 * time.Hour

	maxRedirectURIs   = 5
	maxClientNameLen  = 100
	maxClientStateLen = 512

	refreshTokenPrefix = "riscv_runner_refresh_"
	// The __Host- prefix makes browsers refuse the cookie unless it is
	// Secure, host-only and set by this origin.
	browserCookie = "__Host-rise-riscv-runner-oauth"

	pathProtectedResource = "/.well-known/oauth-protected-resource"
	pathGitHubCallback    = "/oauth/github/callback"
	pathConsent           = "/oauth/consent"
)

func (a *App) resourceURL() string       { return a.Config.PublicURL + "/mcp" }
func (a *App) githubCallbackURL() string { return a.Config.PublicURL + pathGitHubCallback }

func (a *App) resourceMetadataURL() string {
	return a.Config.PublicURL + pathProtectedResource + "/mcp"
}

func (a *App) oauthRoutes(mux *http.ServeMux) {
	prm := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               a.resourceURL(),
		AuthorizationServers:   []string{a.Config.PublicURL},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "RISE RISC-V Runners",
	})
	mux.Handle(pathProtectedResource, prm)
	mux.Handle(pathProtectedResource+"/mcp", prm)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", a.handleServerMetadata)
	mux.HandleFunc("POST /oauth/register", a.handleRegister)
	mux.HandleFunc("GET /oauth/authorize", a.handleAuthorize)
	mux.HandleFunc("GET "+pathGitHubCallback, a.handleGitHubCallback)
	mux.HandleFunc("GET "+pathConsent, a.handleConsentPage)
	mux.HandleFunc("POST "+pathConsent, a.handleConsent)
	mux.HandleFunc("POST /oauth/token", a.handleToken)
}

func (a *App) handleServerMetadata(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         a.Config.PublicURL,
		"authorization_endpoint":                         a.Config.PublicURL + "/oauth/authorize",
		"token_endpoint":                                 a.Config.PublicURL + "/oauth/token",
		"registration_endpoint":                          a.Config.PublicURL + "/oauth/register",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token", grantTypeJWTBearer},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"authorization_response_iss_parameter_supported": true,
	})
}

func oauthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

func newSecret(prefix string) (string, []byte, error) { return newBearerToken(prefix) }

func isLoopback(u *url.URL) bool {
	h := u.Hostname()
	return u.Scheme == "http" && (h == "localhost" || h == "127.0.0.1" || h == "::1")
}

// oauthRedirectURIs are the callbacks of the agents that do not sign in over
// loopback. A registration naming any other callback is refused whole, so an
// agent needs every callback it registers here, not only the one it uses.
var oauthRedirectURIs = []string{
	// Claude web, desktop and mobile.
	"https://claude.ai/api/mcp/auth_callback",
	// ChatGPT.
	"https://chatgpt.com/connector_platform_oauth_redirect",
	// Antigravity, then its Remote Agents.
	"https://antigravity.google/oauth-callback",
	"https://antigravity.google.com/oauth/callback",
	// Cursor.
	"https://www.cursor.com/agents/mcp/oauth/callback",
	"cursor://anysphere.cursor-mcp/oauth/callback",
	// VS Code.
	"https://vscode.dev/redirect",
	"https://insiders.vscode.dev/redirect",
}

// validRedirectURI limits where an authorization code can be sent: to the
// user's own machine, or to a callback the operator listed.
func (a *App) validRedirectURI(raw string) bool {
	if slices.Contains(a.Config.OAuthRedirectURIs, raw) {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && u.Fragment == "" && u.User == nil && isLoopback(u)
}

// redirectMatches ignores the port of a loopback URI: native clients listen
// on a port chosen at each sign-in (RFC 8252 section 7.3).
func redirectMatches(registered, got string) bool {
	if registered == got {
		return true
	}
	r, err1 := url.Parse(registered)
	g, err2 := url.Parse(got)
	return err1 == nil && err2 == nil && isLoopback(r) && isLoopback(g) &&
		r.Hostname() == g.Hostname() && r.Path == g.Path && r.RawQuery == g.RawQuery
}

func (a *App) redirectAllowed(c internal.MCPOAuthClient, got string) bool {
	return a.validRedirectURI(got) && slices.ContainsFunc(c.RedirectURIs, func(reg string) bool {
		return redirectMatches(reg, got)
	})
}

func (a *App) isResource(raw string) bool {
	raw = strings.TrimRight(raw, "/")
	return raw == a.resourceURL() || raw == a.Config.PublicURL
}

type registerRequest struct {
	ClientName   string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
}

func (a *App) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > maxRedirectURIs {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "want 1 to 5 redirect_uris")
		return
	}
	for _, u := range req.RedirectURIs {
		if !a.validRedirectURI(u) {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri",
				"redirect_uris must be http://localhost or http://127.0.0.1 URLs")
			return
		}
	}
	name := strings.TrimSpace(req.ClientName)
	if name == "" {
		name = "MCP client"
	}
	if len(name) > maxClientNameLen {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "client_name is too long")
		return
	}
	id, _, err := newSecret("")
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	c := internal.MCPOAuthClient{ID: id, Name: name, RedirectURIs: req.RedirectURIs, CreatedAt: a.Now()}
	if err := a.DB.InsertOAuthClient(r.Context(), c); err != nil {
		slog.Error("OAuth client insert failed", "err", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	slog.Info("OAuth client registered", "client_id", c.ID, "client_name", c.Name,
		"redirect_uris", c.RedirectURIs, "remote", remoteAddr(r))
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  c.ID,
		"client_id_issued_at":        c.CreatedAt.Unix(),
		"client_name":                c.Name,
		"redirect_uris":              c.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// redirectToClient ends the browser part of a sign-in, with a code or an error.
func (a *App) redirectToClient(w http.ResponseWriter, r *http.Request, redirectURI, clientState string, params url.Values) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	q := u.Query()
	for k, v := range params {
		q[k] = v
	}
	if clientState != "" {
		q.Set("state", clientState)
	}
	q.Set("iss", a.Config.PublicURL)
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

func oauthFailure(code, description string) url.Values {
	return url.Values{"error": {code}, "error_description": {description}}
}

// browserID returns the value of the cookie that ties a sign-in to the
// browser that started it. An existing value is kept, so two sign-ins in one
// browser do not break each other, and its lifetime starts over.
func browserID(w http.ResponseWriter, r *http.Request) (string, error) {
	var v string
	if c, err := r.Cookie(browserCookie); err == nil && len(c.Value) >= 32 {
		v = c.Value
	} else if v, _, err = newSecret(""); err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name: browserCookie, Value: v, Path: "/", Secure: true, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: int(oauthRequestTTL.Seconds()),
	})
	return v, nil
}

func (a *App) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	client, ok, err := a.DB.GetOAuthClient(r.Context(), q.Get("client_id"))
	if err != nil {
		slog.Error("OAuth client lookup failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// An unknown client or redirect URI is never redirected to.
	if !ok {
		http.Error(w, "Unknown client. Remove this MCP server from the agent, add it again, and reconnect.",
			http.StatusBadRequest)
		return
	}
	redirectURI, clientState := q.Get("redirect_uri"), q.Get("state")
	if !a.redirectAllowed(client, redirectURI) {
		http.Error(w, "redirect_uri is not registered for this client", http.StatusBadRequest)
		return
	}
	if len(clientState) > maxClientStateLen {
		http.Error(w, "state is too long", http.StatusBadRequest)
		return
	}
	fail := func(code, description string) {
		a.redirectToClient(w, r, redirectURI, clientState, oauthFailure(code, description))
	}
	challenge := q.Get("code_challenge")
	switch {
	case q.Get("response_type") != "code":
		fail("unsupported_response_type", "response_type must be code")
		return
	case q.Get("code_challenge_method") != "S256" || len(challenge) != base64.RawURLEncoding.EncodedLen(sha256.Size):
		fail("invalid_request", "PKCE with code_challenge_method=S256 is required")
		return
	case q.Get("resource") != "" && !a.isResource(q.Get("resource")):
		fail("invalid_target", "resource must be "+a.resourceURL())
		return
	}

	state, stateHash, err := newSecret("")
	if err != nil {
		fail("server_error", "internal error")
		return
	}
	browser, err := browserID(w, r)
	if err != nil {
		fail("server_error", "internal error")
		return
	}
	err = a.DB.InsertOAuthRequest(r.Context(), internal.MCPOAuthRequest{
		StateHash:     stateHash,
		BrowserHash:   hashToken(browser),
		ClientID:      client.ID,
		RedirectURI:   redirectURI,
		ClientState:   clientState,
		CodeChallenge: challenge,
		ExpiresAt:     a.Now().Add(oauthRequestTTL),
	})
	if err != nil {
		slog.Error("OAuth request insert failed", "err", err)
		fail("server_error", "internal error")
		return
	}
	http.Redirect(w, r, a.Login.AuthorizeURL(state, a.githubCallbackURL()), http.StatusFound)
}

const signInGone = "This sign-in has expired or was started in another browser. Start again from the agent."

// pendingRequest loads the sign-in named by state, only for the browser
// that started it.
func (a *App) pendingRequest(w http.ResponseWriter, r *http.Request, state string) (internal.MCPOAuthRequest, bool) {
	c, err := r.Cookie(browserCookie)
	if state == "" || err != nil {
		http.Error(w, signInGone, http.StatusBadRequest)
		return internal.MCPOAuthRequest{}, false
	}
	req, ok, err := a.DB.GetOAuthRequest(r.Context(), hashToken(state), a.Now())
	if err != nil {
		slog.Error("OAuth request lookup failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return internal.MCPOAuthRequest{}, false
	}
	if !ok || subtle.ConstantTimeCompare(req.BrowserHash, hashToken(c.Value)) != 1 {
		http.Error(w, signInGone, http.StatusBadRequest)
		return internal.MCPOAuthRequest{}, false
	}
	return req, true
}

func consentURL(state string) string {
	return pathConsent + "?" + url.Values{"state": {state}}.Encode()
}

func (a *App) handleGitHubCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	req, ok := a.pendingRequest(w, r, state)
	if !ok {
		return
	}
	if req.TokenID != "" {
		http.Redirect(w, r, consentURL(state), http.StatusSeeOther)
		return
	}
	ctx := r.Context()
	deny := func(description string) {
		if err := a.DB.DeleteOAuthRequest(ctx, req.StateHash); err != nil {
			slog.Warn("OAuth request delete failed", "err", err)
		}
		a.redirectToClient(w, r, req.RedirectURI, req.ClientState, oauthFailure("access_denied", description))
	}
	if q.Get("error") != "" || q.Get("code") == "" {
		deny("GitHub sign-in was cancelled")
		return
	}
	id, err := a.Login.Identify(ctx, q.Get("code"), a.githubCallbackURL())
	if err != nil {
		slog.Error("GitHub sign-in failed", "err", err)
		http.Error(w, "GitHub sign-in failed. Start again from the agent.", http.StatusBadGateway)
		return
	}
	tok, err := a.DB.EnsureGitHubToken(ctx, id.ID, id.Login)
	if err != nil {
		slog.Error("GitHub user lookup failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if tok.Disabled {
		slog.Warn("OAuth sign-in refused", "token_id", tok.ID, "github_id", id.ID, "github_login", id.Login,
			"client_id", req.ClientID, "remote", remoteAddr(r))
		deny("GitHub user " + id.Login + " is not allowed to use this service")
		return
	}
	if ok, err := a.DB.SetOAuthRequestUser(ctx, req.StateHash, tok.ID, id.Login, a.Now()); err != nil || !ok {
		if err != nil {
			slog.Error("OAuth request update failed", "err", err)
		}
		http.Error(w, signInGone, http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, consentURL(state), http.StatusSeeOther)
}

var consentPage = template.Must(template.New("consent").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>RISE RISC-V Runners</title>
<style>
body { font-family: system-ui, sans-serif; max-width: 32rem; margin: 4rem auto; padding: 0 1rem; line-height: 1.5; }
code { word-break: break-all; }
button { font: inherit; padding: 0.5rem 1.25rem; margin-right: 0.5rem; cursor: pointer; }
</style>
</head>
<body>
<h1>RISE RISC-V Runners</h1>
<p>Signed in to GitHub as <strong>{{.Login}}</strong>.</p>
<p><strong>{{.ClientName}}</strong> asks to allocate RISC-V machines on your behalf.
It will receive access at <code>{{.RedirectURI}}</code>.</p>
<p>Approve only if you started this from your own AI agent.</p>
<form method="post" action="{{.Action}}">
<input type="hidden" name="state" value="{{.State}}">
<button type="submit" name="action" value="approve">Approve</button>
<button type="submit" name="action" value="deny">Deny</button>
</form>
</body>
</html>
`))

func (a *App) handleConsentPage(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	req, ok := a.pendingRequest(w, r, state)
	if !ok {
		return
	}
	client, found, err := a.DB.GetOAuthClient(r.Context(), req.ClientID)
	if err != nil {
		slog.Error("OAuth client lookup failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if req.TokenID == "" || !found {
		http.Error(w, signInGone, http.StatusBadRequest)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	// No form-action: Chrome applies it to the redirect that follows the
	// form post, which goes to the agent's own callback.
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	err = consentPage.Execute(w, map[string]string{
		"Login": req.GitHubLogin, "ClientName": client.Name, "RedirectURI": req.RedirectURI,
		"Action": pathConsent, "State": state,
	})
	if err != nil {
		slog.Debug("Write consent page failed", "err", err)
	}
}

// handleConsent turns the user's click into an authorization code. A page of
// another site cannot post here for the user: the cookie is SameSite and the
// state is known only to the consent page.
func (a *App) handleConsent(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAPIBody)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	req, ok := a.pendingRequest(w, r, r.PostForm.Get("state"))
	if !ok {
		return
	}
	ctx := r.Context()
	if r.PostForm.Get("action") != "approve" {
		if err := a.DB.DeleteOAuthRequest(ctx, req.StateHash); err != nil {
			slog.Warn("OAuth request delete failed", "err", err)
		}
		slog.Info("OAuth consent denied", "token_id", req.TokenID, "client_id", req.ClientID)
		a.redirectToClient(w, r, req.RedirectURI, req.ClientState,
			oauthFailure("access_denied", "the user denied the request"))
		return
	}
	code, codeHash, err := newSecret("")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	now := a.Now()
	if ok, err := a.DB.SetOAuthRequestCode(ctx, req.StateHash, codeHash, now.Add(oauthCodeTTL), now); err != nil || !ok {
		if err != nil {
			slog.Error("OAuth request update failed", "err", err)
		}
		http.Error(w, signInGone, http.StatusBadRequest)
		return
	}
	slog.Info("OAuth consent given", "token_id", req.TokenID, "github_login", req.GitHubLogin,
		"client_id", req.ClientID, "remote", remoteAddr(r))
	a.redirectToClient(w, r, req.RedirectURI, req.ClientState, url.Values{"code": {code}})
}

func pkceMatches(challenge, verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

func (a *App) handleToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAPIBody)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "malformed request")
		return
	}
	form := r.PostForm
	if res := form.Get("resource"); res != "" && !a.isResource(res) {
		oauthError(w, http.StatusBadRequest, "invalid_target", "resource must be "+a.resourceURL())
		return
	}
	if form.Get("grant_type") == grantTypeJWTBearer {
		a.handleWorkflowToken(w, r, form)
		return
	}
	access, accessHash, err1 := newSecret(agentTokenPrefix)
	refresh, refreshHash, err2 := newSecret(refreshTokenPrefix)
	if err1 != nil || err2 != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	now, ctx := a.Now(), r.Context()
	grant := internal.MCPOAuthGrant{
		ClientID:         form.Get("client_id"),
		AccessHash:       accessHash,
		AccessExpiresAt:  now.Add(accessTokenTTL),
		RefreshHash:      refreshHash,
		RefreshExpiresAt: now.Add(refreshTokenTTL),
	}

	switch form.Get("grant_type") {
	case "authorization_code":
		req, ok, err := a.DB.TakeOAuthRequestByCode(ctx, hashToken(form.Get("code")), now)
		if err != nil {
			slog.Error("OAuth code lookup failed", "err", err)
			oauthError(w, http.StatusInternalServerError, "server_error", "internal error")
			return
		}
		redirectURI := form.Get("redirect_uri")
		if !ok || req.ClientID != grant.ClientID || (redirectURI != "" && redirectURI != req.RedirectURI) ||
			!pkceMatches(req.CodeChallenge, form.Get("code_verifier")) {
			slog.Warn("OAuth code refused", "known", ok, "client_id", grant.ClientID, "remote", remoteAddr(r))
			oauthError(w, http.StatusBadRequest, "invalid_grant", "invalid or expired authorization code")
			return
		}
		grant.TokenID = req.TokenID
		if err := a.DB.InsertOAuthGrant(ctx, grant, now); err != nil {
			slog.Error("OAuth grant insert failed", "token_id", grant.TokenID, "err", err)
			oauthError(w, http.StatusInternalServerError, "server_error", "internal error")
			return
		}
		slog.Info("OAuth tokens issued", "token_id", grant.TokenID, "github_login", req.GitHubLogin,
			"client_id", grant.ClientID, "remote", remoteAddr(r))
	case "refresh_token":
		ok, err := a.DB.RotateOAuthGrant(ctx, hashToken(form.Get("refresh_token")), grant, now)
		if err != nil {
			slog.Error("OAuth grant rotation failed", "err", err)
			oauthError(w, http.StatusInternalServerError, "server_error", "internal error")
			return
		}
		if !ok {
			slog.Warn("OAuth refresh refused", "client_id", grant.ClientID, "remote", remoteAddr(r))
			oauthError(w, http.StatusBadRequest, "invalid_grant", "invalid or expired refresh token")
			return
		}
		slog.Debug("OAuth tokens refreshed", "client_id", grant.ClientID)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type",
			"grant_type must be authorization_code, refresh_token or "+grantTypeJWTBearer)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(accessTokenTTL.Seconds()),
		"refresh_token": refresh,
	})
}
