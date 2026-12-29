package proxy

import (
	"bytes"
	"net/http"
	"strings"

	"github.com/discordwell/subrouter/internal/accounts"
)

// Subrouter keeps no answer between requests. Those who ask the same at the same moment share one
// fetch (singleFlight), and nothing else. A cache used to live here: its key left the query out, so
// page 1 of the plugin catalog went to whoever asked for page 2, and Codex asked for ever (3,598
// requests, 15 GB in the client, kernel panics).

// coalescablePath reports whether a GET endpoint's responses should be
// buffered and shared across identical concurrent requests. These are the
// chatgpt.com polling endpoints codex hits on every session startup; the
// catalog list additionally needs buffering so aggregateCatalogPages can walk
// its pagination server-side.
func coalescablePath(path string) bool {
	p := path
	if stripped, ok := stripChatGPTBackendPath(path); ok {
		p = stripped
	}
	switch {
	case strings.HasPrefix(p, "/ps/plugins/"),
		p == "/plugins/installed",
		strings.HasPrefix(p, "/plugins/featured"):
		return true
	}
	return false
}

// flightKey is everything that a shared answer depends on. What is left out here gives somebody the
// answer of somebody else. The account goes by its name in this pool: two of them may have the same
// workspace, or no word of theirs, and a token is another one in each session.
type flightKey struct {
	path, query string
	provider    accounts.Provider
	account     string
	user        string // whom the client names, which goes on to the provider
}

func flightKeyOf(r *http.Request, account accounts.Account) flightKey {
	return flightKey{r.URL.Path, r.URL.RawQuery, account.Provider, account.ID, r.Header.Get("ChatGPT-User-Id")}
}

// responseRecorder buffers a full HTTP response so it can be shared across a
// flight and replayed to each waiting client.
type responseRecorder struct {
	header http.Header
	buf    bytes.Buffer
	code   int
}

func (r *responseRecorder) Header() http.Header {
	if r.header == nil {
		r.header = make(http.Header)
	}
	return r.header
}

func (r *responseRecorder) WriteHeader(code int) {
	r.code = code
}

func (r *responseRecorder) Write(p []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.buf.Write(p)
}
