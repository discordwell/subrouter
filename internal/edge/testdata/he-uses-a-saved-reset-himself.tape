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
    {
      "account": "a4",
      "dry_run": true,
      "status": {
        "eligible": true,
        "at_limit": true,
        "exhausted": [
          "seven_day"
        ],
        "grants": [
          {
            "id": "reset_0",
            "resets_total": 1,
            "resets_left": 1,
            "ends_at": "TIME",
            "clears": [
              "seven_day",
              "seven_day_overage_included"
            ],
            "paused": false,
            "usable_now": true,
            "use_requires_limit": false
          },
          {
            "id": "reset_1",
            "resets_total": 1,
            "resets_left": 1,
            "ends_at": "TIME",
            "clears": [
              "seven_day",
              "seven_day_overage_included"
            ],
            "paused": false,
            "usable_now": true,
            "use_requires_limit": false
          }
        ],
        "next_grant_id": "reset_0"
      },
      "status_source": "cache",
      "windows": [
        {
          "Name": "5h",
          "UsedPercent": 0,
          "LimitWindowSeconds": 18000,
          "ResetAfterSeconds": 10799,
          "reset_at": "TIME",
          "Feature": ""
        },
        {
          "Name": "7d",
          "UsedPercent": 100,
          "LimitWindowSeconds": 604800,
          "ResetAfterSeconds": 361799,
          "reset_at": "TIME",
          "Feature": ""
        },
        {
          "Name": "oauth-apps-weekly",
          "UsedPercent": 0,
          "LimitWindowSeconds": 604800,
          "ResetAfterSeconds": 361799,
          "reset_at": "TIME",
          "Feature": "claude-fable"
        }
      ],
      "grant": {
        "id": "reset_0",
        "resets_total": 1,
        "resets_left": 1,
        "ends_at": "TIME",
        "clears": [
          "seven_day",
          "seven_day_overage_included"
        ],
        "paused": false,
        "usable_now": true,
        "use_requires_limit": false
      },
      "organization": "org-a4-0001",
      "account_email": "a4@example.com",
      "claimable": true,
      "resets_left_before": 1
    }
he mistypes the name
$ sr claude reset b5
    no daemon this machine can reach holds a Claude account "b5"
Anthropic fails, and he sends it again
$ sr claude reset a6
    a6 (local): not known whether the week reset was used: claim failed: 500 Internal Server Error: api_error: try again later. Run the same command again in a few minutes: it finds out, and uses this same reset or none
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
  provider messages as a9 (model any Fable)
  provider messages as a9 (model any Fable)
  provider messages as a9 (model any Fable)
  provider claims reset_0 of a9, whose week was 100% used
$ sr claude reset a9
    a9 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1h ago); weekly reset still Wed Jan 5 04:42 UTC; 1 reset left
the usage page calls the resets unavailable, for an hour now
  provider messages as a10 (model any Fable)
  provider messages as a10 (model any Fable)
  provider messages as a10 (model any Fable)
  provider claims reset_0 of a10, whose week was 100% used
$ sr claude reset a10
    a10 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1h ago); weekly reset still Wed Jan 5 05:43 UTC; 1 reset left
the account is kept for pinned sessions
  provider claims reset_0 of a11, whose week was 100% used
$ sr claude reset a11
    a11 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Wed Jan 5 06:44 UTC; 1 reset left
one reset is good for two, the answer gets lost, and he sends it again
  provider claims for_two of a12, whose week was 100% used
$ sr claude reset a12
    a12 (local): week reset claimed — the answer got lost, but Anthropic's usage page shows it used; 7d 100% -> 0% used, 5h 0%, Fable 0%; 1 reset left
$ sr claude reset a12
    a12 (local): not reset: its week is 0% used (100% left); re-run with --yes to reset it anyway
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
    a15@example.com (local): reset credit redeemed — 7d 100% -> 0% used
$ sr codex reset codex-owner-HASH --yes
    a15@example.com (local): not redeemed: no rate-limit reset credits available
nobody says when the resets end
  provider claims reset_0 of a16, whose week was 100% used
$ sr claude reset a16
    a16 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Wed Jan 5 06:53 UTC; 1 reset left
  provider renews a17
the same for Codex
  provider claims reset_0 of a17, whose week was 100% used
$ sr codex reset codex-owner-HASH
    a17@example.com (local): reset credit redeemed — 7d 100% -> 0% used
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
    a19@example.com (local): reset credit redeemed — 7d 100% -> 0% used
  provider renews a20
Codex, and half the week is left
$ sr codex reset codex-owner-HASH
    a20@example.com (local): not reset: its week is 50% used (50% left); re-run with --yes to reset it anyway
  provider claims reset_0 of a20, whose week was 50% used
$ sr codex reset codex-owner-HASH --yes
    a20@example.com (local): reset credit redeemed — 7d 50% -> 0% used; note: it was not at its weekly limit
  provider renews a21
Codex, and he names the account by its address, as sr codex list shows it
  provider claims reset_0 of a21, whose week was 100% used
$ sr codex reset a21@example.com
    a21@example.com (local): reset credit redeemed — 7d 100% -> 0% used
read profile: a0 a1 a10 a11 a12 a13 a14 a16 a18 a2 a3 a4 a6 a7 a8 a9
read usage: a0 a1 a10 a11 a12 a13 a14 a15 a16 a17 a18 a19 a2 a20 a21 a3 a4 a5 a6 a7 a8 a9
