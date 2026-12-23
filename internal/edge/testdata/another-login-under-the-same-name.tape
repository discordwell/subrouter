  provider messages as a2 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a2 (x-subrouter-account a2; x-subrouter-pool local)
before the page says of a1: 100% used of its week, 1 resets
a login of somebody else is put under the name a1: 200
ten seconds later the page says of a1: 10% used of its week, 0 resets
  provider messages as x1 (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from x1 (x-subrouter-account a1; x-subrouter-pool local)
after a restart the page says of a1: 10% used of its week, 0 resets
  provider messages as x1 (model claude-opus-5-6)
turn s3 claude-opus-5-6 -> 200 hello from x1 (x-subrouter-account a1; x-subrouter-pool local)
read usage: a1 a2 x1
