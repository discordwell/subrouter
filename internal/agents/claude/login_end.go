package claude

import (
	"log/slog"
	"strings"
	"time"
)

// loginEndsEarlyBy is how long before its date (refreshTokenExpiresAt) a
// Claude login may already end. Claude Code 2.1.355 gives the same span: for a
// date of 2027-01-11, `claude auth status --text` prints "Sign-in ends:
// between 2027-01-08 and 2027-01-11". Anthropic documents that, and that use
// does not extend a login (code.claude.com/docs/en/authentication), but not
// how long a login lasts. The one timed here lived between 25 days 20 hours
// and 28 days 14 hours. The log line "Claude login ended" says what to correct
// this to.
const loginEndsEarlyBy = 3 * 24 * time.Hour

const loginEndNotice = 8 * 24 * time.Hour

// LoginEndsAt is the latest a login ends, zero when nobody said.
func (credential *CredentialInfo) LoginEndsAt() time.Time {
	if credential == nil || credential.RefreshTokenExpiresAt <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(credential.RefreshTokenExpiresAt)
}

// LoginEndsSoon reports whether a login that ends by endsAt is due for a new
// sign-in.
func LoginEndsSoon(endsAt, now time.Time) bool {
	return !endsAt.IsZero() && !now.Before(endsAt.Add(-loginEndsEarlyBy-loginEndNotice))
}

// LoginEndWords says when a login that ends by endsAt ends.
func LoginEndWords(endsAt time.Time) string {
	endsAt = endsAt.UTC()
	return "login ends between " + endsAt.Add(-loginEndsEarlyBy).Format(time.DateOnly) + " and " + endsAt.Format(time.DateOnly)
}

func logEndedLogin(name string, credential *CredentialInfo, refusal error) {
	endsAt := credential.LoginEndsAt()
	if endsAt.IsZero() || !strings.Contains(strings.ToLower(refusal.Error()), "refresh token expired") {
		return
	}
	slog.Warn("Claude login ended", "profile", name, "its_date", endsAt.UTC().Format(time.RFC3339),
		"hours_before_its_date", int(time.Until(endsAt).Round(time.Hour).Hours()))
}

// RefreshTokenRefused reports the provider's own refusal of a refresh token:
// it is spent or revoked, and waiting does not bring it back.
func RefreshTokenRefused(err error) bool {
	if err == nil {
		return false
	}
	said := strings.ToLower(err.Error())
	return strings.Contains(said, "invalid_grant") || strings.Contains(said, "refresh_token_reused")
}
