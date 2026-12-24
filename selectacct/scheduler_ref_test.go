package selectacct

import (
	"errors"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

// finishBegunRefresh completes the refresh a test began with
// BeginRefreshIfStale, at the account generation that refresh began with.
func finishBegunRefresh(t *testing.T, ref *SchedulerRef, scheduler Scheduler, update bool) bool {
	t.Helper()
	ref.mu.RLock()
	generation := ref.refreshGeneration
	ref.mu.RUnlock()
	return ref.FinishRefreshForAccountGeneration(scheduler, update, generation)
}

// publishRefresh runs one complete begin/finish refresh cycle at the current
// account generation, the way the proxy's usage refresh publishes scores.
func publishRefresh(t *testing.T, ref *SchedulerRef, scheduler Scheduler, update bool) {
	t.Helper()
	ref.mu.RLock()
	generation := ref.accountGeneration
	ref.mu.RUnlock()
	ref.SetUpdatedAt(time.Time{})
	if !ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, generation) {
		t.Fatal("refresh did not begin")
	}
	if !ref.FinishRefreshForAccountGeneration(scheduler, update, generation) {
		t.Fatal("refresh was not published")
	}
}

func TestSchedulerRefAllowsOnlyOneStaleRefresh(t *testing.T) {
	ref := NewSchedulerRef(NewScheduler(nil))
	ref.SetUpdatedAt(time.Now().Add(-time.Hour))

	if !ref.BeginRefreshIfStale(time.Minute) {
		t.Fatal("first stale refresh should begin")
	}
	if ref.BeginRefreshIfStale(time.Minute) {
		t.Fatal("second stale refresh should be suppressed while refresh is running")
	}

	finishBegunRefresh(t, ref, NewScheduler([]Score{{AccountID: "fresh", Headroom: 1, ShortHeadroom: 1}}), true)
	if ref.BeginRefreshIfStale(time.Minute) {
		t.Fatal("freshly completed refresh should not immediately restart")
	}
}

func TestSchedulerRefExplicitGuardIgnoresMissingPoolScoreButHonorsMarks(t *testing.T) {
	now := time.Now()
	provider := account.ProviderClaude
	ref := NewSchedulerRef(NewScheduler([]Score{
		{
			AccountID: "oauth", Provider: provider, Headroom: 1, ShortHeadroom: 1,
			ModelScores: map[string]Score{
				"claude-opus-4": {AccountID: "oauth", Provider: provider, Headroom: 1, ShortHeadroom: 1},
			},
		},
		{AccountID: "api-key", Provider: provider, Headroom: 1, ShortHeadroom: 1},
	}))
	called := false
	if _, published := ref.RunIfAccountNotExplicitlyBlocked(
		provider, "api-key", "claude-opus-4", now, func() { called = true },
	); !published || !called {
		t.Fatal("missing subscription pool score blocked API-key publication")
	}
	want := now.Add(time.Hour)
	ref.MarkAccountUnavailableUntil(provider, "api-key", want)
	called = false
	until, published := ref.RunIfAccountNotExplicitlyBlocked(
		provider, "api-key", "claude-opus-4", now, func() { called = true },
	)
	if published || called || !until.Equal(want) {
		t.Fatalf("explicit mark: published=%v called=%v until=%v want=%v", published, called, until, want)
	}
}

// The fork keeps the tokenless FinishRefresh upstream #379 dropped (PATCHES
// 29.3b). Upstream's rewrite moved the tests above onto the generation-aware
// finish, which turns an old generation away by itself; these tokenless twins
// are the fork's originals, so the guards only the tokenless path has --
// legacyFinishInvalidated, set when an account generation advances under a
// refresh, and refreshInvalidated after a newer Set -- keep a red test.

