// SPDX-License-Identifier: MIT

package main

import (
	"net/http/httptest"
	"testing"
)

func TestRoutes(t *testing.T) {
	app, _, _, _ := schedTestApp()
	app.Config.DashboardURL = "https://dash.example"
	for path, want := range map[string]string{
		"/usage":                       "https://dash.example/usage",
		"/jobs.json?page=2&start=-7d":  "https://dash.example/jobs.json?page=2&start=-7d",
		"/stats/weekly-usage.csv":      "https://dash.example/stats/weekly-usage.csv",
		"/workers?next=//evil.example": "https://dash.example/workers?next=//evil.example",
	} {
		w := httptest.NewRecorder()
		app.Routes().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 302 || w.Header().Get("Location") != want {
			t.Errorf("%s: status=%d location=%q", path, w.Code, w.Header().Get("Location"))
		}
	}
	w := httptest.NewRecorder()
	app.Routes().ServeHTTP(w, httptest.NewRequest("GET", "/health", nil))
	if w.Code != 200 || w.Body.String() != "ok" {
		t.Errorf("health: %d %q", w.Code, w.Body.String())
	}
}

var errBoom = &stubErr{"boom"}

type stubErr struct{ s string }

func (e *stubErr) Error() string { return e.s }
