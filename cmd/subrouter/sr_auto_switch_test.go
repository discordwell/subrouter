package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/budget"
	"github.com/discordwell/subrouter/selectacct"
)

func oauthAccount(provider accounts.Provider, id string) accounts.Account {
	return accounts.Account{ID: id, Provider: provider, AuthMode: accounts.AuthModeOAuth}
}

func roomOf(provider accounts.Provider, id string, room float64) selectacct.Score {
	return selectacct.Score{AccountID: id, Provider: provider, Headroom: room, ShortHeadroom: room, Fresh: true}
}

// The scheduler is shared by all providers. A reading of Codex and Claude leaves
// the others' scores alone, and that of an account whose page did not answer. It
// chooses the Claude account and writes no Codex login of the person's, also
// when a Claude and a Codex account have one name.
func TestAReadingOfTheAccountsKeepsWhatIsNotItsOwn(t *testing.T) {
	home := sandboxHostConfig(t)
	codexHome := filepath.Join(home, ".codex")
	t.Setenv("CODEX_HOME", codexHome)
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		roomOf(accounts.ProviderCodex, "shared", 0.95), roomOf(accounts.ProviderClaude, "shared", 0.05), roomOf(accounts.ProviderClaude, "silent", 0.21),
		roomOf(accounts.ProviderKimi, "kimi", 0.31), roomOf(accounts.ProviderGrok, "grok", 0.41),
	}))
	active := ""
	picked, err := srAutoSwitchOnce(t.Context(), srAutoSwitchConfig{
		Accounts: func() ([]accounts.Account, uint64) {
			return []accounts.Account{oauthAccount(accounts.ProviderCodex, "shared"), oauthAccount(accounts.ProviderClaude, "shared"), oauthAccount(accounts.ProviderClaude, "silent"),
				oauthAccount(accounts.ProviderKimi, "kimi"), oauthAccount(accounts.ProviderGrok, "grok")}, 0
		},
		SchedulerRef: ref,
		Ranking:      ref.Get,
		FetchScores: func(_ context.Context, candidates []accounts.Account) ([]selectacct.Score, int) {
			if len(candidates) != 3 {
				t.Errorf("it reads %+v, want the accounts of Codex and Claude", candidates)
			}
			return []selectacct.Score{roomOf(accounts.ProviderCodex, "shared", 0.1), roomOf(accounts.ProviderClaude, "shared", 0.9)}, 2
		},
		SwitchActiveClaude: func(id string) error { active = id; return nil },
		PinOnly:            func(string) bool { return false },
	})
	if err != nil || picked != "shared" || active != "shared" {
		t.Errorf("the active Claude profile is %q, said %q (%v), want shared, which has the most room", active, picked, err)
	}
	for _, want := range []selectacct.Score{roomOf(accounts.ProviderCodex, "shared", 0.1), roomOf(accounts.ProviderClaude, "shared", 0.9), roomOf(accounts.ProviderClaude, "silent", 0.21),
		roomOf(accounts.ProviderKimi, "kimi", 0.31), roomOf(accounts.ProviderGrok, "grok", 0.41)} {
		if got := ref.Get().ScoreFor(want.Provider, want.AccountID); got.Headroom != want.Headroom {
			t.Errorf("%s of %s has room %v, want %v", want.AccountID, want.Provider, got.Headroom, want.Headroom)
		}
	}
	if _, err := os.Stat(filepath.Join(codexHome, "auth.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the daemon wrote the person's own Codex login (%v)", err)
	}
}