func TestSchedulerRefInterleavedRefreshesAcrossGenerationBumpPublishNewest(t *testing.T) {
	ref := NewSchedulerRef(NewScheduler(nil))
	ref.SetUpdatedAt(time.Time{})
	if !ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 0) {
		t.Fatal("refresh A did not begin")
	}
	ref.AdvanceAccountGeneration(1)
	if !ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 1) {
		t.Fatal("refresh B did not begin after the generation bump")
	}
	fresh := NewScheduler([]Score{{
		AccountID: "acct", Provider: account.ProviderCodex, Headroom: 0.8, ShortHeadroom: 0.8,
	}})
	stale := NewScheduler([]Score{{
		AccountID: "acct", Provider: account.ProviderCodex, Headroom: 0.1, ShortHeadroom: 0.1,
	}})
	if !ref.FinishRefreshForAccountGeneration(fresh, true, 1) {
		t.Fatal("current-generation refresh B was rejected")
	}
	if ref.FinishRefreshForAccountGeneration(stale, true, 0) {
		t.Fatal("old-generation refresh A was published")
	}
	if got := ref.Get().ScoreFor(account.ProviderCodex, "acct").Headroom; got != 0.8 {
		t.Fatalf("stale refresh from the old generation won: headroom = %v, want 0.8", got)
	}
}

