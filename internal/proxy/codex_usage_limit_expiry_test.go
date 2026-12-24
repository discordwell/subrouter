package proxy

import (
	"fmt"
	"testing"
	"time"
)

// A socket sends the limit under response.error, and some name the reset by its
// date. TestCodexUsageLimit429OverHTTPHoldsTheAccountOutAfterFailover has the
// other forms.
func TestCodexUsageLimitExpiryReadsADateUnderResponseError(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	reset := now.Add(48 * time.Hour)
	body := fmt.Sprintf(`{"type":"response.failed","response":{"error":{"code":"usage_limit_reached","resets_at":%d}}}`, reset.Unix())
	if got, _, ok := codexUsageLimitHold([]byte(body), now); !ok || !got.Equal(reset) {
		t.Fatalf("the account is held until %v (%v), want %v", got, ok, reset)
	}
}
