  provider messages as m1 (model claude-opus-5-6)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider messages as m2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as m1 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
the reset of m2 is used 0 times
read usage: b1 b2 m1 m2
