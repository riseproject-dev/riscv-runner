// SPDX-License-Identifier: MIT

package main

import "net/http"

func (a *App) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})
	for _, path := range []string{
		"/usage", "/usage.json", "/history", "/history.json", "/jobs", "/jobs.json",
		"/workers", "/workers.json", "/stats/weekly-usage", "/stats/weekly-usage.csv",
	} {
		mux.HandleFunc("GET "+path, a.redirectToDashboard)
	}
	return mux
}

// The scheduler served these pages before the dashboard did.
func (a *App) redirectToDashboard(w http.ResponseWriter, r *http.Request) {
	target := a.Config.DashboardURL + r.URL.Path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusFound)
}
