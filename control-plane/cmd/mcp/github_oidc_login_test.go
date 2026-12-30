// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var testRSAKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

func testRSAKeyPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testRSAKey()),
	}))
}

type fakeWorkflows struct {
	runs map[string]WorkflowRun
	err  error
}

func (f *fakeWorkflows) IdentifyWorkflow(_ context.Context, assertion, _ string) (WorkflowRun, error) {
	if f.err != nil {
		return WorkflowRun{}, f.err
	}
	run, ok := f.runs[assertion]
	if !ok {
		return WorkflowRun{}, errors.Join(errWorkflowRefused, errors.New("bad assertion"))
	}
	run.Expires = time.Now().Add(5 * time.Minute)
	return run, nil
}

func workflowForm(assertion string) url.Values {
	return url.Values{"grant_type": {grantTypeJWTBearer}, "assertion": {assertion}}
}

func TestWorkflowToken(t *testing.T) {
	e := newOAuthEnv(t)
	workflows := &fakeWorkflows{runs: map[string]WorkflowRun{
		"acme-run": {Repository: "acme/app", Owner: "acme", OwnerID: 77, RunID: "9"},
		"gone-run": {Repository: "gone/app", Owner: "gone", OwnerID: 3, RunID: "9"},
	}}
	e.app.Workflows = workflows

	status, tok := e.token(t, workflowForm("acme-run"))
	if status != http.StatusOK || !strings.HasPrefix(tok.AccessToken, agentTokenPrefix) || tok.RefreshToken != "" ||
		tok.ExpiresIn != int(workflowTokenTTL.Seconds()) {
		t.Fatalf("workflow token: status %d, %+v", status, tok)
	}
	if s := e.mcpStatus(t, tok.AccessToken).StatusCode; s == http.StatusUnauthorized {
		t.Error("workflow token refused on /mcp")
	}
	if row := e.db.TokensByGitHubID[77]; row.ID != "gh-77" {
		t.Errorf("row of the account = %+v", row)
	}
	if status, again := e.token(t, workflowForm("acme-run")); status != http.StatusOK || again.AccessToken == tok.AccessToken {
		t.Errorf("second run: status %d", status)
	}
	if c := e.db.OAuthClients[workflowClientID]; len(c.RedirectURIs) != 0 {
		t.Errorf("workflow client can receive codes: %+v", c)
	}

	if status, out := e.token(t, workflowForm("nope")); status != http.StatusBadRequest || out.Error != "invalid_grant" {
		t.Errorf("unknown assertion: status %d, %+v", status, out)
	}
	if status, out := e.token(t, workflowForm("gone-run")); status != http.StatusBadRequest || out.Error != "invalid_grant" {
		t.Errorf("disabled account: status %d, %+v", status, out)
	}
	workflows.err = errors.New("github is down")
	if status, out := e.token(t, workflowForm("acme-run")); status != http.StatusServiceUnavailable || out.AccessToken != "" {
		t.Errorf("GitHub unreachable: status %d, %+v", status, out)
	}
}

// A client that cannot exchange its OIDC token sends it as the bearer.
func TestWorkflowAssertionOnMCP(t *testing.T) {
	e := newOAuthEnv(t)
	workflows := &fakeWorkflows{runs: map[string]WorkflowRun{
		"acme.run.jwt": {Repository: "acme/app", Owner: "acme", OwnerID: 77, RunID: "9"},
		"gone.run.jwt": {Repository: "gone/app", Owner: "gone", OwnerID: 3, RunID: "9"},
	}}
	e.app.Workflows = workflows

	if s := e.mcpStatus(t, "acme.run.jwt").StatusCode; s == http.StatusUnauthorized || s >= 500 {
		t.Errorf("assertion of an installed repository: status %d", s)
	}
	if row := e.db.TokensByGitHubID[77]; row.ID != "gh-77" {
		t.Errorf("row of the account = %+v", row)
	}
	if len(e.db.OAuthClients[workflowClientID].ID) != 0 {
		t.Error("a direct assertion created a grant")
	}
	for name, tok := range map[string]string{"unknown": "nope.run.jwt", "disabled account": "gone.run.jwt"} {
		if s := e.mcpStatus(t, tok).StatusCode; s != http.StatusUnauthorized {
			t.Errorf("%s: status %d", name, s)
		}
	}
	workflows.err = errors.New("github is down")
	if s := e.mcpStatus(t, "acme.run.jwt").StatusCode; s < 500 {
		t.Errorf("GitHub unreachable: status %d", s)
	}

	for tok, want := range map[string]bool{
		"a.b.c": true, agentTokenPrefix + "a.b.c": false, "opaque": false, "a.b": false, "a.b.c.d": false,
	} {
		if isWorkflowAssertion(tok) != want {
			t.Errorf("isWorkflowAssertion(%q) != %v", tok, want)
		}
	}
}

