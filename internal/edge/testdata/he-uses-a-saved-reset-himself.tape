the week is used up
  provider claims reset_0 of a0, whose week was 100% used
$ sr claude reset a0
    a0 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Wed Jan 5 04:30 UTC; 1 reset left
a twentieth of the week is left
  provider claims reset_0 of a1, whose week was 95% used
$ sr claude reset a1
    a1 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 95% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Wed Jan 5 04:31 UTC; 1 reset left; note: as of that read it was not at a limit this reset clears (exhausted: none)
half the week is left
$ sr claude reset a2
    a2 (local): not reset: its week is 50% used (50% left); re-run with --yes to reset it anyway
  provider claims reset_0 of a2, whose week was 50% used
$ sr claude reset a2 --yes
    a2 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 50% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Wed Jan 5 04:32 UTC; 1 reset left; note: as of that read it was not at a limit this reset clears (exhausted: none)
the week rolls within a day
$ sr claude reset a3
    a3 (local): not reset: its week rolls on its own in 20h 25m; re-run with --yes to reset it anyway
  provider claims reset_0 of a3, whose week was 100% used
$ sr claude reset a3 --yes
    a3 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Sat Jan 1 20:30 UTC; 1 reset left
he only asks
$ sr claude reset a4 --dry-run
    Claude account a4, held by this machine's daemon (dry run)
      login:        a4@example.com (organization org-a4-0001)
      left:         1 of 1, use by Mon Jan 3 12:06 UTC = 12:06 UTC (expires in 2d 11h)
      clears:       seven_day, seven_day_overage_included
      now:          5h 0% used (resets in 2h 59m) · 7d 100% used (resets in 4d 4h)
      at a limit:   yes (exhausted: seven_day)
      read:         the daemon's read 1m ago (a claim goes by it too; Anthropic decides)
      claimable:    yes, as far as this daemon can check; Anthropic decides on the claim itself
    Dry run: nothing was sent to Anthropic. `sr claude reset a4` claims it (one-time).
he mistypes the name
$ sr claude reset b5
    no daemon this machine can reach holds a Claude account "b5"
Anthropic fails, and he sends it again
$ sr claude reset a6
    a6 (local): may have landed — no definite answer: claim failed: 500 Internal Server Error: api_error: try again later; the same daemon resends request id ID on a retry within 10 minutes; `sr status` shows whether it landed (the Resets column)
  provider claims reset_0 of a6, whose week was 100% used
$ sr claude reset a6
    a6 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0%; weekly reset still Wed Jan 5 04:38 UTC; 1 reset left
Anthropic is busy for 20 seconds
  provider claims reset_0 of a7, whose week was 100% used
$ sr claude reset a7
    a7 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Wed Jan 5 04:40 UTC; 1 reset left (waited 1m on Anthropic's rate limit)
nobody may read the usage page
  provider claims reset_0 of a8, whose week was 100% used
$ sr claude reset a8
    a8 (local): week reset claimed — cleared seven_day, seven_day_overage_included; weekly reset still Wed Jan 5 04:41 UTC; 1 reset left
the usage page says nothing of resets, for an hour now
  provider messages as a9 (model claude-fable-5)
  provider messages as a9 (model claude-fable-5)
  provider messages as a9 (model claude-fable-5)
$ sr claude reset a9
    a9 (local): not claimed: Anthropic returned no saved-reset (cedar_ember) block for this account
the usage page calls the resets unavailable, for an hour now
  provider messages as a10 (model claude-fable-5)
  provider messages as a10 (model claude-fable-5)
  provider messages as a10 (model claude-fable-5)
$ sr claude reset a10
    a10 (local): not claimed: Anthropic could not read this account's saved reset right now (ineligible_reason: unavailable); try again in a moment
the account is kept for pinned sessions
  provider claims reset_0 of a11, whose week was 100% used
$ sr claude reset a11
    a11 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Wed Jan 5 06:44 UTC; 1 reset left
one reset is good for two, the answer gets lost, and he sends it again
  provider claims for_two of a12, whose week was 100% used
$ sr claude reset a12
    a12 (local): may have landed — no definite answer: claim not answered: Post "https://api.anthropic.com/api/organizations/org-a12-0001/reset_rate_limits": EOF; the same daemon resends request id ID on a retry within 10 minutes; `sr status` shows whether it landed (the Resets column)
  provider is asked again for the claim of for_two of a12
$ sr claude reset a12
    a12 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 0% used, 5h 0%, Fable 0%; weekly reset still Wed Jan 5 06:45 UTC; 1 reset left; note: it was not at a limit this reset clears (exhausted: none)
one reset is good for two, and he uses it twice
  provider claims for_two of a13, whose week was 100% used
$ sr claude reset a13
    a13 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Wed Jan 5 06:47 UTC; 1 reset left
  provider claims for_two of a13, whose week was 0% used
$ sr claude reset a13 --yes
    a13 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 0% used, 5h 0%, Fable 0%; weekly reset still Wed Jan 5 06:47 UTC; 0 resets left; note: as of the daemon's read 1m ago it was not at a limit this reset clears (exhausted: none)
one of the two ran out yesterday, and is still on the list
  provider claims lasts of a14, whose week was 100% used
$ sr claude reset a14
    a14 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Wed Jan 5 06:49 UTC; 0 resets left
$ sr claude reset a14 --yes
    a14 (local): not claimed: the saved reset expired 1999-12-31T19:00:00Z
  provider renews a15
the same for Codex
  provider claims lasts of a15, whose week was 100% used
$ sr codex reset codex-owner-HASH
    codex-owner-HASH (local): reset credit redeemed — 7d 100% -> 0% used
$ sr codex reset codex-owner-HASH --yes
    codex-owner-HASH (local): not redeemed: no rate-limit reset credits available
nobody says when the resets end
  provider claims reset_0 of a16, whose week was 100% used
$ sr claude reset a16
    a16 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Wed Jan 5 06:53 UTC; 1 reset left
  provider renews a17
the same for Codex
  provider claims reset_0 of a17, whose week was 100% used
$ sr codex reset codex-owner-HASH
    codex-owner-HASH (local): reset credit redeemed — 7d 100% -> 0% used
he uses both, and means to
  provider claims reset_0 of a18, whose week was 100% used
$ sr claude reset a18
    a18 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Wed Jan 5 06:55 UTC; 1 reset left
  provider claims reset_1 of a18, whose week was 0% used
$ sr claude reset a18 --yes
    a18 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 0% used, 5h 0%, Fable 0%; weekly reset still Wed Jan 5 06:55 UTC; 0 resets left; note: as of the daemon's read 1m ago it was not at a limit this reset clears (exhausted: none)
  provider renews a19
Codex, and the week is used up
  provider claims reset_0 of a19, whose week was 100% used
$ sr codex reset codex-owner-HASH
    codex-owner-HASH (local): reset credit redeemed — 7d 100% -> 0% used
  provider renews a20
Codex, and half the week is left
$ sr codex reset codex-owner-HASH
    codex-owner-HASH (local): not reset: its week is 50% used (50% left); re-run with --yes to reset it anyway
  provider claims reset_0 of a20, whose week was 50% used
$ sr codex reset codex-owner-HASH --yes
    codex-owner-HASH (local): reset credit redeemed — 7d 50% -> 0% used; note: it was not at its weekly limit
read profile: a0 a1 a11 a12 a13 a14 a16 a18 a2 a3 a4 a6 a7 a8
read usage: a0 a1 a10 a11 a12 a13 a14 a15 a16 a17 a18 a19 a2 a20 a3 a4 a5 a6 a7 a8 a9
