package proxy

import (
	"context"
	"net/http"

	"github.com/discordwell/subrouter/session"
)

// The model that the client asked for, read once before any rewrite of the turn to Opus
// (§11, §71, §116). The token recorder names a rebuild's cause by it, and nothing routes on it
// (PATCHES §119).
type clientModelKey struct{}

func withClientModel(r *http.Request, maxBodyBytes int64) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), clientModelKey{}, session.ExtractModel(r, maxBodyBytes)))
}

// clientModel is the model withClientModel put on r's context.
func clientModel(r *http.Request) string {
	model, _ := r.Context().Value(clientModelKey{}).(string)
	return model
}