// What happens to a reading when the pool changes while it is made. Asking twice
// costs a request for each account, so it is only done for other accounts.
func TestAReadingOutlivesWhatChangesMeanwhile(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(ref *selectacct.SchedulerRef, generation *uint64, id *string)
		asked  int
		want   string
	}{
		"nothing": {func(*selectacct.SchedulerRef, *uint64, *string) {}, 1, "first"},
		"another reading is published": {func(ref *selectacct.SchedulerRef, generation *uint64, _ *string) {
			if !ref.SetForAccountGenerationAtScoreRevision(selectacct.NewScheduler([]selectacct.Score{roomOf(accounts.ProviderCodex, "first", 0.8)}), *generation, ref.ScoreRevision()) {
				t.Fatal("the other reading was not published")
			}
		}, 1, "first"},
		"the reading renews the login": {func(ref *selectacct.SchedulerRef, generation *uint64, _ *string) {
			*generation++
			ref.AdvanceAccountGeneration(*generation)
		}, 1, "first"},
		"another account takes its place": {func(ref *selectacct.SchedulerRef, generation *uint64, id *string) {
			*generation++
			*id = "second"
			ref.AdvanceAccountGeneration(*generation)
		}, 2, "second"},
	} {
		ref, generation, id, asked := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), uint64(0), "first", 0
		read, err := readAccounts(t.Context(), srAutoSwitchConfig{
			Accounts: func() ([]accounts.Account, uint64) {
				return []accounts.Account{oauthAccount(accounts.ProviderCodex, id)}, generation
			},
			SchedulerRef: ref,
			FetchScores: func(_ context.Context, candidates []accounts.Account) ([]selectacct.Score, int) {
				if asked++; asked == 1 {
					defer tc.change(ref, &generation, &id)
				}
				return []selectacct.Score{roomOf(accounts.ProviderCodex, candidates[0].ID, 0.2)}, 1
			},
		})
		if err != nil || asked != tc.asked || len(read) != 1 || read[0].ID != tc.want {
			t.Errorf("%s: %d readings of %+v (%v), want %d and %s", name, asked, read, err, tc.asked, tc.want)
		}
		if got := ref.Get().ScoreFor(accounts.ProviderCodex, tc.want).Headroom; got != 0.2 {
			t.Errorf("%s: %s has room %v, want the 0.2 that was read", name, tc.want, got)
		}
	}
}

// The active Claude profile, which `sr claude` starts on, is the account that a new session would go to, and never one that is
// kept for pins (the owner, 2026-11-23, PATCHES §98). Until 2026-12-25 it was chosen by the ranking before the budget model.
func TestTheActiveClaudeProfileIsWhereANewSessionWouldGo(t *testing.T) {
	now := time.Now()
	const spent = 100
	holds := func(used float64, rolls int) *budget.Account {
		week := budget.Meter{Size: 1, Left: 1 - used/100, Window: 7 * 24 * time.Hour}
		if rolls > 0 {
			week.Refills = now.Add(time.Duration(rolls) * time.Hour)
		}
		return &budget.Account{Meters: []budget.Meter{week}}
	}
	for _, c := range []struct {
		name string
		pool map[string]*budget.Account
		pins string
		want string
		// silent: no usage page answers
		silent bool
	}{
		{"what is lost first", map[string]*budget.Account{"a": holds(10, 100), "b": holds(60, 9), "c": holds(5, 40)}, "", "b", false},
		{"a week that has not started", map[string]*budget.Account{"a": holds(10, 100), "b": holds(60, 9), "c": holds(0, 0)}, "", "c", false},
		{"the first is kept for pins", map[string]*budget.Account{"a": holds(10, 100), "b": holds(60, 9), "c": holds(5, 40)}, "b", "c", false},
		{"the first is spent", map[string]*budget.Account{"a": holds(10, 100), "b": holds(spent, 9)}, "", "a", false},
		{"one that nobody has read comes after one with room", map[string]*budget.Account{"a": nil, "b": holds(60, 100)}, "", "b", false},
		{"all are spent, and the profile stays", map[string]*budget.Account{"a": holds(spent, 100), "b": holds(spent, 9)}, "", "", false},
		{"no page answers, and the profile stays", map[string]*budget.Account{"a": holds(10, 100)}, "", "", true},
		{"only the one for pins has room, and the profile stays", map[string]*budget.Account{"a": holds(spent, 100), "b": holds(20, 9)}, "b", "", false},
	} {
		var list []accounts.Account
		var scores []selectacct.Score
		budgets := map[string]*budget.Account{}
		for id, holds := range c.pool {
			list = append(list, accounts.Account{ID: id, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth})
			score := selectacct.Score{AccountID: id, Provider: accounts.ProviderClaude, Headroom: 1, ShortHeadroom: 1, Fresh: true}
			if holds != nil {
				score.Headroom = holds.Meters[0].Left
				budgets[selectacct.ScoreKey(accounts.ProviderClaude, id)] = holds
			}
			scores = append(scores, score)
		}
		got := ""
		if _, err := srAutoSwitchOnce(t.Context(), srAutoSwitchConfig{
			Accounts:     func() ([]accounts.Account, uint64) { return list, 0 },
			SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
			FetchScores: func(context.Context, []accounts.Account) ([]selectacct.Score, int) {
				if c.silent {
					return scores, 0
				}
				return scores, len(scores)
			},
			Ranking: func() selectacct.Scheduler {
				return selectacct.NewScheduler(scores).WithBudgets(budgets)
			},
			SwitchActiveClaude: func(id string) error { got = id; return nil },
			PinOnly:            func(id string) bool { return id == c.pins },
		}); (err != nil) != c.silent {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: the profile is %q, want %q", c.name, got, c.want)
		}
	}
}
