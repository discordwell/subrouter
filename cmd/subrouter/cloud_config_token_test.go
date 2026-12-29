package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/broker"
)

// cloud.json held the machine's own token until December 2026, and the build before finds it there. Every session that runs sends it, so
// a command that writes the file and changes the token locks them all out at once. That happened three times: a stricter
// Config.Validate makes a file that worked yesterday one that cannot be read, and the command that mends it began anew.
func TestNoCommandLosesTheTokenInTheCloudConfig(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef0123456789a"
	for was, kept := range map[string]string{
		`{"version":1,"baseUrl":"https://cmux.test","localProxyToken":"` + token + `","credentialSource":"team"}`:  "cloud.json",
		`{"version":1,"baseUrl":"https://cmux.test","localProxyToken":"` + token + `","credentialSource":"bogus"}`: "cloud.json", // Validate refuses it
		`{"localProxyToken":"` + token: "cloud.json.corrupt", // nobody can read it, and a person may
	} {
		home := sandboxHostConfig(t)
		path := filepath.Join(home, "cloud.json")
		putFile(t, path, was)
		if _, err := broker.LoadConfig(path); (err == nil) != strings.Contains(was, `"team"`) {
			t.Fatalf("fixture: %s reads as %v", was, err)
		}
		local := healthServer(t, http.StatusOK)
		t.Setenv("SUBROUTER_LOCAL_BASE_URL", local.URL+"/v1")
		runner := srRunner{program: "sr", in: strings.NewReader(""), out: io.Discard, errOut: io.Discard, client: local.Client()}
		if err := runner.run(t.Context(), []string{"storage", "local"}); err != nil {
			t.Fatalf("%s: %v", was, err)
		}
		if now, err := os.ReadFile(filepath.Join(home, kept)); err != nil || !strings.Contains(string(now), token) {
			t.Errorf("of %s this is left in %s: %s, %v", was, kept, now, err)
		}
	}

	// A caller that never held the token leaves it.
	path := filepath.Join(t.TempDir(), "cloud.json")
	for _, held := range []string{token, ""} {
		if err := broker.SaveConfig(path, broker.Config{BaseURL: "https://cmux.test", LocalProxyToken: held, CredentialSource: broker.CredentialSourceLocal}); err != nil {
			t.Fatal(err)
		}
	}
	if raw, err := broker.LoadConfigRaw(path); err != nil || raw.LocalProxyToken != token {
		t.Errorf("saved without it, the file has %q, %v", raw.LocalProxyToken, err)
	}
}
