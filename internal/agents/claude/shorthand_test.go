package claude

import (
	"context"
	"net/http"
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
