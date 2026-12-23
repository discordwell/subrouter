  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
the box of a pinned chat has been away for 20 minutes
turn s1 claude-opus-5-6 -> 502 "the pinned account is not on this daemon and no peer could be reached" (x-subrouter-reason account_not_found)
  provider messages as m1 (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
it is back
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
read usage: b1 c1 m1