func TestSchedulerRefCodexOverlayDoesNotClobberConcurrentProviderRefresh(t *testing.T) {
	newRef := func() *SchedulerRef {
		ref := NewSchedulerRef(NewScheduler([]Score{
			{AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.2, ShortHeadroom: 0.2},
			{AccountID: "claude", Provider: account.ProviderClaude, Headroom: 0.3, ShortHeadroom: 0.3},
		}))
		ref.AdvanceAccountGeneration(1)
		return ref
	}

	t.Run("stale account generation is rejected", func(t *testing.T) {
		ref := newRef()
		ref.AdvanceAccountGeneration(2)
		if !ref.SetForAccountGeneration(NewScheduler([]Score{
			{AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.4, ShortHeadroom: 0.4},
			{AccountID: "claude", Provider: account.ProviderClaude, Headroom: 0.8, ShortHeadroom: 0.8},
		}), 2) {
			t.Fatal("full-provider refresh was rejected")
		}
		if _, ok := ref.MergeScoresForAccountGeneration([]Score{{
			AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.9, ShortHeadroom: 0.9,
		}}, 1); ok {
			t.Fatal("stale account generation was published")
		}
		if got := ref.Get().ScoreFor(account.ProviderClaude, "claude").Headroom; got != 0.8 {
			t.Fatalf("Claude headroom = %v, want concurrent refresh value 0.8", got)
		}
	})

	t.Run("same account generation preserves concurrent provider refresh", func(t *testing.T) {
		ref := newRef()
		seedRevision := ref.ScoreRevision()
		staleAutoSwitchSeed := ref.Get()
		if got := staleAutoSwitchSeed.ScoreFor(account.ProviderClaude, "claude").Headroom; got != 0.3 {
			t.Fatalf("stale auto-switch seed = %v, want 0.3", got)
		}
		if !ref.SetForAccountGeneration(NewScheduler([]Score{
			{AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.4, ShortHeadroom: 0.4},
			{AccountID: "claude", Provider: account.ProviderClaude, Headroom: 0.8, ShortHeadroom: 0.8},
		}), 1) {
			t.Fatal("full-provider refresh was rejected")
		}
		if _, ok := ref.MergeScoresForAccountGenerationAtScoreRevision([]Score{{
			AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.9, ShortHeadroom: 0.9,
		}}, 1, seedRevision); ok {
			t.Fatal("older Codex measurement overwrote a concurrent full refresh")
		}
		if got := ref.Get().ScoreFor(account.ProviderClaude, "claude").Headroom; got != 0.8 {
			t.Fatalf("Claude headroom = %v, want concurrent refresh value 0.8", got)
		}
		if got := ref.Get().ScoreFor(account.ProviderCodex, "codex").Headroom; got != 0.4 {
			t.Fatalf("Codex headroom = %v, want concurrent refresh value 0.4", got)
		}
	})

	t.Run("older direct full refresh is rejected", func(t *testing.T) {
		ref := newRef()
		seedRevision := ref.ScoreRevision()
		if _, ok := ref.MergeScoresForAccountGeneration([]Score{{
			AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.9, ShortHeadroom: 0.9,
		}}, 1); !ok {
			t.Fatal("Codex publication was rejected")
		}
		if ref.SetForAccountGenerationAtScoreRevision(NewScheduler([]Score{
			{AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.4, ShortHeadroom: 0.4},
			{AccountID: "claude", Provider: account.ProviderClaude, Headroom: 0.8, ShortHeadroom: 0.8},
		}), 1, seedRevision) {
			t.Fatal("older direct full refresh overwrote a newer score merge")
		}
		if got := ref.Get().ScoreFor(account.ProviderCodex, "codex").Headroom; got != 0.9 {
			t.Fatalf("Codex headroom = %v, want newer merged value 0.9", got)
		}
	})

	t.Run("newer score merge invalidates older full refresh", func(t *testing.T) {
		ref := newRef()
		ref.SetUpdatedAt(time.Time{})
		if !ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 1) {
			t.Fatal("full-provider refresh did not begin")
		}
		if _, ok := ref.MergeScoresForAccountGeneration([]Score{{
			AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.9, ShortHeadroom: 0.9,
		}}, 1); !ok {
			t.Fatal("Codex publication was rejected")
		}
		if ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 1) {
			t.Fatal("replacement refresh started before the invalidated attempt was consumed")
		}
		if ref.FinishRefreshForAccountGeneration(NewScheduler([]Score{
			{AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.4, ShortHeadroom: 0.4},
			{AccountID: "claude", Provider: account.ProviderClaude, Headroom: 0.8, ShortHeadroom: 0.8},
		}), true, 1) {
			t.Fatal("older full-provider refresh overwrote a newer score merge")
		}
		if got := ref.Get().ScoreFor(account.ProviderCodex, "codex").Headroom; got != 0.9 {
			t.Fatalf("Codex headroom = %v, want newer merged value 0.9", got)
		}
		if !ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 1) {
			t.Fatal("replacement full-provider refresh was not immediately eligible")
		}
		if !ref.FinishRefreshForAccountGeneration(NewScheduler([]Score{
			{AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.85, ShortHeadroom: 0.85},
			{AccountID: "claude", Provider: account.ProviderClaude, Headroom: 0.8, ShortHeadroom: 0.8},
		}), true, 1) {
			t.Fatal("replacement full-provider refresh was rejected")
		}
		if got := ref.Get().ScoreFor(account.ProviderClaude, "claude").Headroom; got != 0.8 {
			t.Fatalf("Claude headroom = %v, want replacement refresh value 0.8", got)
		}
	})

	t.Run("newer direct publication invalidates older full refresh", func(t *testing.T) {
		ref := newRef()
		ref.SetUpdatedAt(time.Time{})
		if !ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 1) {
			t.Fatal("full-provider refresh did not begin")
		}
		revision := ref.ScoreRevision()
		if !ref.SetForAccountGenerationAtScoreRevision(NewScheduler([]Score{
			{AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.9, ShortHeadroom: 0.9},
			{AccountID: "claude", Provider: account.ProviderClaude, Headroom: 0.7, ShortHeadroom: 0.7},
		}), 1, revision) {
			t.Fatal("newer direct publication was rejected")
		}
		if ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 1) {
			t.Fatal("replacement refresh started before the invalidated attempt was consumed")
		}
		if ref.FinishRefreshForAccountGeneration(NewScheduler([]Score{{
			AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.4, ShortHeadroom: 0.4,
		}}), true, 1) {
			t.Fatal("older full-provider refresh overwrote the direct publication")
		}
		if got := ref.Get().ScoreFor(account.ProviderCodex, "codex").Headroom; got != 0.9 {
			t.Fatalf("Codex headroom = %v, want newer direct value 0.9", got)
		}
	})
}

