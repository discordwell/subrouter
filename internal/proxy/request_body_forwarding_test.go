package proxy

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// The provider gets what Codex sent, to the last byte: packed in any way or not, of a length that it said or not, and longer than what
// is looked through (MaxBodyBytes). And the chat's name that stands in there is found, so that also a long chat keeps its account. The
// stories of internal/edge hold that for turns of a plain body.
func TestProxyForwardsRequestBodyByteIdentical(t *testing.T) {
	var got []byte
	var as string
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		as = r.Header.Get("Content-Encoding")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1"}`)
	}))
	defer pool.Close()
	server := codexEgressServer(t, mustParseURL(t, pool.URL), nil, 1)
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()
	pack := map[string]func([]byte) []byte{
		"": func(body []byte) []byte { return body },
		"gzip": func(body []byte) []byte {
			var packed bytes.Buffer
			w := gzip.NewWriter(&packed)
			_, _ = w.Write(body)
			_ = w.Close()
			return packed.Bytes()
		},
		"zstd": func(body []byte) []byte {
			w, _ := zstd.NewWriter(nil)
			return w.EncodeAll(body, nil)
		},
	}
	for encoding, packed := range pack {
		for size, long := range map[string]int{"short": 1 << 10, "long": 3 << 20} {
			for _, length := range []string{"known", "unknown"} {
				chat := strings.Join([]string{"chat", encoding, size, length}, "-")
				sent := packed([]byte(`{"model":"gpt-5.3-codex","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` +
					strings.Repeat("x", long) + `"}]}],"client_metadata":{"session_id":"` + chat + `"}}`))
				var from io.Reader = bytes.NewReader(sent)
				if length == "unknown" {
					from = io.MultiReader(from)
				}
				request, _ := http.NewRequest(http.MethodPost, proxy.URL+"/responses", from)
				request.Header = http.Header{"Content-Type": {"application/json"}}
				if encoding != "" {
					request.Header.Set("Content-Encoding", encoding)
				}
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
				_, found := server.Sessions.Get("codex", chat)
				if response.StatusCode != http.StatusOK || !bytes.Equal(got, sent) || as != encoding || !found {
					t.Errorf("%s: answered %d; of %d bytes the provider got %d, or others, as %q; the chat is found: %v",
						chat, response.StatusCode, len(sent), len(got), as, found)
				}
			}
		}
	}
}
