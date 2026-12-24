package accounts

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Whatever a provider parser produced, one window's unencodable ResetAt must
// not fail the encode of every row around it: writeJSON drops the error, so
// /_subrouter/usage-status answered 200 with an empty body for every account.
func TestUsageWindowWithUnencodableResetAtStillEncodes(t *testing.T) {
	rows := []UsageWindow{
		{Name: "5h", UsedPercent: 10, ResetAt: time.Unix(1790812800000, 0)},
		{Name: "7d", UsedPercent: 20, ResetAt: time.Unix(1790812800, 0)},
	}
	body, err := json.Marshal(rows)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var decoded []UsageWindow
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if !decoded[0].ResetAt.IsZero() || decoded[0].UsedPercent != 10 {
		t.Fatalf("window 0 = %+v, want its reset dropped and the rest kept", decoded[0])
	}
	if !decoded[1].ResetAt.Equal(time.Unix(1790812800, 0)) {
		t.Fatalf("window 1 reset = %v, want it kept", decoded[1].ResetAt)
	}
	if !strings.Contains(string(body), `"Name":"5h"`) {
		t.Fatalf("encoded %s; want the default field names", body)
	}
}
