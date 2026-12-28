package proxy

import (
	"io"
	"net/http"
)

// daemonHealthPath is the route every subrouter daemon answers 200 on, with
// no credential, on both listeners.
const daemonHealthPath = "/_subrouter/health"

// answeredHealth answers r as a daemon answers its health check and a front's look, and reports
// whether r was one. A fixture peer returns through it first, so neither is ever counted as
// a turn.
func answeredHealth(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == offerPath { // the box is of a build that has a usage page and no offers
		http.NotFound(w, r)
		return true
	}
	if r.URL.Path != daemonHealthPath && r.URL.Path != "/_subrouter/ready" {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`)
	return true
}
