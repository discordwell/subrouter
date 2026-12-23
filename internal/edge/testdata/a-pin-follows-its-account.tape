  provider messages as b1 (model claude-opus-5-6)
turn p1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-pool local)
$ sr claude move b1 two
    Moved "b1" to two. two is now its only owner.
  provider messages as b1 (model claude-opus-5-6)
turn p1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer two; x-subrouter-pool remote)
turn p-nobody claude-opus-5-6 -> 503 "requested account \"nobody\" not found here or on any peer" (x-subrouter-reason account_not_found)
it takes less than two minutes: true
the box with b1 restarts, and is back in 40 seconds
  provider messages as b1 (model claude-opus-5-6)
turn p-b1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer two; x-subrouter-pool remote)
it takes less than two minutes: true
read usage: b1 b2 c1
