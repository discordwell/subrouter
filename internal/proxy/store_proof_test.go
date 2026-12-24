//go:build !windows

package proxy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// The relay of an agent that a build before control.sock launched asks for this proof on each new connection, and answers its
// agent with 502 without it. So an update would cut those agents. It is what that relay works out for itself: the name of the
// store, and the challenge under the store's key. Nobody elsewhere is told it.
func TestHealthProvesTheStoreToAnOldRelay(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store, link := filepath.Join(root, "codex", "accounts"), filepath.Join(root, "link")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	keyFile, key, challenge := filepath.Join(root, "codex", ".store-authority-key"), strings.Repeat("k", 32), strings.Repeat("0a", 32)
	if err := os.WriteFile(keyFile, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	asked, _ := hex.DecodeString(challenge)
	name, mac := sha256.Sum256([]byte("subrouter-account-store-v1\x00"+store)), hmac.New(sha256.New, []byte(key))
	mac.Write(asked)
	wantID, wantProof := hex.EncodeToString(name[:]), hex.EncodeToString(mac.Sum(nil))

	server := Server{AccountRef: NewAccountRef(accounts.CodexStore{Dir: filepath.Join(link, "codex", "accounts")}, nil, nil)}
	ask := func(handler http.Handler, from, challenge string) (id, proof string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:31415/_subrouter/health", nil)
		r.RemoteAddr = from
		r.Header.Set("X-Subrouter-Store-Challenge", challenge)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var body struct {
			ID    string `json:"account_store_id"`
			Proof string `json:"account_store_proof"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK {
			t.Fatalf("health: %d %s", w.Code, w.Body)
		}
		if w.Header().Get("Connection") == "close" || w.Body.Len() > 16<<10 {
			t.Errorf("the relay takes no answer that ends the connection, or is over 16 KiB (%d)", w.Body.Len())
		}
		return body.ID, body.Proof
	}
	const here = "127.0.0.1:50000"
	if id, proof := ask(server.Handler(), here, challenge); id != wantID || proof != wantProof {
		t.Errorf("the proof is %s %s, want %s %s", id, proof, wantID, wantProof)
	}
	none := func(when string, handler http.Handler, from, challenge string) {
		t.Helper()
		if id, proof := ask(handler, from, challenge); id+proof != "" {
			t.Errorf("%s: a proof is given", when)
		}
	}
	none("a caller from the tailnet", server.Handler(), "100.64.0.9:50000", challenge)
	none("the public address", server.PublicHandler(), here, challenge)
	none("a challenge that is none", server.Handler(), here, "0a")
	if err := os.Chmod(keyFile, 0o644); err != nil {
		t.Fatal(err)
	}
	none("a key that others can read", server.Handler(), here, challenge)
	if err := os.Remove(keyFile); err != nil {
		t.Fatal(err)
	}
	none("no key", server.Handler(), here, challenge)
	if _, err := os.Lstat(keyFile); err == nil {
		t.Error("a question made a key")
	}
}
