// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

// Identity is who an identity provider says the user is. ID is the stable
// key: logins can be renamed and reused.
type Identity struct {
	ID    int64
	Login string
}

// IdentityProvider signs a user in on a third-party site.
type IdentityProvider interface {
	// AuthorizeURL is where the browser goes to sign in. The provider sends
	// it back to callbackURL with state and a code.
	AuthorizeURL(state, callbackURL string) string
	// Identify redeems the code from the callback.
	Identify(ctx context.Context, code, callbackURL string) (Identity, error)
}

// GitHubLogin signs users in with a GitHub App. The user token it obtains
// only serves to read the identity and is never stored.
type GitHubLogin struct {
	HTTP         internal.HTTPDoer
	ClientID     string
	ClientSecret string
	// WebURL and APIURL default to github.com.
	WebURL string
	APIURL string
}

func NewGitHubLogin(clientID, clientSecret string) *GitHubLogin {
	return &GitHubLogin{
		HTTP:         &http.Client{Timeout: 10 * time.Second},
		ClientID:     clientID,
		ClientSecret: clientSecret,
		WebURL:       "https://github.com",
		APIURL:       "https://api.github.com",
	}
}

func (g *GitHubLogin) AuthorizeURL(state, callbackURL string) string {
	q := url.Values{"client_id": {g.ClientID}, "redirect_uri": {callbackURL}, "state": {state}}
	return g.WebURL + "/login/oauth/authorize?" + q.Encode()
}

func (g *GitHubLogin) Identify(ctx context.Context, code, callbackURL string) (Identity, error) {
	form := url.Values{
		"client_id":     {g.ClientID},
		"client_secret": {g.ClientSecret},
		"code":          {code},
		"redirect_uri":  {callbackURL},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.WebURL+"/login/oauth/access_token",
		strings.NewReader(form.Encode()))
	if err != nil {
		return Identity{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := g.doJSON(req, &tok); err != nil {
		return Identity{}, fmt.Errorf("exchange code: %w", err)
	}
	// GitHub reports a bad code or secret with a 200 and an error field.
	if tok.Error != "" || tok.AccessToken == "" {
		return Identity{}, fmt.Errorf("exchange code: github error %q", tok.Error)
	}

	req, err = http.NewRequestWithContext(ctx, http.MethodGet, g.APIURL+"/user", nil)
	if err != nil {
		return Identity{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := g.doJSON(req, &user); err != nil {
		return Identity{}, fmt.Errorf("read user: %w", err)
	}
	if user.ID == 0 || user.Login == "" {
		return Identity{}, fmt.Errorf("read user: no id in response")
	}
	return Identity{ID: user.ID, Login: user.Login}, nil
}

// doJSON never puts a response body in an error: it may hold a token.
func (g *GitHubLogin) doJSON(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}
