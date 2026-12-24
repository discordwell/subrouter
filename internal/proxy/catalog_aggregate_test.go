package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// catalogUpstream serves `pages` pages of `perPage` entries under the given
// path prefix, and records the paths it was asked for.
func catalogUpstream(t *testing.T, prefix string, pages, perPage int) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		if r.URL.Path != prefix+"/ps/plugins/list" {
			http.NotFound(w, r)
			return
		}
		page := 1
		if tok := r.URL.Query().Get("pageToken"); tok != "" {
			fmt.Sscanf(tok, "page-%d", &page)
		}
		plugins := make([]map[string]string, 0, perPage)
		for i := 0; i < perPage; i++ {
			plugins = append(plugins, map[string]string{"id": fmt.Sprintf("p%d-%d", page, i)})
		}
		body := map[string]any{"plugins": plugins, "pagination": map[string]any{"limit": perPage}}
		if page < pages {
			body["pagination"] = map[string]any{
				"limit":           perPage,
				"next_page_token": fmt.Sprintf("page-%d", page+1),
			}
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func firstPage(t *testing.T, srv *httptest.Server, prefix string) []byte {
	t.Helper()
	resp, err := srv.Client().Get(srv.URL + prefix + "/ps/plugins/list?scope=GLOBAL&limit=200")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return buf
}

func requestFor(t *testing.T, srv *httptest.Server, prefix string) (*http.Request, *url.URL) {
	t.Helper()
	// The reverse proxy hands us a request whose path has already been mapped
	// for the upstream; the upstream URL carries its own prefix.
	req := httptest.NewRequest(http.MethodGet, "/ps/plugins/list?scope=GLOBAL&limit=200", nil)
	up, err := url.Parse(srv.URL + prefix)
	if err != nil {
		t.Fatal(err)
	}
	return req, up
}

// A catalog bigger than the walk's bounds must error, not be silently
// truncated: a merged body carries no continuation token, so a client cannot
// tell a capped walk from a complete catalog and would cache the partial one.
func TestAggregateErrorsAtPageCap(t *testing.T) {
	srv, _ := catalogUpstream(t, "", catalogAggregateMaxPages+20, 2)
	req, up := requestFor(t, srv, "")

	_, pages, _, ok, err := aggregateCatalogPages(srv.Client().Transport, req, up, firstPage(t, srv, ""))
	if err == nil || ok {
		t.Fatalf("capped walk returned ok=%v err=%v, want an error", ok, err)
	}
	if pages != catalogAggregateMaxPages {
		t.Fatalf("walked %d pages, want the %d cap", pages, catalogAggregateMaxPages)
	}
}

func TestAggregateIgnoresUnrelatedResponses(t *testing.T) {
	srv, _ := catalogUpstream(t, "", 2, 1)
	up, _ := url.Parse(srv.URL)

	cases := []struct {
		name string
		path string
		body string
	}{
		{"non-catalog path", "/codex/responses", `{"plugins":[],"pagination":{"next_page_token":"x"}}`},
		{"no continuation", "/ps/plugins/list", `{"plugins":[{"id":"a"}],"pagination":{"limit":200}}`},
		{"not json", "/ps/plugins/list", `nonsense`},
		{"no plugins field", "/ps/plugins/list", `{"pagination":{"next_page_token":"x"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			out, _, _, ok, err := aggregateCatalogPages(srv.Client().Transport, req, up, []byte(tc.body))
			if ok || err != nil {
				t.Fatalf("unexpectedly aggregated: ok=%v err=%v", ok, err)
			}
			if string(out) != tc.body {
				t.Fatalf("body was modified: %s", out)
			}
		})
	}
}
