package proxy

import (
	"io"
	"net/http"
)

// daemonHealthPath is the route every subrouter daemon answers 200 on, with
// no credential, on both listeners. A turn bound for a quiet peer asks it
// first (PATCHES §122, §132).
const daemonHealthPath = "/_subrouter/health"

// answeredHealth answers r as a daemon answers its health check, and reports
// whether r was one. A fixture peer returns through it first, so the check a
// turn sends before it reaches the peer is answered like a daemon's and is
// never counted as a turn.
func answeredHealth(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == offerPath { // the box is of a build that has a usage page and no offers
		http.NotFound(w, r)
		return true
	}
	if r.URL.Path != daemonHealthPath {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`)
	return true
}
