// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

const (
	testRedirect = "http://localhost:7777/callback"
	testVerifier = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJK"
)

// fakeLogin stands in for GitHub: the code is the user it signs in.
type fakeLogin struct{ users map[string]Identity }

func (f fakeLogin) AuthorizeURL(state, callbackURL string) string {
	return "https://github.example/authorize?" + url.Values{"state": {state}, "redirect_uri": {callbackURL}}.Encode()
}

func (f fakeLogin) Identify(_ context.Context, code, _ string) (Identity, error) {
	id, ok := f.users[code]
	if !ok {
		return Identity{}, errors.New("bad code")
	}
	return id, nil
}

// newOAuthEnv serves the app with sign-in on, under the server's own URL so
// the metadata it publishes points back at it.
func newOAuthEnv(t *testing.T) *testEnv {
	t.Helper()
	e := newTestEnv(t)
	var h http.Handler
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(e.srv.Close)
	e.app.Config.PublicURL = e.srv.URL
	h = e.app.Routes()
	return e
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// browser is a browser with one cookie jar entry, which does not follow redirects.
type browser struct {
	t      *testing.T
	cookie *http.Cookie
}

func (b *browser) do(method, rawURL string, form url.Values) (*http.Response, string) {
	b.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		b.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if b.cookie != nil {
		req.AddCookie(b.cookie)
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.Name == browserCookie {
			if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
				b.t.Errorf("cookie attributes: %+v", c)
			}
			b.cookie = c
		}
	}
	text, _ := io.ReadAll(resp.Body)
	return resp, string(text)
}

func location(t *testing.T, resp *http.Response) *url.URL {
	t.Helper()
	u, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || resp.Header.Get("Location") == "" {
		t.Fatalf("status %d without Location", resp.StatusCode)
	}
	return u
}

