  provider renews x1
  provider messages as m1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider responses as x1 (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from x1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
health lacks recovery_counters.claude.exhausted recovery_counters.claude.persistent_retries recovery_counters.claude.retries_held recovery_counters.claude.retryable_503_handoffs recovery_counters.codex.persistent_retries
usage-status lacks nothing
traffic lacks failures[].at failures[].error_class failures[].method failures[].path failures[].retry_path failures[].status
device-usage lacks nothing
claude-key-credit lacks nothing
account-state lacks [].accounts[].active_sessions
codex-capacity lacks accounts[].email accounts[].id accounts[].label accounts[].last_15m.episodes accounts[].last_15m.failures accounts[].last_15m.rate accounts[].last_15m.sessions accounts[].last_15m.successes accounts[].last_1h.episodes accounts[].last_1h.failures accounts[].last_1h.rate accounts[].last_1h.sessions accounts[].last_1h.successes accounts[].last_24h.episodes accounts[].last_24h.failures accounts[].last_24h.rate accounts[].last_24h.sessions accounts[].last_24h.successes accounts[].last_success accounts[].persistent accounts[].streak accounts[].streak_episodes accounts[].total_episodes accounts[].total_failures accounts[].total_successes persistent_rule retry_window taint_rule
metrics lacks subrouter_failover_peak_1m subrouter_failovers_1h subrouter_pool_busiest_share_1h subrouter_pool_placements_1h
  subrouter_routed_requests_total{provider="claude",account="claude:anthropic-key"} 0
  subrouter_routed_requests_total{provider="claude",account="m1"} 1
  subrouter_routed_requests_total{provider="codex",account="codex-owner-HASH"} 1
sr key-credit: anthropic-key  $200.00 of $200.00 left, expires DATE 00:00Z, burn $0.00/h, on schedule (defaulted; set with sr key-credit set)
read usage: m1 x1