func TestSchedulerRefScoreMergePreservesLiveDebitsExhaustionAndStaleness(t *testing.T) {
	ref := NewSchedulerRef(NewScheduler([]Score{
		{AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.5, ShortHeadroom: 0.5},
		{AccountID: "claude", Provider: account.ProviderClaude, Headroom: 0.8, ShortHeadroom: 0.8},
		{AccountID: "claude-recovery", Provider: account.ProviderClaude, Headroom: 0, ShortHeadroom: 0},
	}))
	ref.AdvanceAccountGeneration(1)
	ref.NoteRouted(account.ProviderCodex, "codex")
	expires := time.Now().Add(time.Hour)
	ref.MarkExhaustedUntil(account.ProviderClaude, "claude", "", expires)
	ref.MarkExhaustedUntil(account.ProviderClaude, "claude-recovery", "", time.Now().Add(-time.Second))
	_ = ref.Get()
	recoveryKey := poolScopedExhaustionKey(account.ProviderClaude, "claude-recovery", "")
	if _, ready := ref.recoveryProbeReady[recoveryKey]; !ready {
		t.Fatal("test setup did not create Claude recovery probe")
	}
	oldUpdatedAt := time.Now().Add(-time.Hour)
	ref.SetUpdatedAt(oldUpdatedAt)

	merged, ok := ref.MergeScoresForAccountGeneration([]Score{{
		AccountID: "codex", Provider: account.ProviderCodex, Headroom: 0.9, ShortHeadroom: 0.9,
	}}, 1)
	if !ok {
		t.Fatal("score merge was rejected")
	}
	if got := merged.score(account.ProviderCodex, "codex").Headroom; got != 0.9-LiveDebitPerRequest {
		t.Fatalf("live-debited Codex headroom = %v, want %v", got, 0.9-LiveDebitPerRequest)
	}
	if got := ref.LiveDebits()[ScoreKey(account.ProviderCodex, "codex")]; got != 1 {
		t.Fatalf("live debit count = %d, want 1", got)
	}
	if !ref.Get().Exhausted(account.ProviderClaude, "claude") {
		t.Fatal("score merge cleared another provider's exhaustion overlay")
	}
	if got, ok := ref.ExhaustedUntilFor(account.ProviderClaude, "claude", ""); !ok || !got.Equal(expires) {
		t.Fatalf("exhaustion expiry = %v, %v; want %v, true", got, ok, expires)
	}
	if _, ready := ref.recoveryProbeReady[recoveryKey]; !ready {
		t.Fatal("score merge cleared another provider's recovery probe")
	}
	if !ref.Stale(time.Minute) {
		t.Fatal("partial score merge made the full-provider snapshot look fresh")
	}
	ref.mu.RLock()
	gotUpdatedAt := ref.updatedAt
	ref.mu.RUnlock()
	if !gotUpdatedAt.Equal(oldUpdatedAt) {
		t.Fatalf("updatedAt = %v, want retained age %v", gotUpdatedAt, oldUpdatedAt)
	}
}

