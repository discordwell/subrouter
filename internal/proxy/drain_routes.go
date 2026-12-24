package proxy

import "net/http"

func (s Server) handleDrain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.drainControlAuthorized(r) {
		http.Error(w, "drain is only available from loopback or with the admin token", http.StatusForbidden)
		return
	}
	if s.Lifecycle != nil {
		s.Lifecycle.Drain()
	}
	s.logLifecycleControl("drain", r)
	writeJSON(w, s.lifecycleStatus(true))
}

// drainControlAuthorized gates drain and its undo, resume: a loopback peer, as
// upstream has it, or a CONFIGURED admin credential from wherever the private
// listener is reachable -- the admin token, or a tailnet identity that
// --tailscale-auth admits.
//
// Loopback alone left the box undrainable. It binds only its tailnet address,
// so nothing reaching it is ever a loopback peer -- not even a curl on the box,
// whose source address is the tailnet one -- and the route answered 403 exactly
// where a restart cuts the most (PATCHES §38).
//
// Why the admin credential and not a loopback listener: this grants drain to
// nobody who could not already do worse. The admin token deletes and imports
// accounts (handleAccountDelete made the same call) and redeems reset credits
// over the same tailnet; a drain is undone by resume or a restart. A loopback
// listener would hand drain (or, serving the private mux, the whole admin
// surface) to every local process on the box with no credential at all, and
// would need a second bind that the box's socket unit and its bootstrap
// script's bind check both have to learn.
//
// Deliberately not authorizeAdmin, which requireAdmin has already run: its
// tokenless fallback admits every caller on a daemon with no admin token, and
// that stays loopback-only here. Publicly the route is mounted only with
// --public-admin (PATCHES §43.1), and there only a named admin-role token
// reaches this: requireAdmin's grant is publicAdminGranted, loopbackPeer is
// false on that listener, and its server copy has no static admin token or
// tailnet authorizer to match.
func (s Server) drainControlAuthorized(r *http.Request) bool {
	if s.loopbackPeer(r) || s.matchesConfiguredAdminToken(r) {
		return true
	}
	_, ok := s.authorizeTailnet(r)
	return ok
}

// logLifecycleControl records who changed whether this daemon takes new work.
// A drain nobody remembers is an outage that looks like a spent pool: new
// sessions get 503 and nothing else explains it.
func (s Server) logLifecycleControl(action string, r *http.Request) {
	if s.Logger != nil {
		s.Logger.Info("subrouter lifecycle control", "action", action, "remote_addr", clientRemoteIP(r))
	}
}

func (s Server) handleDrainStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, s.lifecycleStatus(false))
}

func (s Server) handleResume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// The same gate as drain: a drain started remotely must be undoable from
	// where it was started.
	if !s.drainControlAuthorized(r) {
		http.Error(w, "resume is only available from loopback or with the admin token", http.StatusForbidden)
		return
	}
	if err := s.Lifecycle.Resume(); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.logLifecycleControl("resume", r)
	writeJSON(w, s.lifecycleStatus(true))
}

func (s Server) lifecycleStatus(ok bool) map[string]any {
	status := map[string]any{"ok": ok}
	for key, value := range s.Lifecycle.Status() {
		status[key] = value
	}
	return status
}
