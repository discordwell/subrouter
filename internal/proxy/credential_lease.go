package proxy

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/broker"
)

func credentialLeaseOutcome(
	provider accounts.Provider,
	statusCode int,
	header http.Header,
) broker.LeaseOutcome {
	if statusCode == http.StatusUnauthorized {
		return broker.LeaseUnauthorized
	}
	if provider == accounts.ProviderClaude {
		if claudeUnifiedStatus(header) == "rejected" ||
			statusCode == http.StatusTooManyRequests {
			return broker.LeaseRateLimited
		}
		if statusCode >= 200 && statusCode < 400 {
			return broker.LeaseSuccess
		}
		return broker.LeaseProviderError
	}
	switch {
	case statusCode >= 200 && statusCode < 400:
		return broker.LeaseSuccess
	case statusCode == http.StatusTooManyRequests:
		return broker.LeaseRateLimited
	default:
		return broker.LeaseProviderError
	}
}

func credentialLeaseReport(
	provider accounts.Provider,
	authMode accounts.AuthMode,
	statusCode int,
	header http.Header,
) broker.LeaseReport {
	report := broker.LeaseReport{
		Outcome:    credentialLeaseOutcome(provider, statusCode, header),
		StatusCode: statusCode,
	}
	if report.Outcome == broker.LeaseRateLimited {
		report.CooldownScope = broker.LeaseCooldownAccount
		if provider == accounts.ProviderClaude {
			if claudeRejectionIsModelPoolScoped(header) ||
				(statusCode == http.StatusTooManyRequests &&
					claudeUnifiedStatus(header) != "rejected") {
				report.CooldownScope = broker.LeaseCooldownQuota
			}
			report.RetryAt = claudeExhaustionExpiry(header, time.Now())
		} else {
			report.RetryAt = retryAfterExpiry(header, time.Now())
		}
		return report
	}
	if statusCode != http.StatusForbidden ||
		cloudflareChallengeResponse(header) {
		return report
	}
	report.Outcome = broker.LeaseForbidden
	report.CooldownScope = broker.LeaseCooldownQuota
	if provider == accounts.ProviderClaude &&
		authMode == accounts.AuthModeOAuth {
		// Anthropic uses a bare 403 when OAuth is disabled for the account's
		// organization. Keep every model off that credential without refreshing
		// its still-valid chain. Rejected quota headers took precedence above.
		report.CooldownScope = broker.LeaseCooldownAccount
	}
	return report
}

func cloudflareChallengeResponse(header http.Header) bool {
	return strings.EqualFold(
		strings.TrimSpace(header.Get("Cf-Mitigated")),
		"challenge",
	)
}

func (s Server) reportCredentialLease(
	leaseID string,
	provider accounts.Provider,
	authMode accounts.AuthMode,
	statusCode int,
	header http.Header,
) {
	if s.CredentialBroker == nil || leaseID == "" {
		return
	}
	report := credentialLeaseReport(provider, authMode, statusCode, header)
	if report.Outcome == broker.LeaseUnauthorized ||
		report.Outcome == broker.LeaseForbidden ||
		report.Outcome == broker.LeaseRateLimited {
		if invalidator, ok := s.CredentialBroker.(interface {
			InvalidateLease(string)
		}); ok {
			invalidator.InvalidateLease(leaseID)
		}
		// The next local request must not race ahead of central refresh or quota
		// rotation and receive the same failed credential again.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.CredentialBroker.Report(ctx, leaseID, report); err != nil && s.Logger != nil {
			s.Logger.Warn("credential lease report failed", "lease", leaseID, "status", statusCode, "error", err)
		}
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.CredentialBroker.Report(ctx, leaseID, report); err != nil && s.Logger != nil {
			s.Logger.Warn("credential lease report failed", "lease", leaseID, "status", statusCode, "error", err)
		}
	}()
}
