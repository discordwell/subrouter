package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// Codex asks for the plugin catalog at each start, and subrouter walks its pages for it, once for all who ask at the
// same moment. Answers kept between requests once gave page 1 to whoever asked for page 2: Codex asked 3,598 times in
// one turn, 5.3 GB came, and the Mac crashed (July 2026). Each unit had passed its own tests, so these go in at the door.

func pluginTestServer(t *testing.T, upstream *httptest.Server) http.Handler {
	t.Helper()
	return pluginTestServerSharing(t, upstream, nil)
}

// pluginTestServerSharing is pluginTestServer on the single-flight the test passes, so it can see who waits.
func pluginTestServerSharing(t *testing.T, upstream *httptest.Server, flight *singleFlight) http.Handler {
	t.Helper()
	codexUpstream, err := url.Parse(upstream.URL + "/backend-api/codex")
	if err != nil {
		t.Fatal(err)
	}
	return Server{
		CodexUpstream: codexUpstream,
		Accounts: []accounts.Account{
			{ID: "codex-account", AuthMode: accounts.AuthModeOAuth, Token: "oauth-token", AccountID: "acct-a"},
			{ID: "another", AuthMode: accounts.AuthModeOAuth, Token: "another-token", AccountID: "acct-b"},
			{ID: "seat", AuthMode: accounts.AuthModeOAuth, Token: "seat-token", AccountID: "acct-a"}, // another person in the first one's workspace
			{ID: "old", AuthMode: accounts.AuthModeOAuth, Token: "old-token"},                        // without the id of its workspace
			{ID: "older", AuthMode: accounts.AuthModeOAuth, Token: "older-token"},
		},
		Sessions:     newSessionStore(t),
		Scheduler:    selectacct.NewScheduler(nil),
		MaxBodyBytes: 1 << 20,
		CacheFlight:  flight,
	}.Handler()
}

const (
	catalogPath   = "/backend-api/ps/plugins/list?scope=GLOBAL&limit=1"
	installedPath = "/backend-api/ps/plugins/installed?scope=USER"
)

// catalogOf is a provider whose catalog has so many pages, each of one plugin. before may answer in its place.
func catalogOf(t *testing.T, pages int, before func(page int, w http.ResponseWriter) bool) (upstream *httptest.Server, asked *atomic.Int32) {
	t.Helper()
	asked = &atomic.Int32{}
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		page := 1
		_, _ = fmt.Sscanf(r.URL.Query().Get("pageToken"), "page-%d", &page)
		if before != nil && before(page, w) {
			return
		}
		next := ""
		if page < pages {
			next = fmt.Sprintf(`"next_page_token":"page-%d"`, page+1)
		}
		fmt.Fprintf(w, `{"plugins":[{"id":"p%d"}],"pagination":{%s}}`, page, next)
	}))
	t.Cleanup(upstream.Close)
	return upstream, asked
}

// wholeCatalog is what a client has to get of it: every plugin, and no word of a page to come.
func wholeCatalog(pages int) string {
	var all []string
	for page := range pages {
		all = append(all, fmt.Sprintf(`{"id":"p%d"}`, page+1))
	}
	return `{"pagination":{},"plugins":[` + strings.Join(all, ",") + `]}`
}

func asksForPlugins(handler http.Handler, ctx context.Context, path string, header http.Header) (int, string) {
	// As behind a real server, where a body that breaks off makes ReverseProxy panic.
	r := requestFromHere(http.MethodGet, path, nil).WithContext(context.WithValue(ctx, http.ServerContextKey, &http.Server{}))
	for name, values := range header {
		r.Header[name] = values
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// Nothing is kept: the same question again is asked again, and another question gets its own answer. Codex itself keeps
// the catalog for three hours, so a cache here saves nothing.
func TestPluginListPageTwoIsNeverPageOne(t *testing.T) {
	var asked atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%d %s", asked.Add(1), r.URL.Query().Get("scope"))
	}))
	defer upstream.Close()
	handler := pluginTestServer(t, upstream)
	for i, scope := range []string{"USER", "GLOBAL", "WORKSPACE", "USER", "USER"} {
		if code, got := asksForPlugins(handler, t.Context(), "/backend-api/ps/plugins/installed?scope="+scope, nil); code != http.StatusOK || got != fmt.Sprintf("%d %s", i+1, scope) {
			t.Fatalf("question %d, for %s, is answered %d %q", i+1, scope, code, got)
		}
	}
}

