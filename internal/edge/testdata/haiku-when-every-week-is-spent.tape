  provider messages as m1 (model claude-haiku-5)
turn s1 claude-haiku-5 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
the account that answered meets its five-hour limit
  provider messages as m1 (model claude-haiku-5)
  provider messages as b1 (model claude-haiku-5)
turn s1 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-pool local)
turn s1 claude-haiku-5 -> 503 "upstream account is paused after a rate limit" (retry-after 1; x-subrouter-reason admission_paused)
turn s1 claude-haiku-5 -> 503 "upstream account is paused after a rate limit" (retry-after 1; x-subrouter-reason admission_paused)
turn s1 claude-haiku-5 -> 503 "upstream account is paused after a rate limit" (retry-after 1; x-subrouter-reason admission_paused)
read usage: b1 m1
