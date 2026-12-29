  provider renews x1
  provider messages as m1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider responses as x1 (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from x1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
health lacks overload_retry_held.claude recovery_counters.claude.exhausted recovery_counters.claude.persistent_retries recovery_counters.claude.retries_held recovery_counters.claude.retryable_503_handoffs recovery_counters.codex.persistent_retries
usage-status lacks nothing
traffic lacks failures[].at failures[].error_class failures[].method failures[].path failures[].retry_path failures[].status
device-usage lacks nothing
claude-key-credit lacks nothing
sr key-credit: anthropic-key  $200.00 of $200.00 left, expires DATE 00:00Z, burn $0.00/h, on schedule (defaulted; set with sr key-credit set)
read usage: m1 x1
