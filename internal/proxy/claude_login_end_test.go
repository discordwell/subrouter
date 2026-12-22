package proxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
)

// The status rows carry the day each login ends, and the log says it once a
// day for the ones that end soon, however often the accounts are read.
func TestUsageStatusSaysWhenAClaudeLoginEnds(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	store := agentclaude.Store{Dir: t.TempDir()}
	soon := time.Now().Add(4 * 24 * time.Hour).Truncate(time.Millisecond)
	ends := map[string]time.Time{"soon": soon, "later": soon.Add(20 * 24 * time.Hour), "unknown": {}}
	for name, end := range ends {
		credential := agentclaude.CredentialInfo{AccessToken: name + "-a", RefreshToken: name + "-r", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
		if !end.IsZero() {
			credential.RefreshTokenExpiresAt = end.UnixMilli()
		}
		if err := store.ImportProfileCredential(name, credential); err != nil {
			t.Fatal(err)
		}
	}
	ref := &AccountRef{store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: store, client: &http.Client{
		Transport: proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}),
	}}
	for range 3 {
		statuses := ref.UsageStatusesFresh(context.Background())
		if len(statuses) != len(ends) {
			t.Fatalf("%d rows, want %d", len(statuses), len(ends))
		}
		for _, status := range statuses {
			if !status.LoginEndsAt.Equal(ends[status.ID]) {
				t.Errorf("%s ends %s, want %s", status.ID, status.LoginEndsAt, ends[status.ID])
			}
		}
	}
	if got := strings.Count(logs.String(), "Claude login ends soon"); got != 1 || !strings.Contains(logs.String(), "sr claude addr soon") {
		t.Fatalf("%d warnings, want 1 for the one account:\n%s", got, logs.String())
	}
}
