  provider messages as b2 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b2 (x-subrouter-pool local)
for 40 seconds neither box reaches the provider: lookup anything: no such host
turn s1 claude-opus-5-6 -> 502 "upstream request failed" (x-subrouter-pool remote)
turn s1 claude-opus-5-6 -> 502 "upstream request failed" (x-subrouter-pool remote)
turn s1 claude-opus-5-6 -> 502 "upstream request failed" (x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
for 40 seconds neither box reaches the provider: silent
  provider messages as b2 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b2 (x-subrouter-pool local)
  provider messages as b2 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b2 (x-subrouter-pool local)
read usage: b1 b2
