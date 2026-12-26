package claude

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// What tests call by a shorter name than the program does.

func VerifyAccessToken(ctx context.Context, client *http.Client, accessToken string) error {
	_, err := VerifyAccessTokenIdentity(ctx, client, accessToken)
	return err
}

// ObservedFeatureUsageWindows reads model-scoped quota from a real Claude
// response. Account-wide windows are available from ObservedUsageWindows so
// the controller can schedule the next check from the provider reset.
func ObservedFeatureUsageWindows(header http.Header, now time.Time) []accounts.UsageWindow {
	var observed []accounts.UsageWindow
	for _, window := range ObservedUsageWindows(header, now) {
		if window.Feature != "" {
			observed = append(observed, window)
		}
	}
	return observed
}

// FetchOrganizationUUID is FetchResetProfile's organization alone.
func FetchOrganizationUUID(ctx context.Context, client *http.Client, accessToken string) (string, error) {
	profile, err := FetchResetProfile(ctx, client, accessToken)
	return profile.OrganizationUUID, err
}

// CredentialRefreshState returns one current credential snapshot and whether
// status should enter the account-disk publication transaction to refresh it.
// The refresh path rechecks this state under its per-profile refresh lock, so a
// concurrent rotation between this preflight and refresh remains harmless.
func (s Store) CredentialRefreshState(ctx context.Context, profile Profile, now time.Time) (accounts.Account, *CredentialInfo, bool, error) {
	configDir := s.ClaudeConfigDir(profile.Name)
	current, ok := s.FindProfile(profile.Name)
	if !ok || profileInstancePathKey(s.ClaudeConfigDir(current.Name)) != profileInstancePathKey(configDir) {
		return accounts.Account{}, nil, false, fmt.Errorf("Claude profile %q is no longer current", profile.Name)
	}
	credential, err := s.ReadCredential(ctx, configDir)
	if err != nil {
		return accounts.Account{}, nil, false, err
	}
	if credential == nil || credential.AccessToken == "" {
		return accounts.Account{}, credential, false, noAccessTokenError(profile.Name, credential)
	}
	if err := longLivedCredentialError(profile.Name, credential, now); err != nil {
		return accounts.Account{}, credential, false, err
	}
	account, ok := profileAccount(current, configDir, credential)
	if !ok {
		return accounts.Account{}, credential, false, fmt.Errorf("Claude profile %q has no usable credential", profile.Name)
	}
	needsRefresh := credential.RefreshToken != "" && credentialExpiredAt(credential, 60*time.Second, now)
	return account, credential, needsRefresh, nil
}

// capturedLog swaps the process-wide slog default for a text handler writing
// to a buffer, and runs onRecord (when set) for every record, on the logging
// goroutine, before the call that logged returns.
type capturedLog struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	onRecord func(slog.Record)
}

func (c *capturedLog) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *capturedLog) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

type capturedLogHandler struct {
	slog.Handler
	log *capturedLog
}

func (h capturedLogHandler) Handle(ctx context.Context, record slog.Record) error {
	err := h.Handler.Handle(ctx, record)
	if h.log.onRecord != nil {
		h.log.onRecord(record)
	}
	return err
}

func captureLog(t *testing.T) *capturedLog {
	t.Helper()
	captured := &capturedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(capturedLogHandler{Handler: slog.NewTextHandler(captured, nil), log: captured}))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return captured
}
