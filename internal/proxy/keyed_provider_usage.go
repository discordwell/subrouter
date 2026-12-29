package proxy

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentqwen "github.com/discordwell/subrouter/internal/agents/qwen"
	"github.com/discordwell/subrouter/internal/providers"
)

func (r *AccountRef) keyedAPIUsageStatus(ctx context.Context, stored accounts.StoredCodexAccount, status AccountUsageStatus) AccountUsageStatus {
	provider := accountProviderFor(stored.ProviderOrDefault())
	account, ok := stored.Account(stored.SourcePath(r.store))
	if !ok {
		status.Error = "API-key account has no credential"
		return status
	}
	client := r.asks(provider, r.client)
	probe := ProbeProviderKeyStatus(ctx, client, provider, r.apiKeyUpstream(provider), account.Token)
	status.ProviderHealth = probe.State
	if probe.Models >= 0 {
		models := probe.Models
		status.ProviderModels = &models
	}
	status.AuthChecked = probe.State != ""
	status.AuthValid = probe.State == "auth ok"
	status.QuotaStatus = probe.QuotaStatus
	status.QuotaUsageKnown = probe.QuotaUsageKnown
	status.Windows = probe.Windows
	status.Credits = probe.Credits
	status.UsageFresh = probe.QuotaUsageKnown
	if status.UsageFresh {
		status.UsageFetchedAt = time.Now().UTC()
	}

	switch provider {
	case accounts.ProviderQwenToken:
		status.AccountIdentity = agentqwen.ConsoleAccountIn(r.qwenRoot(), stored.Email)
		hasCredential, credentialErr := agentqwen.HasConsoleCredentialIn(r.qwenRoot(), stored.Email)
		if credentialErr != nil {
			status.QuotaStatus = "error"
			status.Error = credentialErr.Error()
			return status
		}
		if !hasCredential {
			status.QuotaStatus = "login needed"
			return status
		}
		usage, usageErr := agentqwen.FetchUsageIn(ctx, client, r.qwenRoot(), stored.Email)
		subscription, subscriptionErr := agentqwen.FetchSubscriptionIn(ctx, client, r.qwenRoot(), stored.Email)
		if subscriptionErr == nil {
			status.PlanType = subscription.Plan
			if status.AccountIdentity == "" {
				status.AccountIdentity = subscription.InstanceCode
			}
			if subscription.Status != "" && subscription.Status != "valid" {
				status.QuotaStatus = subscription.Status
			} else {
				status.QuotaStatus = "live"
			}
		}
		if usageErr == nil {
			status.QuotaUsageKnown = true
			if usage.FiveHour != nil {
				status.Windows = append(status.Windows, *usage.FiveHour)
			}
			if usage.Weekly != nil {
				status.Windows = append(status.Windows, *usage.Weekly)
			}
			status.UsageFresh = true
			status.UsageFetchedAt = time.Now().UTC()
		}
		if usageErr != nil || subscriptionErr != nil {
			combinedErr := agentqwen.StatusError(stored.Email, usageErr, subscriptionErr)
			status.Error = combinedErr.Error()
			if errors.Is(combinedErr, agentqwen.ErrConsoleLoginRequired) {
				status.QuotaStatus = "login needed"
			} else if usageErr != nil && subscriptionErr != nil {
				status.QuotaStatus = "error"
			} else if subscriptionErr != nil || subscription.Status == "" || subscription.Status == "valid" {
				status.QuotaStatus = "partial"
			}
		}
	case accounts.ProviderKimi:
		if !providerUpstreamUsesDefaultAuthority(provider, r.apiKeyUpstream(provider)) {
			break
		}
		plan, windows, usageErr := r.kimiStore().FetchUsage(ctx, client, account)
		if usageErr == nil {
			status.PlanType = plan + " key"
			status.QuotaStatus = "live"
			status.QuotaUsageKnown = true
			status.Windows = windows
			status.UsageFresh = true
			status.UsageFetchedAt = time.Now().UTC()
		}
	}
	return status
}

// readAnswer is what an answer of a provider in the table says, and false for
// Claude and Codex. The body stays whole for whoever reads it next.
func readAnswer(provider accounts.Provider, response *http.Response) (providers.Reading, bool) {
	p, _, ok := providers.Find(provider)
	if !ok || response == nil {
		return providers.Reading{}, false
	}
	answer := providers.Answer{Status: response.StatusCode, Header: response.Header, Now: time.Now()}
	if answer.Status >= 400 {
		answer.Body = peekResponseBodyPrefix(response)
	}
	return p.What(answer), true
}

// rests is whether an account takes no turn for a while after such an answer. A
// burst is over in a moment, unless the provider names a time.
func rests(r providers.Reading) bool {
	return r.Says == providers.Spent || r.Says == providers.LoginEnded || r.Says == providers.Burst && !r.Until.IsZero()
}

// tooManyAtOnce is whether a provider refused a turn because its account runs too many at once, and not because a limit is spent
// or the provider itself has no room. Claude and Codex say so with a 429 that names neither.
func tooManyAtOnce(provider accounts.Provider, response *http.Response, poolModel string) bool {
	if r, inTheTable := readAnswer(provider, response); inTheTable {
		return r.Says == providers.Burst
	}
	if response.StatusCode != http.StatusTooManyRequests || claudeResponseRejectedForPool(response.Header, poolModel) {
		return false
	}
	body := peekResponseBodyPrefix(response)
	_, overloaded := codexTurnFailure(body)
	return !overloaded && !usageLimitJSON(body) && !codexAccountRefusalJSON(body)
}

func providerErrorMessage(payload map[string]any) string {
	if message := strings.TrimSpace(stringField(payload, "message")); message != "" {
		return message
	}
	switch nested := payload["error"].(type) {
	case map[string]any:
		return providerErrorMessage(nested)
	case string:
		return strings.TrimSpace(nested)
	default:
		return ""
	}
}