func TestSyncAccountCredentialsDropsExclusionAfterTokenRotation(t *testing.T) {
	old := account.Account{
		ID: "rotated@example.com", Provider: account.ProviderCodex, Token: "same-access-token",
		CredentialVersion: "old-refresh-chain",
	}
	ref := NewSchedulerRef(NewScheduler([]Score{{
		AccountID: old.ID, Provider: old.Provider, Headroom: 1, ShortHeadroom: 1,
	}}))
	ref.AdvanceAccountGenerationWithAccounts(1, 1, []account.Account{old})
	if !ref.MarkCredentialExhaustedUntil(old.Provider, old.ID, old.CredentialIdentity(), time.Now().Add(time.Hour), 1) {
		t.Fatal("old credential failure was rejected")
	}
	replacement := old
	replacement.CredentialVersion = "new-refresh-chain"
	if !ref.SyncAccountCredentials(1, 2, []account.Account{replacement}) {
		t.Fatal("same-generation token rotation was not published")
	}
	// A reload publisher that captured the old snapshot before the rotation
	// must not roll the fingerprint backward at the same generation.
	ref.AdvanceAccountGenerationWithAccounts(1, 1, []account.Account{old})
	if ref.SyncAccountCredentials(1, 1, []account.Account{old}) {
		t.Fatal("stale same-generation credential snapshot was accepted")
	}
	if ref.Get().Exhausted(replacement.Provider, replacement.ID) {
		t.Fatal("rotated token inherited the old token's exclusion")
	}
	if ref.MarkCredentialExhaustedUntil(
		old.Provider, old.ID, old.CredentialIdentity(), time.Now().Add(time.Hour), 1,
	) {
		t.Fatal("late old-token failure was accepted after same-generation rotation")
	}
	if ref.Get().Exhausted(replacement.Provider, replacement.ID) {
		t.Fatal("late old-token failure poisoned the rotated credential")
	}
	ref.MarkExhaustedUntil(replacement.Provider, replacement.ID, "", time.Now().Add(time.Hour))
	rotatedAgain := replacement
	rotatedAgain.CredentialVersion = "third-refresh-chain"
	if !ref.SyncAccountCredentials(1, 3, []account.Account{rotatedAgain}) {
		t.Fatal("second token rotation was not published")
	}
	if !ref.Get().Exhausted(rotatedAgain.Provider, rotatedAgain.ID) {
		t.Fatal("token rotation cleared an account-scoped exclusion")
	}
}

func TestTokenRotationRestoresBaseScoreAfterCredentialOverlayWasCarriedForward(t *testing.T) {
	old := account.Account{ID: "recovered@example.com", Provider: account.ProviderCodex, Token: "old-token"}
	ref := NewSchedulerRef(NewScheduler([]Score{{
		AccountID: old.ID, Provider: old.Provider, Headroom: 0.8, ShortHeadroom: 0.8,
	}}))
	ref.AdvanceAccountGenerationWithAccounts(1, 1, []account.Account{old})
	if !ref.MarkCredentialExhaustedUntil(old.Provider, old.ID, old.CredentialIdentity(), time.Now().Add(time.Hour), 1) {
		t.Fatal("credential failure was rejected")
	}
	// A failed usage refresh can carry Get's overlaid zero forward. Publishing
	// that seed must not bake the credential overlay into the base scheduler.
	publishRefresh(t, ref, ref.Get(), true)
	replacement := old
	replacement.Token = "new-token"
	if !ref.SyncAccountCredentials(1, 2, []account.Account{replacement}) {
		t.Fatal("token rotation was not published")
	}
	if got := ref.Get().ScoreFor(replacement.Provider, replacement.ID).Headroom; got != 0.8 {
		t.Fatalf("token rotation left carried credential zero in base score: got %v want 0.8", got)
	}
}

func TestMarkExhaustedUntilAccountWideStillExhaustsEveryPool(t *testing.T) {
	const fable = "claudefable"
	ref := NewSchedulerRef(NewScheduler([]Score{{
		AccountID:     "a@example.com",
		Provider:      account.ProviderClaude,
		Headroom:      1,
		ShortHeadroom: 1,
		ModelScores: map[string]Score{
			fable: {AccountID: "a@example.com", Provider: account.ProviderClaude, Headroom: 1, ShortHeadroom: 1},
		},
	}}))
	ref.MarkExhaustedUntil(account.ProviderClaude, "a@example.com", "", time.Now().Add(time.Hour))

	s := ref.Get()
	if !s.Exhausted(account.ProviderClaude, "a@example.com") {
		t.Fatal("account-wide mark should exhaust the base score")
	}
	if !s.ForModel(fable).Exhausted(account.ProviderClaude, "a@example.com") {
		t.Fatal("account-wide mark should exhaust model pools")
	}
}

