package proxy

import "net/http"

// publicAdminOrPublic serves a route that is public for everyone and also an
// admin route (the roster): an administrator gets the admin handler, which
// authorizes and logs them by name like any admin grant, and every other caller
// gets the public handler exactly as without public_admin. That includes an
// administrator's token presented only as the bearer beside some other
// X-Subrouter-Admin-Token: the public handler's gate (proxyCaller) refuses it.
func (s Server) publicAdminOrPublic(admin, public http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.pageCaller(r).admin {
			admin.ServeHTTP(w, r)
			return
		}
		public.ServeHTTP(w, r)
	})
}
