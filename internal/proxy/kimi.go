package proxy

import (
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
