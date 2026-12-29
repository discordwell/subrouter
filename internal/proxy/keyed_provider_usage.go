package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	agentqwen "github.com/discordwell/subrouter/internal/agents/qwen"
)

func apiKeyPlanType(provider accounts.Provider) string {
	if entry, ok := keyedProviderForName(string(provider)); ok {
		return entry.PlanLabel
	}
	return "api key"
}

func (r *AccountRef) keyedAPIUsageStatus(ctx context.Context, stored accounts.StoredCodexAccount, status AccountUsageStatus) AccountUsageStatus {
	provider := accountProviderFor(stored.ProviderOrDefault())
	account, ok := stored.Account(stored.SourcePath(r.store))
	if !ok {
		status.Error = "API-key account has no credential"
		return status
	}
	probe := ProbeProviderKeyStatus(ctx, r.client, provider, r.apiKeyUpstream(provider), account.Token)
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
		usage, usageErr := agentqwen.FetchUsageIn(ctx, r.client, r.qwenRoot(), stored.Email)
		subscription, subscriptionErr := agentqwen.FetchSubscriptionIn(ctx, r.client, r.qwenRoot(), stored.Email)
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
		plan, windows, usageErr := r.kimiStore().FetchUsage(ctx, r.client, account)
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

func (s Server) withKeyedProviderHealth(ctx context.Context, statuses []AccountUsageStatus) []AccountUsageStatus {
	out := append([]AccountUsageStatus(nil), statuses...)
	byID := make(map[string]accounts.Account)
	for _, account := range s.accountListContext(ctx) {
		byID[account.ID] = account
	}
	client := &http.Client{Timeout: 6 * time.Second}
	if s.AccountRef != nil && s.AccountRef.client != nil {
		client = s.AccountRef.client
	} else if s.Transport != nil {
		client.Transport = s.Transport
	}

	var wg sync.WaitGroup
	for i := range out {
		i := i
		status := out[i]
		if status.AuthMode != accounts.AuthModeAPIKey {
			continue
		}
		requestedEntry, ok := keyedProviderForName(string(status.Provider))
		if !ok {
			continue
		}
		owner := accountProviderFor(requestedEntry.Provider)
		healthEntry, ok := keyedProviderFor(owner)
		if !ok {
			continue
		}
		out[i].Provider = owner
		if strings.TrimSpace(out[i].PlanType) == "" {
			out[i].PlanType = healthEntry.PlanLabel
		}
		out[i].ProviderHealth = "not checked"
		out[i].ProviderEndpoints = ProviderEndpoints(requestedEntry.Provider)
		account, ok := byID[status.ID]
		if !ok || strings.TrimSpace(account.Token) == "" || healthEntry.Upstream == nil {
			continue
		}
		upstream := healthEntry.Upstream(s, account.AuthMode)
		if upstream == nil || ProviderHealthURL(healthEntry.Provider, upstream.String()) == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
			defer cancel()
			state, models := ProbeProviderKey(probeCtx, client, healthEntry.Provider, upstream.String(), account.Token)
			if state == "" {
				return
			}
			out[i].ProviderHealth = state
			out[i].ProviderModels = &models
		}()
	}
	wg.Wait()
	return out
}

// keyOutOfMoney is whether the vendor says with an error that a key has no money
// or no plan left. The vendors share no status for it: OpenRouter, Together and
// DeepSeek say 402, OpenRouter 403 where the key has a limit of its own,
// Fireworks 412 for an account that it suspended, OpenCode Zen 401, and Z.AI and
// Qwen 429. All but 402 have other meanings too, so there the words count.
func keyOutOfMoney(status int, body []byte) bool {
	switch status {
	case http.StatusPaymentRequired:
		return true
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusPreconditionFailed, http.StatusTooManyRequests:
	default:
		return false
	}
	var event map[string]any
	if json.Unmarshal(body, &event) != nil {
		return false
	}
	words := strings.ToLower(providerErrorMessage(event))
	return slices.ContainsFunc([]string{"credits", "credit balance", "credit limit", "insufficient balance", "quota exceeded", "usage limit", "spending limit", "budget limit",
		"key limit", "monthly limit", "suspended", "package has expired"}, func(said string) bool { return strings.Contains(words, said) })
}

// responseKeyedCredentialFailure identifies an upstream rejection of the exact
// API credential used for this attempt. A 401 is authoritative by status.
// Some OpenAI-compatible gateways instead return a structured auth error with
// 400 or 403, so inspect only those statuses and preserve the body for either a
// retry decision or the final client response. Quota/payment/model errors do
// not match credentialUnauthorizedJSON and remain in their own classifiers.
func responseKeyedCredentialFailure(response *http.Response) bool {
	if response == nil {
		return false
	}
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return true
	case http.StatusBadRequest, http.StatusForbidden:
		return credentialUnauthorizedJSON(peekResponseBodyPrefix(response))
	}
	return false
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
