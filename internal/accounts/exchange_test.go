package accounts

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func exchangeClocks(t *testing.T, reach, answer time.Duration) {
	previousReach, previousAnswer := exchangeReach, exchangeAnswer
	exchangeReach, exchangeAnswer = reach, answer
	t.Cleanup(func() { exchangeReach, exchangeAnswer = previousReach, previousAnswer })
}

// Until the request is on its way its clock is short, and then it is long: the
// refresh token is spent and the answer has the next one. Neither is endless.
func TestAnExchangeHasTwoClocks(t *testing.T) {
	gone := roundTrip(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	const never = time.Hour
	for _, c := range []struct {
		name          string
		transport     http.RoundTripper
		thinks        time.Duration
		reach, answer time.Duration
		answers       bool
	}{
		{name: "a network that is gone", transport: gone, reach: 50 * time.Millisecond, answer: never},
		{name: "a provider that thinks for long", transport: http.DefaultTransport, thinks: 400 * time.Millisecond, reach: 100 * time.Millisecond, answer: never, answers: true},
		{name: "a provider that says nothing", transport: http.DefaultTransport, thinks: 5 * time.Second, reach: never, answer: 100 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			exchangeClocks(t, c.reach, c.answer)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-time.After(c.thinks):
				case <-r.Context().Done():
				}
				_, _ = io.WriteString(w, "answer")
			}))
			defer server.Close()
			req, _ := http.NewRequest(http.MethodPost, server.URL, nil)
			done := make(chan error, 1)
			go func() {
				_, body, err := Exchange(context.Background(), &http.Client{Transport: c.transport}, req)
				if err == nil && string(body) != "answer" {
					err = errors.New("another answer")
				}
				done <- err
			}()
			select {
			case err := <-done:
				if (err == nil) != c.answers {
					t.Fatalf("the exchange ended with %v", err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("the exchange has no end")
			}
		})
	}
}

// A worker that is told to leave has two minutes (cmd/subrouter/supervisor.go).
// An answer that came in time is on the disk by then.
func TestAnExchangeEndsBeforeItsWorker(t *testing.T) {
	if exchangeAnswer < 90*time.Second || exchangeAnswer+codexSaveTimeout > 115*time.Second {
		t.Fatalf("%s for the answer and %s to save it", exchangeAnswer, codexSaveTimeout)
	}
}

// What is no login is not saved as one: the old one stays, and the error says
// what came.
func TestACodexAnswerWithoutALoginChangesNothing(t *testing.T) {
	for _, answer := range []string{`{}`, `{"refresh_token":"next"}`, `not an answer`, ``} {
		t.Run(answer, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			store := CodexStore{Dir: t.TempDir()}
			seedChainAccount(t, store, "chain@example.com", "refresh-gen-0")
			account, _, _ := store.FindStoredKey("chain@example.com")
			client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
			})}
			if _, renewed, err := store.RefreshStored(context.Background(), client, account); err == nil || renewed {
				t.Fatalf("renewed %v (%v)", renewed, err)
			}
			stored, _, _ := store.FindStoredKey("chain@example.com")
			if stored.Auth.Tokens.RefreshToken != "refresh-gen-0" || stored.Auth.Tokens.AccessToken != account.Auth.Tokens.AccessToken {
				t.Fatalf("the record holds %+v", stored.Auth.Tokens)
			}
		})
	}
}