// signIn walks the browser from the authorize URL through the fake GitHub
// and the consent page, and returns the redirect back to the agent.
func (e *testEnv) signIn(t *testing.T, b *browser, authorizeURL, githubCode, action string) *url.URL {
	t.Helper()
	resp, body := b.do(http.MethodGet, authorizeURL, nil)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize: status %d: %s", resp.StatusCode, body)
	}
	gh := location(t, resp)
	if gh.Host != "github.example" || gh.Query().Get("redirect_uri") != e.srv.URL+pathGitHubCallback {
		t.Fatalf("authorize redirected to %s", gh)
	}
	state := gh.Query().Get("state")

	resp, body = b.do(http.MethodGet, e.srv.URL+pathGitHubCallback+"?"+url.Values{"code": {githubCode}, "state": {state}}.Encode(), nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("callback: status %d: %s", resp.StatusCode, body)
	}
	next := location(t, resp)
	if next.Path != pathConsent {
		return next
	}
	resp, body = b.do(http.MethodGet, e.srv.URL+next.String(), nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Signed in to GitHub as") || !strings.Contains(body, "Test &lt;agent&gt;") {
		t.Fatalf("consent page: status %d: %s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Error("consent page can be framed")
	}
	resp, body = b.do(http.MethodPost, e.srv.URL+pathConsent, url.Values{"state": {state}, "action": {action}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("consent: status %d: %s", resp.StatusCode, body)
	}
	return location(t, resp)
}

func (e *testEnv) register(t *testing.T, redirectURIs ...string) string {
	t.Helper()
	resp := e.postJSON(t, "/oauth/register", "", map[string]any{"client_name": "Test <agent>", "redirect_uris": redirectURIs})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register: status %d", resp.StatusCode)
	}
	var out struct {
		ClientID string `json:"client_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.ClientID == "" {
		t.Fatalf("register: no client_id (%v)", err)
	}
	return out.ClientID
}

func challengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (e *testEnv) authorizeURL(clientID string, override url.Values) string {
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {testRedirect},
		"state":                 {"client-state"},
		"code_challenge":        {challengeFor(testVerifier)},
		"code_challenge_method": {"S256"},
		"resource":              {e.srv.URL + "/mcp"},
	}
	for k, v := range override {
		q[k] = v
	}
	return e.srv.URL + "/oauth/authorize?" + q.Encode()
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Error        string `json:"error"`
}

func (e *testEnv) token(t *testing.T, form url.Values) (int, tokenResponse) {
	t.Helper()
	resp, err := http.PostForm(e.srv.URL+"/oauth/token", form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

func codeForm(clientID, code string) url.Values {
	return url.Values{
		"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {code},
		"redirect_uri": {testRedirect}, "code_verifier": {testVerifier},
	}
}

// approvedCode signs alice in and returns the client and its authorization code.
func (e *testEnv) approvedCode(t *testing.T) (clientID, code string) {
	t.Helper()
	clientID = e.register(t, "http://localhost/callback")
	back := e.signIn(t, &browser{t: t}, e.authorizeURL(clientID, nil), "alice-code", "approve")
	q := back.Query()
	if back.Host != "localhost:7777" || q.Get("state") != "client-state" || q.Get("iss") != e.srv.URL || q.Get("code") == "" {
		t.Fatalf("redirect back to the agent: %s", back)
	}
	return clientID, q.Get("code")
}

func (e *testEnv) mcpStatus(t *testing.T, token string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestOAuth_Discovery(t *testing.T) {
	e := newOAuthEnv(t)
	resp := e.mcpStatus(t, "")
	want := `resource_metadata="` + e.srv.URL + pathProtectedResource + `/mcp"`
	if h := resp.Header.Get("WWW-Authenticate"); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(h, want) {
		t.Fatalf("status %d, challenge %q", resp.StatusCode, h)
	}
	prm, err := oauthex.GetProtectedResourceMetadata(context.Background(),
		e.srv.URL+pathProtectedResource+"/mcp", e.srv.URL+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(prm.AuthorizationServers) != 1 || prm.AuthorizationServers[0] != e.srv.URL {
		t.Errorf("authorization_servers = %v", prm.AuthorizationServers)
	}
	asm, err := auth.GetAuthServerMetadata(context.Background(), e.srv.URL, nil)
	if err != nil || asm == nil {
		t.Fatalf("server metadata: %v", err)
	}
	if asm.TokenEndpoint != e.srv.URL+"/oauth/token" || asm.RegistrationEndpoint != e.srv.URL+"/oauth/register" {
		t.Errorf("endpoints: %+v", asm)
	}
}

func TestOAuth_SignInAndRefresh(t *testing.T) {
	e := newOAuthEnv(t)
	clientID, code := e.approvedCode(t)

	status, tok := e.token(t, codeForm(clientID, code))
	if status != http.StatusOK || !strings.HasPrefix(tok.AccessToken, agentTokenPrefix) ||
		!strings.HasPrefix(tok.RefreshToken, refreshTokenPrefix) || tok.ExpiresIn != 3600 {
		t.Fatalf("token: status %d, %+v", status, tok)
	}
	if status, again := e.token(t, codeForm(clientID, code)); status != http.StatusBadRequest || again.Error != "invalid_grant" {
		t.Errorf("code reuse: status %d, %+v", status, again)
	}

	var machines ListMachinesOutput
	if code := call(t, e.client(t, tok.AccessToken, nil), "list_machines", struct{}{}, &machines); code != "" {
		t.Fatalf("list_machines with the access token: %s", code)
	}

	refreshForm := url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {tok.RefreshToken}}
	status, renewed := e.token(t, refreshForm)
	if status != http.StatusOK || renewed.AccessToken == tok.AccessToken || renewed.RefreshToken == tok.RefreshToken {
		t.Fatalf("refresh: status %d, %+v", status, renewed)
	}
	if status, _ := e.token(t, refreshForm); status != http.StatusBadRequest {
		t.Errorf("old refresh token still accepted: status %d", status)
	}
	if s := e.mcpStatus(t, tok.AccessToken).StatusCode; s != http.StatusUnauthorized {
		t.Errorf("rotated access token: status %d", s)
	}

	if s := e.mcpStatus(t, renewed.AccessToken).StatusCode; s == http.StatusUnauthorized {
		t.Errorf("fresh access token refused")
	}
	e.db.OAuthGrants[len(e.db.OAuthGrants)-1].AccessExpiresAt = time.Now().Add(-time.Minute)
	if s := e.mcpStatus(t, renewed.AccessToken).StatusCode; s != http.StatusUnauthorized {
		t.Errorf("expired access token: status %d", s)
	}
}

// Any GitHub user may sign in, with the default quota and the public
// configs. The config and quota tables grant more to the users they name.
func TestOAuth_NewUserAndGrants(t *testing.T) {
	e := newOAuthEnv(t)
	e.app.Config.UserConfigs = []internal.MCPUserConfig{
		{UserID: 1, MaxMachines: 2, Boards: []internal.NodeSelector{testK3Sel}},
		{MaxMachines: 1, MaxLifetime: 4 * time.Hour, Boards: []internal.NodeSelector{testSel}},
	}
	e.bootPods(t)
	clientID := e.register(t, "http://localhost/callback")
	session := func(githubCode string) *mcp.ClientSession {
		t.Helper()
		back := e.signIn(t, &browser{t: t}, e.authorizeURL(clientID, nil), githubCode, "approve")
		status, tok := e.token(t, codeForm(clientID, back.Query().Get("code")))
		if status != http.StatusOK {
			t.Fatalf("%s: token status %d", githubCode, status)
		}
		return e.client(t, tok.AccessToken, nil)
	}
	configs := func(cs *mcp.ClientSession) []string {
		t.Helper()
		var out ListConfigsOutput
		if code := call(t, cs, "list_configs", struct{}{}, &out); code != "" {
			t.Fatalf("list_configs: %s", code)
		}
		var names []string
		for _, c := range out.Configs {
			names = append(names, c.Name)
		}
		return names
	}
	allocate := func(cs *mcp.ClientSession, config string) (string, time.Duration) {
		t.Helper()
		var m AllocateOutput
		code := call(t, cs, "allocate", AllocateInput{Config: config}, &m)
		if code != "" {
			return code, 0
		}
		hard, err := time.Parse(time.RFC3339, m.HardDeadline)
		if err != nil {
			t.Fatalf("hard_deadline %q: %v", m.HardDeadline, err)
		}
		return "", hard.Sub(e.app.Now()).Round(time.Hour)
	}

	bob := session("bob-code")
	if got := configs(bob); !slices.Equal(got, []string{"scaleway/scaleway-em-rv1"}) {
		t.Errorf("new user sees %v", got)
	}
	if code, _ := allocate(bob, "rise/spacemit-k3"); code != codeUnknownConfig {
		t.Errorf("new user allocating a restricted config: %q", code)
	}
	if code, lifetime := allocate(bob, "scaleway/scaleway-em-rv1"); code != "" || lifetime != 4*time.Hour {
		t.Errorf("new user's machine: %q, lifetime %v", code, lifetime)
	}
	if code, _ := allocate(bob, "scaleway/scaleway-em-rv1"); code != codeQuotaExceeded {
		t.Errorf("new user's second machine: %q", code)
	}
	if row := e.db.TokensByGitHubID[2]; row.ID != "gh-2" || row.Description != "GitHub user bob" {
		t.Errorf("row of the new user = %+v", row)
	}

	alice := session("alice-code")
	if got := configs(alice); !slices.Equal(got, []string{"scaleway/scaleway-em-rv1", "rise/spacemit-k3"}) {
		t.Errorf("granted user sees %v", got)
	}
	for _, config := range []string{"rise/spacemit-k3", "scaleway/scaleway-em-rv1"} {
		if code, _ := allocate(alice, config); code != "" {
			t.Errorf("granted user allocating %s: %q", config, code)
		}
	}
	if code, _ := allocate(alice, "scaleway/scaleway-em-rv1"); code != codeQuotaExceeded {
		t.Errorf("granted user's third machine: %q", code)
	}
}

func TestUserConfigFor(t *testing.T) {
	em, k3, k1 := testSel, testK3Sel, internal.NodeSelector{Board: internal.BoardSpacemitK1}
	configs := []internal.MCPUserConfig{
		{UserID: 1, MaxMachines: 3, Boards: []internal.NodeSelector{k3, em}},
		{UserID: 2, MaxLifetime: time.Hour, Boards: []internal.NodeSelector{k1}},
		{MaxMachines: 1, MaxLifetime: 4 * time.Hour, Boards: []internal.NodeSelector{em}},
	}
	for id, want := range map[int64]internal.MCPUserConfig{
		1: {UserID: 1, MaxMachines: 3, MaxLifetime: 4 * time.Hour, Boards: []internal.NodeSelector{em, k3}},
		2: {UserID: 2, MaxMachines: 1, MaxLifetime: time.Hour, Boards: []internal.NodeSelector{em, k1}},
		3: {UserID: 3, MaxMachines: 1, MaxLifetime: 4 * time.Hour, Boards: []internal.NodeSelector{em}},
	} {
		if got := internal.MCPUserConfigFor(configs, id); !reflect.DeepEqual(got, want) {
			t.Errorf("user %d: %+v, want %+v", id, got, want)
		}
	}
	if got := internal.MCPBoards(configs); !slices.Equal(got, []internal.NodeSelector{em, k3, k1}) {
		t.Errorf("all boards = %v", got)
	}
}

// Every board of the shipped table needs a provider, and one name.
func TestUserConfigs_Shipped(t *testing.T) {
	if def := internal.MCPUserConfigFor(internal.MCPUserConfigs, 0); def.MaxMachines < 1 || def.MaxLifetime <= 0 || len(def.Boards) == 0 {
		t.Errorf("entry of every user = %+v", def)
	}
	org := internal.MCPUserConfigFor(internal.MCPUserConfigs, internal.RiseprojectDevOrgID)
	k1 := internal.NodeSelector{Board: internal.BoardSpacemitK1, Provider: internal.ProviderISCAS}
	if !slices.Contains(org.Boards, k1) || org.MaxMachines != 1 {
		t.Errorf("entry of riseproject-dev = %+v", org)
	}
	names := map[string]bool{}
	for _, b := range internal.MCPBoards(internal.MCPUserConfigs) {
		c := internal.MCPMachineConfigFor(b)
		if !b.Valid() || b.Provider == "" || c.Name != b.Provider+"/"+b.Board || names[c.Name] {
			t.Errorf("board %+v: name %q, duplicate %v", b, c.Name, names[c.Name])
		}
		names[c.Name] = true
	}
}

func TestOAuth_DisabledUserLosesAccess(t *testing.T) {
	e := newOAuthEnv(t)
	clientID, code := e.approvedCode(t)
	_, tok := e.token(t, codeForm(clientID, code))

	alice := e.db.TokensByGitHubID[1]
	alice.Disabled = true
	e.db.TokensByGitHubID[1] = alice

	if s := e.mcpStatus(t, tok.AccessToken).StatusCode; s != http.StatusUnauthorized {
		t.Errorf("access token of a disabled user: status %d", s)
	}
	status, _ := e.token(t, url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {tok.RefreshToken}})
	if status != http.StatusBadRequest {
		t.Errorf("refresh for a disabled user: status %d", status)
	}
}

func TestOAuth_TokenRefusals(t *testing.T) {
	cases := map[string]func(clientID string, f url.Values){
		"wrong verifier": func(_ string, f url.Values) { f.Set("code_verifier", strings.Repeat("x", 43)) },
		"no verifier":    func(_ string, f url.Values) { f.Del("code_verifier") },
		"other client":   func(_ string, f url.Values) { f.Set("client_id", "someone-else") },
		"other redirect": func(_ string, f url.Values) { f.Set("redirect_uri", "http://localhost:7777/other") },
		"other resource": func(_ string, f url.Values) { f.Set("resource", "https://elsewhere.example/mcp") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := newOAuthEnv(t)
			clientID, code := e.approvedCode(t)
			form := codeForm(clientID, code)
			mutate(clientID, form)
			if status, tok := e.token(t, form); status != http.StatusBadRequest || tok.AccessToken != "" {
				t.Fatalf("status %d, %+v", status, tok)
			}
		})
	}

	t.Run("expired code", func(t *testing.T) {
		e := newOAuthEnv(t)
		clientID, code := e.approvedCode(t)
		now := e.app.Now()
		e.app.Now = func() time.Time { return now.Add(oauthCodeTTL + time.Second) }
		if status, _ := e.token(t, codeForm(clientID, code)); status != http.StatusBadRequest {
			t.Fatalf("status %d", status)
		}
	})
}

func TestOAuth_SignInRefusals(t *testing.T) {
	e := newOAuthEnv(t)
	clientID := e.register(t, "http://localhost/callback")

	back := e.signIn(t, &browser{t: t}, e.authorizeURL(clientID, nil), "disabled-code", "approve")
	if back.Query().Get("error") != "access_denied" || back.Query().Get("code") != "" {
		t.Errorf("disabled user: redirected to %s", back)
	}

	back = e.signIn(t, &browser{t: t}, e.authorizeURL(clientID, nil), "alice-code", "deny")
	if back.Query().Get("error") != "access_denied" || back.Query().Get("code") != "" {
		t.Errorf("deny: redirected to %s", back)
	}
	if len(e.db.OAuthRequests) != 0 {
		t.Errorf("%d requests left after refusals", len(e.db.OAuthRequests))
	}
}

// A sign-in is bound to the browser that started it: an attacker cannot
// start one and have a victim finish it, nor the other way round.
func TestOAuth_BoundToBrowser(t *testing.T) {
	e := newOAuthEnv(t)
	clientID := e.register(t, "http://localhost/callback")

	attacker := &browser{t: t}
	resp, _ := attacker.do(http.MethodGet, e.authorizeURL(clientID, nil), nil)
	state := location(t, resp).Query().Get("state")
	callback := e.srv.URL + pathGitHubCallback + "?" + url.Values{"code": {"alice-code"}, "state": {state}}.Encode()

	for name, victim := range map[string]*browser{
		"no cookie":    {t: t},
		"other cookie": {t: t, cookie: &http.Cookie{Name: browserCookie, Value: strings.Repeat("v", 43)}},
	} {
		if resp, _ := victim.do(http.MethodGet, callback, nil); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: callback status %d", name, resp.StatusCode)
		}
	}

	if resp, _ := attacker.do(http.MethodGet, callback, nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("own callback: status %d", resp.StatusCode)
	}
	form := url.Values{"state": {state}, "action": {"approve"}}
	if resp, _ := (&browser{t: t}).do(http.MethodPost, e.srv.URL+pathConsent, form); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("consent without the cookie: status %d", resp.StatusCode)
	}
}

func TestOAuth_AuthorizeValidation(t *testing.T) {
	e := newOAuthEnv(t)
	clientID := e.register(t, "http://localhost/callback")
	b := &browser{t: t}

	// Never redirected: the redirect target itself is not trusted.
	for name, q := range map[string]url.Values{
		"unknown client":      {"client_id": {"nope"}},
		"unregistered path":   {"redirect_uri": {"http://localhost:7777/other"}},
		"unregistered host":   {"redirect_uri": {"http://127.0.0.1:7777/callback"}},
		"non-loopback target": {"redirect_uri": {"https://evil.example/callback"}},
	} {
		resp, _ := b.do(http.MethodGet, e.authorizeURL(clientID, q), nil)
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
			t.Errorf("%s: status %d, Location %q", name, resp.StatusCode, resp.Header.Get("Location"))
		}
	}

	for wantErr, q := range map[string]url.Values{
		"unsupported_response_type": {"response_type": {"token"}},
		"invalid_request":           {"code_challenge_method": {"plain"}},
		"invalid_target":            {"resource": {"https://elsewhere.example/mcp"}},
	} {
		resp, _ := b.do(http.MethodGet, e.authorizeURL(clientID, q), nil)
		if got := location(t, resp); got.Host != "localhost:7777" || got.Query().Get("error") != wantErr {
			t.Errorf("want %s, redirected to %s", wantErr, got)
		}
	}
	if len(e.db.OAuthRequests) != 0 {
		t.Errorf("%d requests stored for invalid authorizations", len(e.db.OAuthRequests))
	}
}

func TestOAuth_RegisterValidation(t *testing.T) {
	e := newOAuthEnv(t)
	e.app.Config.OAuthRedirectURIs = []string{"https://agent.example/callback"}
	for name, uris := range map[string][]string{
		"none":             {},
		"https elsewhere":  {"https://evil.example/callback"},
		"http elsewhere":   {"http://evil.example/callback"},
		"custom scheme":    {"myapp://callback"},
		"fragment":         {"http://localhost/callback#x"},
		"too many":         {"http://localhost/1", "http://localhost/2", "http://localhost/3", "http://localhost/4", "http://localhost/5", "http://localhost/6"},
		"listed plus evil": {"https://agent.example/callback", "https://agent.example/other"},
	} {
		if resp := e.postJSON(t, "/oauth/register", "", map[string]any{"redirect_uris": uris}); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d", name, resp.StatusCode)
		}
	}
	e.register(t, "http://127.0.0.1:1234/cb", "http://[::1]/cb", "https://agent.example/callback")
}

func TestOAuth_Prune(t *testing.T) {
	e := newOAuthEnv(t)
	used, code := e.approvedCode(t)
	e.token(t, codeForm(used, code))
	unused := e.register(t, "http://localhost/callback")
	b := &browser{t: t}
	b.do(http.MethodGet, e.authorizeURL(unused, nil), nil)

	now := e.app.Now()
	prune := func(after time.Duration) {
		t.Helper()
		at := now.Add(after)
		if err := e.db.PruneOAuth(context.Background(), at, at.Add(-oauthClientIdleTTL)); err != nil {
			t.Fatal(err)
		}
	}
	prune(oauthRequestTTL + time.Minute)
	if len(e.db.OAuthRequests) != 0 || len(e.db.OAuthClients) != 2 || len(e.db.OAuthGrants) != 1 {
		t.Fatalf("after request expiry: %d requests, %d clients, %d grants",
			len(e.db.OAuthRequests), len(e.db.OAuthClients), len(e.db.OAuthGrants))
	}
	prune(oauthClientIdleTTL + time.Hour)
	if _, ok := e.db.OAuthClients[unused]; ok || len(e.db.OAuthClients) != 0 || len(e.db.OAuthGrants) != 0 {
		t.Fatalf("after idle expiry: %d clients, %d grants", len(e.db.OAuthClients), len(e.db.OAuthGrants))
	}
}

// The SDK's own client runs discovery, registration, PKCE and the token
// exchange against the service, as an agent would.
func TestOAuth_SDKClient(t *testing.T) {
	e := newOAuthEnv(t)
	handler, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{
			Metadata: &oauthex.ClientRegistrationMetadata{
				ClientName:   "Test <agent>",
				RedirectURIs: []string{testRedirect},
			},
		},
		RedirectURL: testRedirect,
		AuthorizationCodeFetcher: func(_ context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			q := e.signIn(t, &browser{t: t}, args.URL, "alice-code", "approve").Query()
			return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             e.srv.URL + "/mcp",
		OAuthHandler:         handler,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer cs.Close()
	var out ListMachinesOutput
	if code := call(t, cs, "list_machines", struct{}{}, &out); code != "" {
		t.Fatalf("list_machines: %s", code)
	}
}

func TestGitHubLogin(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			r.ParseForm()
			if r.PostForm.Get("client_id") != "id" || r.PostForm.Get("client_secret") != "secret" || r.PostForm.Get("code") != "good" {
				w.Write([]byte(`{"error":"bad_verification_code"}`))
				return
			}
			w.Write([]byte(`{"access_token":"ghu_x"}`))
		case "/user":
			if r.Header.Get("Authorization") != "Bearer ghu_x" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"id":42,"login":"octocat"}`))
		}
	}))
	defer gh.Close()
	g := NewGitHubLogin("id", "secret")
	g.WebURL, g.APIURL = gh.URL, gh.URL

	u, _ := url.Parse(g.AuthorizeURL("st", "https://mcp.example/cb"))
	if q := u.Query(); u.Path != "/login/oauth/authorize" || q.Get("client_id") != "id" || q.Get("state") != "st" || q.Get("redirect_uri") != "https://mcp.example/cb" {
		t.Errorf("authorize URL: %s", u)
	}
	id, err := g.Identify(context.Background(), "good", "https://mcp.example/cb")
	if err != nil || id != (Identity{ID: 42, Login: "octocat"}) {
		t.Fatalf("Identify = %+v, %v", id, err)
	}
	if _, err := g.Identify(context.Background(), "bad", "https://mcp.example/cb"); err == nil {
		t.Fatal("bad code accepted")
	}
}
