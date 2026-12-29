out loses its week first, and has no Nova left. A chat of Nova, and one of Opus:
  provider messages as has (model claude-nova-1)
turn n1 claude-nova-1 -> 200 hello from has (x-subrouter-account has; x-subrouter-pool local)
  provider messages as out (model claude-opus-5-6)
turn o1 claude-opus-5-6 -> 200 hello from out (x-subrouter-account out; x-subrouter-pool local)
no account has Nova left, and has answers Opus still
  provider messages as has (model claude-nova-1)
turn n1 claude-nova-1 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after 60; x-subrouter-account has; x-subrouter-pool local)
  provider messages as has (model claude-opus-5-6)
  provider messages as out (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
turn o2 claude-opus-5-6 -> 200 hello from has (x-subrouter-account has; x-subrouter-pool local)
read usage: has out
