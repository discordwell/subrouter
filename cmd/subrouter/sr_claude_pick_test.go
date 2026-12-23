package main

import (
	"errors"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

func claudePickRow(email string, headroom float64) srUsageRow {
	return srUsageRow{
		email:    email,
		provider: accounts.ProviderClaude,
		authMode: accounts.AuthModeOAuth,
		planType: "claude",
		headroom: headroom,
	}
}

func TestBestClaudeUsageRowPicksMostHeadroom(t *testing.T) {
	rows := []srUsageRow{
		claudePickRow("half@example.com", 0.5),
		claudePickRow("fresh@example.com", 0.99),
		claudePickRow("weekly-tight@example.com", 0.1),
	}
	target := bestClaudeUsageRow(rows)
	if target == nil || target.email != "fresh@example.com" {
		t.Fatalf("target = %+v, want fresh@example.com", target)
	}
}

func TestBestClaudeUsageRowSkipsCookedErroredExhausted(t *testing.T) {
	cooked := claudePickRow("cooked@example.com", 0.9)
	cooked.tempCooked = true
	errored := claudePickRow("error@example.com", 1)
	errored.err = errors.New("usage fetch failed: 429")
	exhausted := claudePickRow("exhausted@example.com", 0.8)
	exhausted.verdict = &selectacct.NewSessionVerdict{Reason: selectacct.VerdictExhausted}
	ok := claudePickRow("ok@example.com", 0.3)
	target := bestClaudeUsageRow([]srUsageRow{cooked, errored, exhausted, ok})
	if target == nil || target.email != "ok@example.com" {
		t.Fatalf("target = %+v, want ok@example.com", target)
	}
}

func TestBestClaudeUsageRowNilWhenAllUnusable(t *testing.T) {
	cooked := claudePickRow("cooked@example.com", 0)
	if target := bestClaudeUsageRow([]srUsageRow{cooked}); target != nil {
		t.Fatalf("target = %+v, want nil", target)
	}
}
