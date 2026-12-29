the usage page of Anthropic takes 25 seconds, and the reset is used 1 times. sr status says that a claim waits for a page: false
the usage page of Anthropic never comes, and the reset is used 1 times. sr status says that a claim waits for a page: false
  provider renews a2
the usage page of OpenAI takes 25 seconds, and the reset is used 1 times. sr status says that a claim waits for a page: true
  the log of m2: WARN msg="saved resets: a claim waits for a page of its provider" account=a2@example.com provider=codex reset="the next one" waited=Ns
  the log of m2: WARN msg="saved resets: the claim that waited for the page goes on" account=a2@example.com provider=codex reset=week_reset waited=Ns
  provider renews a3
the usage page of OpenAI never comes, and the reset is used 0 times. sr status says that a claim waits for a page: true
  the log of m3: WARN msg="saved resets: a claim waits for a page of its provider" account=a3@example.com provider=codex reset="the next one" waited=Ns
  the log of m3: WARN msg="saved resets: the claim that waited for the page is given up, and nothing was sent" account=a3@example.com provider=codex reset="the next one" waited=Ns reason="Get \"https://chatgpt.com/backend-api/wham/rate-limit-reset-credits\": context deadline exceeded"
read profile: a0 a1
read usage: a0 a1 a2 a3
