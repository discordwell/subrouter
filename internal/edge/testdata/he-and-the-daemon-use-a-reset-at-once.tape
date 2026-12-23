  provider messages as a0 (model claude-opus-5-6)
turn sa0 claude-opus-5-6 -> 200 hello from a0 (x-subrouter-account a0; x-subrouter-pool local)
  provider messages as a0 (model claude-opus-5-6)
  provider claims reset_0 of a0, whose week was 100% used
  provider messages as a0 (model claude-opus-5-6)
turn sa0 claude-opus-5-6 -> 200 hello from a0 (x-subrouter-account a0; x-subrouter-pool local)
  provider claims reset_1 of a0, whose week was 0% used
he sends sr claude reset a0 while the daemon waits for the answer to its own claim: <nil> a0 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 0% used, 5h 0%, Fable 0%; weekly reset still Wed Jan 5 04:30 UTC; 0 resets left; note: as of the daemon's read 1m ago it was not at a limit this reset clears (exhausted: none)
used 1 1
  provider renews a1
  provider responses as a1 (model gpt-5.6-codex)
turn sa1 gpt-5.6-codex -> 200 hello from a1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as a1 (model gpt-5.6-codex)
  provider claims reset_0 of a1, whose week was 100% used
  provider responses as a1 (model gpt-5.6-codex)
turn sa1 gpt-5.6-codex -> 200 hello from a1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider claims reset_1 of a1, whose week was 0% used
he sends sr codex reset codex-owner-HASH while the daemon waits for the answer to its own claim: <nil> codex-owner-HASH (local): reset credit redeemed — 7d 0% used; note: it was not at its weekly limit
used 1 1
read profile: a0
read usage: a0 a1
