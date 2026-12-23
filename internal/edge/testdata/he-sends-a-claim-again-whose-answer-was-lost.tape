at once
  provider claims reset_0 of a0, whose week was 100% used
$ sr claude reset a0
    a0 (local): may have landed — no definite answer: claim not answered: Post "https://api.anthropic.com/api/organizations/org-a0-0001/reset_rate_limits": EOF; the same daemon resends request id ID on a retry within 10 minutes; `sr status` shows whether it landed (the Resets column)
  provider claims reset_1 of a0, whose week was 0% used
$ sr claude reset a0
    a0 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 0% used, 5h 0%, Fable 0%; weekly reset still Wed Jan 5 04:30 UTC; 0 resets left; note: it was not at a limit this reset clears (exhausted: none)
a quarter of an hour later
  provider claims reset_0 of a1, whose week was 100% used
$ sr claude reset a1
    a1 (local): may have landed — no definite answer: claim not answered: Post "https://api.anthropic.com/api/organizations/org-a1-0001/reset_rate_limits": EOF; the same daemon resends request id ID on a retry within 10 minutes; `sr status` shows whether it landed (the Resets column)
  provider messages as a1 (model claude-fable-5)
$ sr claude reset a1
    a1 (local): not reset: its week is 0% used (100% left); re-run with --yes to reset it anyway
after a restart of the daemon
  provider claims reset_0 of a2, whose week was 100% used
$ sr claude reset a2
    a2 (local): may have landed — no definite answer: claim not answered: Post "https://api.anthropic.com/api/organizations/org-a2-0001/reset_rate_limits": EOF; the same daemon resends request id ID on a retry within 10 minutes; `sr status` shows whether it landed (the Resets column)
  provider messages as a2 (model claude-fable-5)
$ sr claude reset a2
    a2 (local): not reset: its week is 0% used (100% left); re-run with --yes to reset it anyway
at once, and Anthropic had answered 500 though it was used
  provider claims reset_0 of a3, whose week was 100% used
$ sr claude reset a3
    a3 (local): may have landed — no definite answer: claim failed: 500 Internal Server Error: api_error: try again later; the same daemon resends request id ID on a retry within 10 minutes; `sr status` shows whether it landed (the Resets column)
  provider claims reset_1 of a3, whose week was 0% used
$ sr claude reset a3
    a3 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 0% used, 5h 0%, Fable 0%; weekly reset still Wed Jan 5 04:51 UTC; 0 resets left; note: it was not at a limit this reset clears (exhausted: none)
at once, and the usage page shows the old figures for five minutes
  provider claims reset_0 of a4, whose week was 100% used
$ sr claude reset a4
    a4 (local): may have landed — no definite answer: claim not answered: Post "https://api.anthropic.com/api/organizations/org-a4-0001/reset_rate_limits": EOF; the same daemon resends request id ID on a retry within 10 minutes; `sr status` shows whether it landed (the Resets column)
  provider is asked again for the claim of reset_0 of a4
$ sr claude reset a4
    a4 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% used, 5h 0%, Fable 0%; weekly reset still Wed Jan 5 04:53 UTC; 1 reset left
  provider renews a5
at once, for Codex
  provider claims reset_0 of a5, whose week was 100% used
$ sr codex reset codex-owner-HASH
    codex-owner-HASH (local): not redeemed: Post "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume": EOF
$ sr codex reset codex-owner-HASH
    codex-owner-HASH (local): not reset: its week is 0% used (100% left); re-run with --yes to reset it anyway
  provider renews a6
a quarter of an hour later, for Codex
  provider claims reset_0 of a6, whose week was 100% used
$ sr codex reset codex-owner-HASH
    codex-owner-HASH (local): not redeemed: Post "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume": EOF
$ sr codex reset codex-owner-HASH
    codex-owner-HASH (local): not reset: its week is 0% used (100% left); re-run with --yes to reset it anyway
read profile: a0 a1 a2 a3 a4
read usage: a0 a1 a2 a3 a4 a5 a6