// fakeGitHubActions serves the signing keys and the installation lookup.
type fakeGitHubActions struct {
	srv       *httptest.Server
	key       *rsa.PrivateKey
	installed map[string]string
	// accounts maps "orgs/acme" or "users/jo" to an installation.
	accounts map[string]string
	lookups  int
	keyFetch int
	appJWT   string
}

func newFakeGitHubActions(t *testing.T) (*fakeGitHubActions, *GitHubActions) {
	t.Helper()
	f := &fakeGitHubActions{key: testRSAKey(), installed: map[string]string{}, accounts: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		f.keyFetch++
		pub := f.key.PublicKey
		writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("GET /{kind}/{account}/installation", func(w http.ResponseWriter, r *http.Request) {
		f.lookups++
		body, ok := f.accounts[r.PathValue("kind")+"/"+r.PathValue("account")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/installation", func(w http.ResponseWriter, r *http.Request) {
		f.lookups++
		f.appJWT = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		body, ok := f.installed[r.PathValue("owner")+"/"+r.PathValue("repo")]
		if !ok {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		w.Write([]byte(body))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	g := NewGitHubActions("Iv23client", testRSAKey())
	g.Issuer, g.JWKSURL, g.APIURL = "https://issuer.example", f.srv.URL+"/jwks", f.srv.URL
	return f, g
}

func (f *fakeGitHubActions) sign(t *testing.T, kid string, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = kid
	s, err := tok.SignedString(f.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestGitHubActions(t *testing.T) {
	f, g := newFakeGitHubActions(t)
	const audience = "https://mcp.example/mcp"
	f.installed["acme/app"] = `{"account":{"id":77,"login":"acme"},"suspended_at":null}`
	f.installed["acme/paused"] = `{"account":{"id":77},"suspended_at":"2026-01-01T00:00:00Z"}`
	f.installed["acme/moved"] = `{"account":{"id":78},"suspended_at":null}`
	claims := func(edit func(jwt.MapClaims)) jwt.MapClaims {
		c := jwt.MapClaims{
			"iss": "https://issuer.example", "aud": audience, "exp": time.Now().Add(30 * time.Minute).Unix(),
			"repository": "acme/app", "repository_owner": "acme", "repository_owner_id": "77", "run_id": "9",
		}
		if edit != nil {
			edit(c)
		}
		return c
	}

	run, err := g.IdentifyWorkflow(context.Background(), f.sign(t, "k1", claims(nil)), audience)
	if time.Until(run.Expires) < 29*time.Minute || time.Until(run.Expires) > 30*time.Minute {
		t.Errorf("expires %v", run.Expires)
	}
	run.Expires = time.Time{}
	if err != nil || run != (WorkflowRun{Repository: "acme/app", Owner: "acme", OwnerID: 77, RunID: "9"}) {
		t.Fatalf("run = %+v, err = %v", run, err)
	}
	app, err := jwt.Parse(f.appJWT, func(*jwt.Token) (any, error) { return &testRSAKey().PublicKey, nil },
		jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer("Iv23client"), jwt.WithExpirationRequired())
	if err != nil || !app.Valid {
		t.Errorf("app token sent to GitHub: %v", err)
	}

	// An App without repository permissions is only installed on accounts.
	f.accounts["orgs/bare"] = `{"account":{"id":80},"permissions":{},"suspended_at":null}`
	f.accounts["users/jo"] = `{"account":{"id":81},"permissions":{},"suspended_at":null}`
	f.accounts["orgs/paused"] = `{"account":{"id":82},"permissions":{},"suspended_at":"2026-01-01T00:00:00Z"}`
	f.accounts["orgs/picky"] = `{"account":{"id":83},"permissions":{"metadata":"read"},"suspended_at":null}`
	f.accounts["orgs/other"] = `{"account":{"id":85},"permissions":{},"suspended_at":null}`
	of := func(owner, id string) jwt.MapClaims {
		return claims(func(c jwt.MapClaims) {
			c["repository"], c["repository_owner"], c["repository_owner_id"] = owner+"/app", owner, id
		})
	}
	for owner, id := range map[string]string{"bare": "80", "jo": "81"} {
		if run, err := g.IdentifyWorkflow(context.Background(), f.sign(t, "k1", of(owner, id)), audience); err != nil || run.Owner != owner {
			t.Errorf("App installed on account %s: run = %+v, err = %v", owner, run, err)
		}
	}
	for name, c := range map[string]jwt.MapClaims{
		"account installation suspended":        of("paused", "82"),
		"repository not chosen at installation": of("picky", "83"),
		"account of another id":                 of("other", "84"),
	} {
		if _, err := g.IdentifyWorkflow(context.Background(), f.sign(t, "k1", c), audience); !errors.Is(err, errWorkflowRefused) {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	for name, edit := range map[string]func(jwt.MapClaims){
		"other audience":      func(c jwt.MapClaims) { c["aud"] = "https://github.com/acme" },
		"other issuer":        func(c jwt.MapClaims) { c["iss"] = "https://evil.example" },
		"expired":             func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Minute).Unix() },
		"no expiry":           func(c jwt.MapClaims) { delete(c, "exp") },
		"not installed":       func(c jwt.MapClaims) { c["repository"] = "acme/other" },
		"suspended":           func(c jwt.MapClaims) { c["repository"] = "acme/paused" },
		"installed elsewhere": func(c jwt.MapClaims) { c["repository"] = "acme/moved" },
		"path in repository":  func(c jwt.MapClaims) { c["repository"] = "acme/app/../../x" },
		"no owner id":         func(c jwt.MapClaims) { delete(c, "repository_owner_id") },
	} {
		if _, err := g.IdentifyWorkflow(context.Background(), f.sign(t, "k1", claims(edit)), audience); !errors.Is(err, errWorkflowRefused) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := g.IdentifyWorkflow(context.Background(), f.sign(t, "k1", claims(func(c jwt.MapClaims) {
		c["repository_owner_id"] = 77
	})), audience); err != nil {
		t.Errorf("numeric owner id: %v", err)
	}

	unsigned, _ := jwt.NewWithClaims(jwt.SigningMethodNone, claims(nil)).SignedString(jwt.UnsafeAllowNoneSignatureType)
	hmacTok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims(nil))
	hmacTok.Header["kid"] = "k1"
	hmacSigned, _ := hmacTok.SignedString([]byte("secret"))
	for name, tok := range map[string]string{"unsigned": unsigned, "hmac": hmacSigned, "garbage": "x.y.z"} {
		if _, err := g.IdentifyWorkflow(context.Background(), tok, audience); !errors.Is(err, errWorkflowRefused) {
			t.Errorf("%s token: err = %v", name, err)
		}
	}

	now := time.Now()
	g.Now = func() time.Time { return now }
	lookups := f.lookups
	for range 3 {
		if _, err := g.IdentifyWorkflow(context.Background(), f.sign(t, "k1", claims(nil)), audience); err != nil {
			t.Fatal(err)
		}
	}
	if f.lookups != lookups {
		t.Errorf("%d installation lookups for a repository known to have the App", f.lookups-lookups)
	}
	now = now.Add(installationTTL)
	delete(f.installed, "acme/app")
	if _, err := g.IdentifyWorkflow(context.Background(), f.sign(t, "k1", claims(nil)), audience); !errors.Is(err, errWorkflowRefused) {
		t.Errorf("after the App is uninstalled: err = %v", err)
	}
	f.installed["acme/app"] = `{"account":{"id":77,"login":"acme"},"suspended_at":null}`
	if _, err := g.IdentifyWorkflow(context.Background(), f.sign(t, "k1", claims(nil)), audience); err != nil {
		t.Errorf("a refusal was remembered: %v", err)
	}
	g.Now = time.Now

	fetches := f.keyFetch
	for range 3 {
		if _, err := g.IdentifyWorkflow(context.Background(), f.sign(t, "k2", claims(nil)), audience); !errors.Is(err, errWorkflowRefused) {
			t.Errorf("unknown key: err = %v", err)
		}
	}
	if f.keyFetch != fetches {
		t.Errorf("unknown key IDs caused %d key downloads within the minute", f.keyFetch-fetches)
	}

	f.srv.Close()
	g.installed = nil
	if _, err := g.IdentifyWorkflow(context.Background(), f.sign(t, "k1", claims(nil)), audience); err == nil || errors.Is(err, errWorkflowRefused) {
		t.Errorf("GitHub unreachable: err = %v", err)
	}
}

func TestGitHubActions_KeysUnreachable(t *testing.T) {
	f, g := newFakeGitHubActions(t)
	tok := f.sign(t, "k1", jwt.MapClaims{"iss": "https://issuer.example", "aud": "a", "exp": time.Now().Add(time.Minute).Unix()})
	f.srv.Close()
	if _, err := g.IdentifyWorkflow(context.Background(), tok, "a"); err == nil || errors.Is(err, errWorkflowRefused) {
		t.Errorf("err = %v", err)
	}
}
