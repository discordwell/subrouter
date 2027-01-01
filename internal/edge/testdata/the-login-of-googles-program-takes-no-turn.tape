  provider renews b1
  provider messages as m1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider responses as b1 (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from b1 (x-subrouter-account codex-owner-HASH; x-subrouter-peer box; x-subrouter-pool remote)
mac has in /_subrouter/pool.json: codex-owner-HASH at box; m1 at local
mac has in /_subrouter/budget.json: codex-owner-HASH at box; m1 at local
box has in /_subrouter/pool.json: codex-owner-HASH at local
box has in /_subrouter/budget.json: codex-owner-HASH at local
every account is used up, and Google's is not
turn s2 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 3d18h (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider responses as b1 (model gpt-5.6-codex)
turn x2 gpt-5.6-codex -> 503 "no accounts available" (x-subrouter-reason account_selection)
$ sr status
Local (this machine)

Claude · Max 20x ($200) · % left
Account  Week  Fable    5h  Rolls  Status
───────  ────  ─────  ────  ─────  ────────
m1         0%   100%  100%  3d18h  week out

Gemini · % left
Account               Week    5h  Rolls  Status
────────────────────  ────  ────  ─────  ───────────
agy                    70%        3d17h  as of 00:01
agy · Claude and GPT   90%  100%  3d17h  as of 00:01

Server: box (https://198.51.100.2:8443)

Codex · Plus ($20) · % left
Account         Week    5h  Rolls
──────────────  ────  ────  ─────
b1@example.com   10%  100%  3d18h

Gemini · % left
Account               Week    5h  Rolls  Status
────────────────────  ────  ────  ─────  ───────────
agy                    70%        3d17h  as of 00:01
agy · Claude and GPT   90%  100%  3d17h  as of 00:01

Total: 1 Claude profile, 2 Google accounts, 1 Codex (4 accounts)
$ sr status agy
Gemini · % left
Account               Week    5h  Rolls  Status
────────────────────  ────  ────  ─────  ───────────
agy                    70%        3d17h  as of 00:01
agy · Claude and GPT   90%  100%  3d17h  as of 00:01

It is the login of Google's own program, for subrouter gemini, subrouter agent gemini and subrouter image. Chats of Claude Code and Codex don't go there.
Server: box (https://198.51.100.2:8443)

Gemini · % left
Account               Week    5h  Rolls  Status
────────────────────  ────  ────  ─────  ───────────
agy                    70%        3d17h  as of 00:01
agy · Claude and GPT   90%  100%  3d17h  as of 00:01

It is the login of Google's own program, for subrouter gemini, subrouter agent gemini and subrouter image. Chats of Claude Code and Codex don't go there.
$ sr plot
subrouter · 7d burn pace · local + box                                       DAY TIME
  ────────────────────────────────────────────────────────────────────────────────────────

  claude   2.16×  ▕█████████████████╎█████████████████▉                      ▏  ceil 2.16×
  codex    1.95×  ▕█████████████████╎██████████████▍                         ▏  ceil 2.16×
  gemini   0.64×  ▕██████████▊      ╎                                        ▏  ceil 2.15×
                   0×               1×                                   3.5×
                   3 accounts across local + box · 1 held on both, counted once

  ceiling · next 168h   claude, 1 accounts
    (a line of the plot)
    (a line of the plot)
    (a line of the plot)
    (a line of the plot)
    (a line of the plot)
    (a line of the plot)
    (a line of the plot)
    (a line of the plot)
    (a line of the plot)
    (a line of the plot)
  1.0×└───────────────────────────────────────────────────────────────────────────────────
        Sat                    Mon                    Wed                    Fri
  (codex ceiling not charted)
  (gemini ceiling not charted)

  unspent · expiring soonest
  agy                              70%  in  89.8h
  b1@example.com                   10%  in  90.3h
  m1                                0%  in  90.3h
$ sr reset
No saved resets.
read usage: b1 m1
