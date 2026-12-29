package proxy

import (
	"bytes"
	"log/slog"
	"math"
	"strconv"
	"testing"
	"time"

	agentclaude "github.com/discordwell/subrouter/internal/agents/claude"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §64 through the real sweep, scheduler and usage-status publisher:
// an account's Fable meter is the usage answer's limits[] Fable row when the
// answer has one, whatever seven_day_oauth_apps says, and seven_day_oauth_apps
// when it has none. The claudefable verdict and §65's fable_week_spent follow
// the meter.
func TestTheFableMeterIsTheLimitsFableRowWhenTheAnswerHasOne(t *testing.T) {
	now := time.Now()
	fableRow := func(percent int) string {
		return `"limits":[{"kind":"weekly_scoped","group":"weekly","percent":` + strconv.Itoa(percent) +
			`,"resets_at":"` + now.Add(100*time.Hour).UTC().Format("2006-01-02T15:04:05.000Z") +
			`","severity":"normal","is_active":false,"scope":{"model":{"display_name":"Fable"}}}]`
	}
	usage := func(extra string) string {
		return claudeUsageJSON(now, 10, 150*time.Minute, 20, 100*time.Hour, extra)
	}
	box, _, _ := claudeUsageBox(t, map[string]string{
		"row-spent": usage(claudeFableBucket(now, 0, 100*time.Hour) + "," + fableRow(100)),
		"row-left":  usage(claudeFableBucket(now, 100, 100*time.Hour) + "," + fableRow(10)),
		"no-row":    usage(claudeFableBucket(now, 100, 100*time.Hour)),
	}, nil)
	rows := map[string]publishedRow{}
	for _, row := range readUsageRows(t, box) {
		rows[row.ID] = row
	}
	for id, want := range map[string]struct {
		fableEligible bool
		spent         float64
	}{
		"row-spent": {false, 1},
		"row-left":  {true, 0.1},
		"no-row":    {false, 1},
	} {
		row, ok := rows[id]
		if !ok {
			t.Fatalf("%s: no usage-status row in %v", id, rows)
		}
		fable, ok := row.Normalized.Pools[selectacct.ModelKey(agentclaude.FableFeature)]
		if !ok || fable.NewSession == nil {
			t.Fatalf("%s: no claudefable verdict in %+v", id, row.Normalized.Pools)
		}
		if fable.NewSession.Eligible != want.fableEligible {
			t.Errorf("%s: claudefable verdict %+v, want eligible=%v", id, *fable.NewSession, want.fableEligible)
		}
		if spent, _ := rawNormalized(t, box)[id]["fable_week_spent"].(float64); math.Abs(spent-want.spent) > 1e-9 {
			t.Errorf("%s: fable_week_spent = %v, want %v", id, spent, want.spent)
		}
	}
}

// warnings has the process log write its warnings into the buffer that it returns.
func warnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs, saved := new(bytes.Buffer), slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(saved) })
	return logs
}