// Clients who ask the same at the same moment share one walk, and each gets the whole catalog. (Those who waited once
// got 173 and 209 of 2,285 entries, and kept them for three hours.)
func TestConcurrentCatalogRequestsShareOneCompleteWalk(t *testing.T) {
	const pages, clients = 4, 6
	flight := newSingleFlight()
	upstream, asked := catalogOf(t, pages, func(page int, _ http.ResponseWriter) bool {
		for end := time.Now().Add(10 * time.Second); page == 1 && flight.waiting() < clients-1 && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		return false
	})
	proxy := newProxyTestServer(t, pluginTestServerSharing(t, upstream, flight)) // a real one, which cuts what is longer than was said
	var all sync.WaitGroup
	for range clients {
		all.Go(func() {
			request, _ := http.NewRequest(http.MethodGet, proxy.URL+catalogPath, nil)
			request.Header.Set("X-Subrouter-Account", "codex-account") // two accounts share no answer
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Error(err)
				return
			}
			defer response.Body.Close()
			if got, err := io.ReadAll(response.Body); err != nil || response.StatusCode != http.StatusOK || string(got) != wholeCatalog(pages) {
				t.Errorf("a client got %d %s, %v", response.StatusCode, got, err)
			}
		})
	}
	all.Wait()
	if got := asked.Load(); got != pages {
		t.Errorf("%d pages were asked for, want one walk of %d", got, pages)
	}
}

// Whoever asks something else at the same moment, or by another account of the pool, gets an answer of his own. Until 2026-12-29 two
// people in one workspace shared one, and so did two accounts whose records name no workspace, when their clients named one user.
func TestWhoAsksSomethingElseSharesNoAnswer(t *testing.T) {
	by := func(account, user string) http.Header {
		return http.Header{"X-Subrouter-Account": {account}, "Chatgpt-User-Id": {user}}
	}
	questions := []struct {
		path   string
		header http.Header
	}{
		{installedPath, by("codex-account", "alice")},
		{installedPath + "&pageToken=B", by("codex-account", "alice")},
		{"/backend-api/plugins/installed?scope=USER", by("codex-account", "alice")},
		{installedPath, by("codex-account", "bob")},
		{installedPath, by("another", "alice")},
		{installedPath, by("another", "")},
		{installedPath, by("seat", "alice")},
		{installedPath, by("old", "")},
		{installedPath, by("older", "")},
		{installedPath, by("old", "alice")},
		{installedPath, by("older", "alice")},
		{installedPath, by("codex-account", "")},
	}
	var asked atomic.Int32
	everybody := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := asked.Add(1)
		if int(n) == len(questions) {
			close(everybody)
		}
		select {
		case <-everybody:
		case <-time.After(5 * time.Second):
		}
		fmt.Fprint(w, n)
	}))
	defer upstream.Close()
	handler := pluginTestServer(t, upstream)
	var all sync.WaitGroup
	for _, q := range questions {
		all.Go(func() { asksForPlugins(handler, t.Context(), q.path, q.header) })
	}
	all.Wait()
	if got := asked.Load(); int(got) != len(questions) {
		t.Errorf("%d different questions at one moment were asked upstream %d times", len(questions), got)
	}
}

// A walk that does not come to its end is an error. A part of the catalog looks like the whole of it, and Codex keeps
// what it gets for three hours.
func TestCatalogWalkFailureIsAnErrorNotAPartialBody(t *testing.T) {
	broken, _ := catalogOf(t, 4, func(page int, w http.ResponseWriter) bool {
		if page == 3 {
			w.WriteHeader(http.StatusInternalServerError)
		}
		return page == 3
	})
	other, _ := catalogOf(t, 4, func(page int, w http.ResponseWriter) bool {
		if page == 3 {
			_, _ = io.WriteString(w, `{"detail":"busy"}`)
		}
		return page == 3
	})
	endless, _ := catalogOf(t, catalogAggregateMaxPages+1, nil)
	for name, upstream := range map[string]*httptest.Server{"a page fails": broken, "a page is something else": other, "more pages than are walked": endless} {
		if code, got := asksForPlugins(pluginTestServer(t, upstream), t.Context(), catalogPath, nil); code < 500 {
			t.Errorf("%s: %d with %d bytes", name, code, len(got))
		}
	}
}

// The first who asked leaves in the middle of the walk. The others wait for it, so it goes on.
func TestLeaderDisconnectDoesNotCancelSharedWalk(t *testing.T) {
	ctx, leaves := context.WithCancel(t.Context())
	upstream, asked := catalogOf(t, 3, func(page int, _ http.ResponseWriter) bool {
		if page == 2 {
			leaves()
			time.Sleep(50 * time.Millisecond)
		}
		return false
	})
	asksForPlugins(pluginTestServer(t, upstream), ctx, catalogPath, nil)
	if got := asked.Load(); got != 3 {
		t.Errorf("the walk ended after %d of 3 pages", got)
	}
}

// The provider breaks off in the middle of an answer, and ReverseProxy panics. The client gets a 502 and no dropped
// connection, and the next one does not wait for ever for the first (upstream's #371).
func TestCatalogFlightSurvivesUpstreamBodyAbort(t *testing.T) {
	upstream, asked := catalogOf(t, 1, nil)
	whole := upstream.Config.Handler
	upstream.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked.Load() > 0 {
			whole.ServeHTTP(w, r)
			return
		}
		asked.Add(1)
		w.Header().Set("Content-Length", "4096")
		_, _ = io.WriteString(w, `{"plugins":[`)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	handler := pluginTestServer(t, upstream)
	for _, want := range []int{http.StatusBadGateway, http.StatusOK} {
		if code, got := asksForPlugins(handler, t.Context(), installedPath, nil); code != want {
			t.Errorf("answered %d %q, want %d", code, got, want)
		}
	}
}
