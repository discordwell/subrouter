package proxy

import (
	"context"
	"net/http"

	"github.com/discordwell/subrouter/session"
)

// The client's model across a hop (PATCHES §119).
//
// A daemon rewrites a Fable turn to Opus in its body (§11, §71, §116) and may
// then forward it to a peer, which reads Opus in the body it receives. The
// token recorder names a rebuild's cause by the model the client asked for,
// so the daemon the client sent the turn to reads that model once, before
// any rewrite, and its forward carries it in clientModelHeader. Token usage
// reads it; nothing routes on it.
const clientModelHeader = "X-Subrouter-Client-Model"

type clientModelKey struct{}

// withClientModel puts the client's model on r's context: the model r names,
// or, on a turn a peer forwarded, the one that peer's client asked for. A
// client's own clientModelHeader is never read.
func withClientModel(r *http.Request, maxBodyBytes int64) *http.Request {
	model := session.ExtractModel(r, maxBodyBytes)
	if remotePoolInboundHop(r) > 0 {
		if fromPeer := session.NormalizeModel(r.Header.Get(clientModelHeader)); fromPeer != "" {
			model = fromPeer
		}
	}
	return r.WithContext(context.WithValue(r.Context(), clientModelKey{}, model))
}

// clientModel is the model withClientModel put on r's context.
func clientModel(r *http.Request) string {
	model, _ := r.Context().Value(clientModelKey{}).(string)
	return model
}
