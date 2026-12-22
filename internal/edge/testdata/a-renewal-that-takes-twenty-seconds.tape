  provider renews c1
  provider renews a1
  provider renews c1
  provider gets a refresh token of a1 for the second time, and ends its login
  provider gets a refresh token of c1 for the second time, and ends its login
turn s1 claude-opus-5-6 -> 502 "refresh selected account: account token refresh did not complete: Post \"https://platform.claude.com/v1/oauth/token\": context deadline exceeded" (retry-after 2; x-subrouter-transient 1)
turn x1 gpt-5.6-codex -> 502 "refresh selected account: account token refresh did not complete: Post \"https://auth.openai.com/oauth/token\": context deadline exceeded" (retry-after 2; x-subrouter-transient 1)
turn s2 claude-opus-5-6 -> 503 "refresh selected account: Claude OAuth refresh failed: 400 Bad Request: {\"error\":\"invalid_grant\"}" (x-subrouter-reason account_selection)
turn x2 gpt-5.6-codex -> 503 "refresh selected account: token refresh failed (400): {\"error\":\"invalid_grant\"}" (x-subrouter-reason account_selection)
read usage: a1 c1
