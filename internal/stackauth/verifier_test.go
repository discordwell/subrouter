package stackauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"
)

// stack is the service that signs the tokens, with the keys that it shows at the moment.
type stack struct {
	keys  map[string]*ecdsa.PrivateKey
	asked int
}

func (s *stack) RoundTrip(r *http.Request) (*http.Response, error) {
	s.asked++
	var keys []map[string]string
	for id, key := range s.keys {
		public, _ := key.PublicKey.Bytes()
		keys = append(keys, map[string]string{"kid": id, "kty": "EC", "crv": "P-256", "alg": "ES256",
			"x": base64.RawURLEncoding.EncodeToString(public[1:33]), "y": base64.RawURLEncoding.EncodeToString(public[33:])})
	}
	body, _ := json.Marshal(map[string]any{"keys": keys})
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body))), Request: r}, nil
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func signed(t *testing.T, key *ecdsa.PrivateKey, header, claims map[string]any) string {
	t.Helper()
	head, _ := json.Marshal(header)
	body, _ := json.Marshal(claims)
	text := base64.RawURLEncoding.EncodeToString(head) + "." + base64.RawURLEncoding.EncodeToString(body)
	sum := sha256.Sum256([]byte(text))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...))
}

// Who gets into a hosted server: a person who has signed in to this project and chosen a team, by a token
// that Stack signed and that still counts. Anybody can write everything else into one.
func TestWhoGetsIntoAHostedServer(t *testing.T) {
	now := time.Now()
	key := newKey(t)
	service := &stack{keys: map[string]*ecdsa.PrivateKey{"key-1": key}}
	verifier := &Verifier{APIURL: "https://stack.example", ProjectID: "ours", HTTPClient: &http.Client{Transport: service}, Now: func() time.Time { return now }}
	type fields map[string]any
	for _, c := range []struct {
		name           string
		header, claims fields // what differs from a good one
		by             *ecdsa.PrivateKey
		in             bool
	}{
		{"a good one", nil, nil, key, true},
		{"one without a type", fields{"typ": ""}, nil, key, true},
		{"for one audience", nil, fields{"aud": "ours"}, key, true},
		{"a clock that is a little off", nil, fields{"exp": now.Add(-10 * time.Second).Unix()}, key, true},
		{"over", nil, fields{"exp": now.Add(-time.Hour).Unix()}, key, false},
		{"without an end", nil, fields{"exp": 0}, key, false},
		{"not yet", nil, fields{"nbf": now.Add(time.Hour).Unix()}, key, false},
		{"another project", nil, fields{"project_id": "theirs"}, key, false},
		{"another issuer", nil, fields{"iss": "https://stack.example/projects/theirs"}, key, false},
		{"another audience", nil, fields{"aud": []string{"theirs"}}, key, false},
		{"no audience", nil, fields{"aud": nil}, key, false},
		{"nobody", nil, fields{"sub": ""}, key, false},
		{"no team", nil, fields{"selected_team_id": " "}, key, false},
		{"anonymous", nil, fields{"is_anonymous": true}, key, false},
		{"restricted", nil, fields{"is_restricted": true}, key, false},
		{"another role", nil, fields{"role": "anon"}, key, false},
		{"signed by somebody else", nil, nil, newKey(t), false},
		{"no signature wanted", fields{"alg": "none"}, nil, key, false},
		{"another algorithm", fields{"alg": "HS256"}, nil, key, false},
		{"another type", fields{"typ": "JWE"}, nil, key, false},
		{"something that has to be understood", fields{"crit": []string{"exp"}}, nil, key, false},
	} {
		header := fields{"alg": "ES256", "kid": "key-1", "typ": "JWT"}
		claims := fields{"sub": "user", "project_id": "ours", "selected_team_id": "team", "email": "me@example.com", "role": "authenticated",
			"iss": "https://stack.example/projects/ours", "aud": []string{"ours", "other"}, "exp": now.Add(time.Hour).Unix()}
		maps.Copy(header, c.header)
		maps.Copy(claims, c.claims)
		who, err := verifier.Verify(t.Context(), signed(t, c.by, header, claims))
		if (err == nil) != c.in || c.in && (who.SelectedTeamID != "team" || who.Subject != "user" || who.Email != "me@example.com") {
			t.Errorf("%s: %+v (%v), want in: %t", c.name, who, err, c.in)
		}
	}
}

// Stack changes its keys when it likes, and nobody says so. A new one counts at once, one that it took back not for long, and
// whoever makes tokens up does not have Stack asked each time.
func TestWhichKeysOfStackCount(t *testing.T) {
	now := time.Now()
	key := newKey(t)
	service := &stack{keys: map[string]*ecdsa.PrivateKey{"key-1": key}}
	verifier := &Verifier{APIURL: "https://stack.example", ProjectID: "ours", HTTPClient: &http.Client{Transport: service}, Now: func() time.Time { return now }}
	verify := func(id string, by *ecdsa.PrivateKey) error {
		_, err := verifier.Verify(t.Context(), signed(t, by, map[string]any{"alg": "ES256", "kid": id}, map[string]any{"sub": "user", "project_id": "ours",
			"selected_team_id": "team", "role": "authenticated", "iss": "https://stack.example/projects/ours", "aud": "ours", "exp": now.Add(time.Hour).Unix()}))
		return err
	}
	if err := verify("key-1", key); err != nil {
		t.Fatal(err)
	}
	service.asked = 0
	now = now.Add(5 * time.Minute)
	for _, id := range []string{"key-1", "made-up", "another"} {
		for range 10 {
			if verify(id, newKey(t)) == nil {
				t.Fatal("somebody else's signature counts")
			}
		}
	}
	if service.asked != 1 {
		t.Errorf("Stack was asked for its keys %d times over 30 tokens that somebody made up, want once", service.asked)
	}

	// Right after the start, and under the old name.
	verifier = &Verifier{APIURL: verifier.APIURL, ProjectID: verifier.ProjectID, HTTPClient: verifier.HTTPClient, Now: verifier.Now}
	for _, id := range []string{"key-1", "key-2", "key-2"} {
		service.keys = map[string]*ecdsa.PrivateKey{id: newKey(t)}
		if err := verify(id, service.keys[id]); err != nil {
			t.Errorf("a new key %s: %v", id, err)
		}
		if id == "key-2" {
			now = now.Add(time.Minute)
		}
	}
	// No token comes with the new one, by which the program would hear of it.
	back := service.keys["key-2"]
	service.keys = map[string]*ecdsa.PrivateKey{"key-3": newKey(t)}
	now = now.Add(time.Hour)
	if verify("key-2", back) == nil {
		t.Error("a key that Stack took back an hour ago lets in")
	}
}
