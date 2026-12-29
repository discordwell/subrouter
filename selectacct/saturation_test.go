package selectacct

import (
	"math"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

func TestSchedulerForSparkModelUsesSparkWindows(t *testing.T) {
	// spark-healthy has a cooked account-wide quota but an open Spark pool;
	// spark-cooked is the reverse. A Spark request must pick spark-healthy.
	scheduler := NewScheduler([]Score{
		ScoreFromLimitWindowsAt("spark-healthy", 0, []LimitWindow{
			{Name: "primary", UsedPercent: 100, LimitWindowSeconds: 5 * 60 * 60},
			{Name: "secondary", UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60},
			{Name: "GPT-5.3-Codex-Spark/primary", Feature: "GPT-5.3-Codex-Spark", UsedPercent: 1, LimitWindowSeconds: 5 * 60 * 60},
			{Name: "GPT-5.3-Codex-Spark/secondary", Feature: "GPT-5.3-Codex-Spark", UsedPercent: 2, LimitWindowSeconds: 7 * 24 * 60 * 60},
		}, time.Now()),
		ScoreFromLimitWindowsAt("spark-cooked", 0, []LimitWindow{
			{Name: "primary", UsedPercent: 0, LimitWindowSeconds: 5 * 60 * 60},
			{Name: "secondary", UsedPercent: 0, LimitWindowSeconds: 7 * 24 * 60 * 60},
			{Name: "GPT-5.3-Codex-Spark/primary", Feature: "GPT-5.3-Codex-Spark", UsedPercent: 100, LimitWindowSeconds: 5 * 60 * 60},
			{Name: "GPT-5.3-Codex-Spark/secondary", Feature: "GPT-5.3-Codex-Spark", UsedPercent: 100, LimitWindowSeconds: 7 * 24 * 60 * 60},
		}, time.Now()),
	}).ForModel("gpt-5.3-codex-spark")

	got, err := scheduler.Pick([]account.Account{
		{ID: "spark-cooked", AuthMode: account.AuthModeOAuth},
		{ID: "spark-healthy", AuthMode: account.AuthModeOAuth},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "spark-healthy" {
		t.Fatalf("got %q, want spark-healthy", got.ID)
	}
	if !scheduler.UsableForNewSession("", "spark-healthy") {
		t.Fatal("spark-healthy should be usable for a Spark request")
	}
	if !scheduler.Exhausted("", "spark-cooked") {
		t.Fatal("spark-cooked should be exhausted for a Spark request")
	}
}

func TestRegularModelDoesNotMatchSparkPool(t *testing.T) {
	// "gpt-5.3-codex" normalizes to "gpt53codex", a prefix of the Spark feature
	// key "gpt53codexspark". Matching is strict equality, so a regular request
	// must use base quota, never the (here cooked) Spark pool. Any loosening to
	// substring matching would regress this.
	scheduler := NewScheduler([]Score{
		ScoreFromLimitWindowsAt("acct", 0, []LimitWindow{
			{Name: "primary", UsedPercent: 10, LimitWindowSeconds: 5 * 60 * 60},
			{Name: "secondary", UsedPercent: 20, LimitWindowSeconds: 7 * 24 * 60 * 60},
			{Name: "GPT-5.3-Codex-Spark/primary", Feature: "GPT-5.3-Codex-Spark", UsedPercent: 100, LimitWindowSeconds: 5 * 60 * 60},
		}, time.Now()),
	}).ForModel("gpt-5.3-codex")

	if scheduler.Exhausted("", "acct") {
		t.Fatal("regular model must use base quota, not the cooked Spark pool")
	}
	if math.Abs(scheduler.score("", "acct").Headroom-0.80) > 0.0001 {
		t.Fatalf("regular headroom = %.2f, want 0.80 (base)", scheduler.score("", "acct").Headroom)
	}
}

func TestForModelWithoutAnyPoolsFallsBackToBase(t *testing.T) {
	// If no account advertises a matching pool (e.g. the upstream renamed the
	// feature), a model request falls back to base quota rather than zeroing
	// every account. This documents the version-skew fallback behavior.
	scheduler := NewScheduler([]Score{
		ScoreFromLimitWindowsAt("a", 0, []LimitWindow{{Name: "5h", UsedPercent: 30}}, time.Now()),
	}).ForModel("gpt-5.3-codex-spark")

	if math.Abs(scheduler.score("", "a").Headroom-0.70) > 0.0001 {
		t.Fatalf("headroom = %.2f, want 0.70 (base, no matching pool)", scheduler.score("", "a").Headroom)
	}
}