// TestFreshZeroReanchorsExpiry: a successful usage fetch that re-confirms
// exhaustion must re-anchor the mark's expiry to that newest evidence, so an
// older request-time expiry cannot lapse a freshly-observed zero back to
// optimistic. Expiries only extend, never shorten.
func TestFreshZeroReanchorsExpiry(t *testing.T) {
	ref := NewSchedulerRef(NewScheduler(nil))
	// Old request-time mark about to lapse.
	ref.MarkExhaustedUntil(account.ProviderClaude, "confirmed@example.com", "", time.Now().Add(time.Millisecond))
	// Fresh refresh re-confirms exhaustion with a 2h window reset.
	publishRefresh(t, ref, NewScheduler([]Score{
		{AccountID: "confirmed@example.com", Provider: account.ProviderClaude, Headroom: 0, ShortHeadroom: 0, ShortResetAfterSeconds: 7200, Fresh: true},
	}), true)
	until, ok := ref.ExhaustedUntilFor(account.ProviderClaude, "confirmed@example.com", "")
	if !ok || time.Until(until) < 90*time.Minute {
		t.Fatalf("fresh zero should re-anchor expiry to its reset (~2h), got %v (in %v)", until, time.Until(until))
	}
	if ref.Get().Exhausted(account.ProviderClaude, "confirmed@example.com") != true {
		t.Fatal("freshly-confirmed exhausted account must stay exhausted")
	}

	// A fresh zero must never SHORTEN a longer authoritative expiry.
	ref2 := NewSchedulerRef(NewScheduler(nil))
	long := time.Now().Add(72 * time.Hour)
	ref2.MarkExhaustedUntil(account.ProviderClaude, "weekly@example.com", "", long)
	publishRefresh(t, ref2, NewScheduler([]Score{
		{AccountID: "weekly@example.com", Provider: account.ProviderClaude, Headroom: 0, ShortHeadroom: 0, ShortResetAfterSeconds: 3600, Fresh: true},
	}), true)
	got, _ := ref2.ExhaustedUntilFor(account.ProviderClaude, "weekly@example.com", "")
	if !got.Equal(long) {
		t.Fatalf("fresh zero shortened authoritative expiry: got %v want %v", got, long)
	}
}

func TestPoolScopedRecoveredRefreshDropsExpiry(t *testing.T) {
	const fable = "claudefable"
	ref := NewSchedulerRef(NewScheduler(nil))
	ref.MarkExhaustedUntil(account.ProviderClaude, "recovered@example.com", fable, time.Now().Add(time.Hour))
	publishRefresh(t, ref, NewScheduler([]Score{{
		AccountID:     "recovered@example.com",
		Provider:      account.ProviderClaude,
		Headroom:      1,
		ShortHeadroom: 1,
		ModelScores: map[string]Score{
			fable: {AccountID: "recovered@example.com", Provider: account.ProviderClaude, Headroom: 0.8, ShortHeadroom: 0.8, Fresh: true},
		},
	}}), true)

	if _, ok := ref.ExhaustedUntilFor(account.ProviderClaude, "recovered@example.com", fable); ok {
		t.Fatal("fresh recovered pool score should drop the pool mark")
	}
	if ref.Get().ForModel(fable).Exhausted(account.ProviderClaude, "recovered@example.com") {
		t.Fatal("fresh recovered pool score should be routable")
	}
}

