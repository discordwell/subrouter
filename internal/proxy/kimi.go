package proxy

import (
	"net/http"
	"strings"
	"time"

	agentkimi "github.com/discordwell/subrouter/internal/agents/kimi"
)

func (r *AccountRef) kimiStore() agentkimi.Store {
	if r != nil {
		for _, source := range r.oauthSources {
			switch store := source.(type) {
			case agentkimi.Store:
				return store
			case *agentkimi.Store:
				if store != nil {
					return *store
				}
			}
		}
	}
	return agentkimi.ServingStore()
}

type kimiAccountImport struct {
	Label      string                   `json:"label"`
	Credential agentkimi.CredentialInfo `json:"credential,omitempty"`
	Remove     bool                     `json:"remove,omitempty"`
}

func validateKimiAccountImport(input kimiAccountImport) (string, agentkimi.CredentialInfo, bool, error) {
	label := strings.TrimSpace(input.Label)
	if _, err := agentkimi.ManagedAccountID(label); err != nil || len(label) > 160 || containsTerminalControl(label) {
		return "", input.Credential, input.Remove, invalidAccountImport("Kimi account label is invalid")
	}
	if input.Remove {
		if strings.TrimSpace(input.Credential.AccessToken) != "" || strings.TrimSpace(input.Credential.RefreshToken) != "" {
			return "", input.Credential, true, invalidAccountImport("Kimi removal must not include a credential")
		}
		return label, input.Credential, true, nil
	}
	if strings.TrimSpace(input.Credential.AccessToken) == "" || strings.TrimSpace(input.Credential.RefreshToken) == "" {
		return "", input.Credential, false, invalidAccountImport("Kimi OAuth payload is incomplete")
	}
	deviceID := strings.TrimSpace(input.Credential.OAuthDeviceID)
	if err := agentkimi.ValidateOAuthDeviceID(deviceID); err != nil {
		return "", input.Credential, false, invalidAccountImport("Kimi OAuth device identity is invalid")
	}
	if input.Credential.ExpiresAt.IsZero() || !input.Credential.ExpiresAt.After(time.Now()) {
		return "", input.Credential, false, invalidAccountImport("Kimi OAuth access token is not fresh")
	}
	return label, input.Credential, false, nil
}

// responseKimiModelCapabilityFailure recognizes the two documented Kimi 401
// responses that describe plan/model capability rather than authentication.
// Keep these exact: an arbitrary Kimi 401 must continue to invalidate the
// credential that produced it.
func responseKimiModelCapabilityFailure(response *http.Response) bool {
	return response != nil && response.StatusCode == http.StatusUnauthorized && kimiModelCapabilityErrorJSON(peekResponseBodyPrefix(response))
}

func kimiModelCapabilityErrorJSON(body []byte) bool {
	switch normalizedProviderErrorMessage(body) {
	case "your current subscription does not have access to k3. upgrade to an moderato plan or above. upgrade: https://www.kimi.com/membership/pricing?from=server_k3_error",
		"your current plan supports only kimi-k3 up to 256k context. 1m context is available on higher-tier plans. upgrade: https://www.kimi.com/membership/pricing?from=server_k3_error":
		return true
	default:
		return false
	}
}

func responseKimiUsageLimit(response *http.Response) (limited, exhausted bool) {
	if response == nil || response.StatusCode != http.StatusForbidden {
		return false, false
	}
	message := normalizedProviderErrorMessage(peekResponseBodyPrefix(response))
	for _, quotaPrefix := range []string{
		"you've reached your 5-hour usage limit",
		"you've reached your weekly (7-day) usage limit",
		"you've reached your monthly usage limit for this billing cycle",
		"your credit balance is insufficient",
		"you've reached your usage limit for this billing cycle",
	} {
		if providerMessageStartsWith(message, quotaPrefix) {
			return true, true
		}
	}
	if providerMessageStartsWith(message, "you've reached your concurrent request limit") {
		return true, false
	}
	return false, false
}

func providerMessageStartsWith(message, leadingSentence string) bool {
	return message == leadingSentence || strings.HasPrefix(message, leadingSentence+".")
}
