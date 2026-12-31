// SPDX-License-Identifier: MIT

package main

import (
	"net/http/httptest"
	"testing"
)

func TestHealth(t *testing.T) {
	app, _, _, _ := schedTestApp()
	w := httptest.NewRecorder()
	app.Routes().ServeHTTP(w, httptest.NewRequest("GET", "/health", nil))
	if w.Code != 200 || w.Body.String() != "ok" {
		t.Errorf("health: %d %q", w.Code, w.Body.String())
	}
}

var errBoom = &stubErr{"boom"}

type stubErr struct{ s string }

func (e *stubErr) Error() string { return e.s }