// A republication of the cached usage sweep (every usage-status and pool-board
// read) is not the scheduled refresh, and must not act like one in either
// direction: it may not make the snapshot look fresh -- that postponed the one
// event that clears the live debits for as long as a peer kept reading -- and
// it may not cancel a refresh already in flight, which discarded that event
// whenever a read landed inside the sweep. Set keeps both behaviors (see
// "newer direct publication invalidates older full refresh"); this is the
// publication the usage-status path uses instead. PATCHES.md §26.
func TestSchedulerRefRepublicationNeitherPostponesNorCancelsTheRefresh(t *testing.T) {
	scores := func(headroom float64) Scheduler {
		return NewScheduler([]Score{{AccountID: "claude", Provider: account.ProviderClaude, Headroom: headroom, ShortHeadroom: headroom}})
	}
	debits := func(ref *SchedulerRef) int {
		return ref.LiveDebits()[ScoreKey(account.ProviderClaude, "claude")]
	}
	ref := NewSchedulerRef(scores(0.9))
	ref.AdvanceAccountGeneration(1)
	stale := time.Now().Add(-time.Hour)
	ref.SetUpdatedAt(stale)
	ref.NoteRouted(account.ProviderClaude, "claude")

	if !ref.PublishWithoutRefreshForAccountGenerationAtScoreRevision(scores(0.8), 1, ref.ScoreRevision()) {
		t.Fatal("republication at the current generation and score revision was rejected")
	}
	if got := ref.Get().ScoreFor(account.ProviderClaude, "claude").Headroom; got != 0.8 {
		t.Fatalf("republished headroom = %v, want 0.8", got)
	}
	if !ref.Stale(time.Minute) {
		t.Fatal("a republication made the snapshot look fresh, postponing the refresh that clears the debits")
	}
	if got := debits(ref); got != 1 {
		t.Fatalf("live debits = %d after a republication, want 1: it republishes the same measurement, so it must not erase them", got)
	}

	if !ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 1) {
		t.Fatal("the scheduled refresh did not begin after a republication")
	}
	ref.NoteRouted(account.ProviderClaude, "claude")
	if !ref.PublishWithoutRefreshForAccountGenerationAtScoreRevision(scores(0.7), 1, ref.ScoreRevision()) {
		t.Fatal("republication during a refresh was rejected")
	}
	if !ref.FinishRefreshForAccountGeneration(scores(0.85), true, 1) {
		t.Fatal("a republication landing mid-sweep cancelled the scheduled refresh")
	}
	if got := debits(ref); got != 0 {
		t.Fatalf("live debits = %d after the scheduled refresh landed, want 0", got)
	}
	if got := ref.Get().ScoreFor(account.ProviderClaude, "claude").Headroom; got != 0.85 {
		t.Fatalf("headroom = %v after the refresh, want its 0.85", got)
	}
	if ref.Stale(time.Minute) {
		t.Fatal("the scheduled refresh did not restart the refresh clock")
	}

	// The guards are Set's: a publication computed before a newer score or
	// account generation landed is still refused.
	old := ref.ScoreRevision()
	if _, ok := ref.MergeScoresForAccountGeneration([]Score{{AccountID: "claude", Provider: account.ProviderClaude, Headroom: 0.6, ShortHeadroom: 0.6}}, 1); !ok {
		t.Fatal("score merge was rejected")
	}
	if ref.PublishWithoutRefreshForAccountGenerationAtScoreRevision(scores(0.1), 1, old) {
		t.Fatal("a republication overwrote a newer score merge")
	}
	if ref.PublishWithoutRefreshForAccountGenerationAtScoreRevision(scores(0.1), 0, ref.ScoreRevision()) {
		t.Fatal("a republication from an older account generation was accepted")
	}
}

// Scored is "there are scores to route on while a refresh runs", not "the
// refresh clock is set": an account reload makes the scores stale and keeps
// them, so only an explicit SetUpdatedAt(time.Time{}) or a ref that never held
// a scheduler reads unscored (PATCHES section 44).
func TestSchedulerRefScoredSurvivesAnAccountReload(t *testing.T) {
	if (&SchedulerRef{}).Scored() {
		t.Fatal("a zero SchedulerRef reads scored")
	}
	ref := NewSchedulerRef(NewScheduler([]Score{{AccountID: "a", Headroom: 0.9, ShortHeadroom: 0.9}}))
	if !ref.Scored() {
		t.Fatal("a ref built with scores reads unscored")
	}
	ref.AdvanceAccountGeneration(1)
	if !ref.Stale(time.Minute) {
		t.Fatal("precondition: an account reload leaves the scores stale")
	}
	if !ref.Scored() {
		t.Fatal("an account reload made the ref read unscored; its scores are stale, not absent")
	}
	ref.SetUpdatedAt(time.Time{})
	if ref.Scored() {
		t.Fatal("SetUpdatedAt(time.Time{}) must ask for a re-score before routing")
	}
	if !ref.BeginRefreshIfStaleForAccountGeneration(time.Minute, 1) {
		t.Fatal("could not claim the refresh")
	}
	ref.FinishRefreshForAccountGeneration(Scheduler{}, false, 1)
	if !ref.Scored() {
		t.Fatal("a finished refresh, even one with no fresh scores, leaves the ref unscored")
	}
	fresh := &SchedulerRef{}
	fresh.Set(NewScheduler(nil))
	if !fresh.Scored() {
		t.Fatal("a publish leaves the ref unscored")
	}
}

