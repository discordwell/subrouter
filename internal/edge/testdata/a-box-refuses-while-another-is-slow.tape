a box says nothing. While a new chat waits for it, the account that another box has offered is used up
  provider messages as b1 (model claude-opus-5-6)
turn own claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after HOURS; x-subrouter-account b1; x-subrouter-pool local)
  provider messages as b2 (model claude-opus-5-6; changed messages)
turn s1 claude-opus-5-6 -> 200 hello from b2 (x-subrouter-account b2; x-subrouter-peer one; x-subrouter-pool remote)
answered by b2 after 20 tenths of a second
read usage: b1 b2 c1 m1
