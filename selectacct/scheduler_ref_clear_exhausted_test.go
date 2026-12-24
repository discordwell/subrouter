package selectacct

import (
	"testing"

	"github.com/discordwell/subrouter/account"
)

// TestClearExhaustedDropsEveryPoolMarkForOneAccount covers the reason the
// method exists: a redeemed rate-limit-reset credit restores the account
// upstream, and any mark left standing would keep routing away from the
// capacity that was just paid for -- across every model pool, not only the one
// whose rejection set the first mark.
func TestClearExhaustedDropsEveryPoolMarkForOneAccount(t *testing.T) {
	ref := &SchedulerRef{}
	ref.MarkExhausted(account.ProviderCodex, "revived@example.com", "")
	ref.MarkExhausted(account.ProviderCodex, "revived@example.com", "gpt53codexspark")
	ref.MarkExhausted(account.ProviderCodex, "other@example.com", "")

	ref.ClearExhausted(account.ProviderCodex, "revived@example.com")

	for _, pool := range []string{"", "gpt53codexspark"} {
		if _, marked := ref.ExhaustedUntilFor(account.ProviderCodex, "revived@example.com", pool); marked {
			t.Errorf("mark for pool %q survived ClearExhausted", pool)
		}
	}
	if _, marked := ref.ExhaustedUntilFor(account.ProviderCodex, "other@example.com", ""); !marked {
		t.Error("ClearExhausted dropped a mark belonging to a different account")
	}
}