// A mark that lapses only so that the account is tried again names no time.
func TestOnlyALimitHasATimeAtWhichItRolls(t *testing.T) {
	now := time.Now()
	rolls := now.Add(time.Hour)
	ref := NewSchedulerRef(NewScheduler(nil))
	ref.MarkExhaustedUntil(account.ProviderCodex, "a", "", rolls)
	if at, known := ref.LimitRollsAt(account.ProviderCodex, "a", "gpt", now); !known || !at.Equal(rolls) {
		t.Fatalf("a spent limit rolls at %v (known %t), want %v", at, known, rolls)
	}
	ref.MarkModelIncompatible(account.ProviderCodex, "a", "gpt")
	if at, known := ref.LimitRollsAt(account.ProviderCodex, "a", "gpt", now); known {
		t.Fatalf("an account without the model has a time: %v", at)
	}
	if _, known := ref.LimitRollsAt(account.ProviderCodex, "a", "other", now); !known {
		t.Fatal("another model lost its time")
	}
	ref.MarkAccountUnavailableUntil(account.ProviderCodex, "a", rolls)
	if at, known := ref.LimitRollsAt(account.ProviderCodex, "a", "other", now); known {
		t.Fatalf("an account that is refused has a time: %v", at)
	}
}

// A refused login is tried again after a while, and that says nothing about
// it: the refusal stands until something newer is heard about the same login.
func TestARefusalOfALoginOutlastsItsMark(t *testing.T) {
	one := account.Account{ID: "one", Provider: account.ProviderClaude, Token: "tok-one"}
	renewed := one
	renewed.Token = "tok-two"
	for name, tc := range map[string]struct {
		news   func(*SchedulerRef)
		stands bool
	}{
		"nothing": {func(*SchedulerRef) {}, true},
		"an answer from before": {func(ref *SchedulerRef) {
			ref.CredentialAccepted(one.Provider, one.ID, one.Token, time.Now().Add(-time.Minute))
		}, true},
		"an answer to another login": {func(ref *SchedulerRef) { ref.CredentialAccepted(one.Provider, one.ID, "tok-other", time.Now()) }, true},
		"an answer to this login":    {func(ref *SchedulerRef) { ref.CredentialAccepted(one.Provider, one.ID, one.Token, time.Now()) }, false},
		"a new login":                {func(ref *SchedulerRef) { ref.SyncAccountCredentials(1, 2, []account.Account{renewed}) }, false},
		"the account goes and is back": {func(ref *SchedulerRef) {
			ref.AdvanceAccountGenerationWithAccounts(2, 2, nil)
			ref.AdvanceAccountGenerationWithAccounts(3, 3, []account.Account{one})
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			ref := NewSchedulerRef(NewScheduler([]Score{{AccountID: one.ID, Provider: one.Provider, Headroom: 1, ShortHeadroom: 1}}))
			ref.MarkCredentialExhaustedForSnapshot(one.Provider, one.ID, one.Token, time.Now(), errors.New("on hold"), 1, 1, []account.Account{one})
			if ref.Get().Exhausted(one.Provider, one.ID) {
				t.Fatal("the account is not tried again")
			}
			tc.news(ref)
			if cause, stands := ref.CredentialRefused(one.Provider, one.ID); stands != tc.stands || stands != (cause != nil) {
				t.Errorf("the refusal stands: %t for %v, want %t", stands, cause, tc.stands)
			}
		})
	}
}
