package claude

import (
	"net/http"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
)

// ObservedUsageWindows reads quota windows from a real Claude response. Share
// the existing header parser so fractional (0..1) and percentage (1..100)
// utilization have exactly the same interpretation as normal quota probes.
func ObservedUsageWindows(header http.Header, now time.Time) []accounts.UsageWindow {
	return usageWindowsFromFableHeaders(header, now)
}
