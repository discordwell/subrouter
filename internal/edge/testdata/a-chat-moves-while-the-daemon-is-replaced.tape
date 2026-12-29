  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
a turn is on its way to b1, whose five hours are used up, and while it is there the daemon is replaced
the leaving worker moved the chat to m1. Ten minutes later b1 has room again
  provider messages as b1 (model any Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as m1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
a turn is on its way to b1, whose five hours are used up, and while it is there the daemon is replaced
the leaving worker moved the chat to c1. Ten minutes later b1 has room again
  provider messages as c1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from c1 (x-subrouter-account c1; x-subrouter-peer two; x-subrouter-pool remote)
read usage: b1 c1 m1
