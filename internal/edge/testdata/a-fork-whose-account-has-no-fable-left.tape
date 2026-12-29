  provider messages as m1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
m1 has used up its Fable, and the box has some. The chat forks
  provider messages as m1 (model any Opus; changed model)
turn s1 claude-fable-5-2 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
the chat itself
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
read usage: b1 m1
