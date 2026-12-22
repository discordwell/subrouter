  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
Anthropic puts a1 on hold, and then its token runs out
  provider has a1 on hold and does not renew it
  provider has a1 on hold and does not renew it
  provider messages as a2 (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from a2 (x-subrouter-account a2; x-subrouter-pool local)
  provider messages as a2 (model claude-opus-5-6)
turn s3 claude-opus-5-6 -> 200 hello from a2 (x-subrouter-account a2; x-subrouter-pool local)
read usage: a1 a2
