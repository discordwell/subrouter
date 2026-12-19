package accounts

// CodexServingRefusal is why a serving daemon refuses a stored Codex record.
// The empty value is a record it serves.
type CodexServingRefusal string

const (
	// CodexRefusalPersonalLogin is an interactive-import record: the person's
	// own Codex login, brought in by `sr import` or exported to ~/.codex by a
	// switch.
	CodexRefusalPersonalLogin CodexServingRefusal = "personal-login"
	// CodexRefusalLegacy is a record with no trusted provenance: stored before
	// isolated logins existed, or by a build that wrote an origin this one does
	// not know.
	CodexRefusalLegacy CodexServingRefusal = "legacy"
	// CodexRefusalSharesPersonalLogin is a record of trusted provenance whose
	// refresh-token chain is the one ~/.codex/auth.json holds.
	CodexRefusalSharesPersonalLogin CodexServingRefusal = "shares-personal-login"
)

// CodexServingCheck answers, for stored Codex records, the question the
// serving daemon's isolation gate asks before it refreshes one: would it serve
// this record, and if not, why. The gate (validateServingCredentialIsolation)
// and the account manager's views (sr status, sr list, the isolation commands)
// all ask it, so they cannot disagree.
type CodexServingCheck struct {
	personalRefreshToken string
	// requireIsolatedOrigin is the daemon's provenance rule. Only a store
	// built without RequireIsolatedOAuth turns it off.
	requireIsolatedOrigin bool
}

// ReadCodexServingCheck reads the person's own Codex login (~/.codex/auth.json)
// once, for the daemon's rules. A missing, unreadable or malformed file shares
// no chain: explicit provenance is the serving authority, and the file is only
// a defense-in-depth check for a known shared refresh token, so an unrelated
// broken file must not disable every isolated account on a shared server.
func ReadCodexServingCheck() CodexServingCheck {
	check := CodexServingCheck{requireIsolatedOrigin: true}
	if active, ok, err := ReadActiveCodexAuth(); err == nil && ok && active.Tokens != nil {
		check.personalRefreshToken = active.Tokens.RefreshToken
	}
	return check
}

// Refusal is why the daemon refuses account, or "" when it serves it. The
// daemon refreshes only Codex OAuth records, so an API key, another
// provider's record and a record with no tokens are never refused here.
func (c CodexServingCheck) Refusal(account StoredCodexAccount) CodexServingRefusal {
	if account.IsAPIKey() || account.ProviderOrDefault() != ProviderCodex || account.Auth.Tokens == nil {
		return ""
	}
	if c.requireIsolatedOrigin {
		switch account.OAuthCredentialOrigin {
		case CodexOAuthOriginIsolatedServerLogin, CodexOAuthOriginServerAttested:
		case CodexOAuthOriginInteractiveImport:
			return CodexRefusalPersonalLogin
		default:
			return CodexRefusalLegacy
		}
	}
	if c.personalRefreshToken != "" && c.personalRefreshToken == account.Auth.Tokens.RefreshToken {
		return CodexRefusalSharesPersonalLogin
	}
	return ""
}
