package proxy

import (
	"net/http"
	"slices"

	"github.com/discordwell/subrouter/internal/gemini"
	"github.com/discordwell/subrouter/internal/providers"
)

// byModel takes a turn of Claude Code that names a model of Google's to the door of Gemini, so that a chat may go over to Gemini with
// /model and back. It stands before the front, which then sees a turn of that door like any other. Whoever names such a model has named
// whose key pays, as at the door itself. Where nobody has a key for Gemini, the turn goes to Anthropic as it always did.
//
// A turn for Claude is freed of the thoughts that Google signed on the way: Claude refuses them.
func (s Server) byModel(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		counts := r.URL.Path == "/v1/messages/count_tokens"
		if r.Method != http.MethodPost || !counts && r.URL.Path != "/v1/messages" || relayTurnOf(r.Context()) != nil || remotePoolInboundHop(r) != 0 || s.RequireSessionLease {
			next.ServeHTTP(w, r)
			return
		}
		if _, authorized := s.turnCaller(r); !authorized {
			next.ServeHTTP(w, r)
			return
		}
		body, err := keepBody(r)
		if err != nil {
			next.ServeHTTP(w, r)
			return
		}
		_, model := body.Named(r.Header, false)
		p, _ := providers.ForModel(model)
		switch {
		case p.Name != "gemini":
			if data, err := body.Bytes(); err == nil {
				if freed, had := gemini.WithoutGooglesThoughts(data); had {
					turnBodiesFrom(r.Context()).keep(freed).Attach(r)
				}
			}
		case !s.hasAccountOf(p):
		case counts:
			// Claude Code asks before it makes a chat shorter, and a guess does for that.
			writeJSON(w, map[string]int64{"input_tokens": body.Size() / 4})
			return
		default:
			r = r.Clone(r.Context())
			r.URL.Path, r.URL.RawPath = "/"+p.Doors[0].Path+"/v1/messages", ""
		}
		next.ServeHTTP(w, r)
	})
}

// hasAccountOf is whether this machine or a box has an account of that provider.
func (s Server) hasAccountOf(p providers.Provider) bool {
	if len(filterAccountsForProvider(s.accountList(), p.Name)) > 0 {
		return true
	}
	return slices.ContainsFunc(s.peers(), func(peer *RemotePool) bool {
		return slices.ContainsFunc(peer.cachedUsage().Rows, func(row AccountUsageStatus) bool { return accountProviderFor(row.Provider) == p.Name })
	})
}
