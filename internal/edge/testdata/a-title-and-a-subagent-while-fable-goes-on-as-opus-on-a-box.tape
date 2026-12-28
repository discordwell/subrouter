  provider messages as b1 (model claude-opus-5-6; changed model)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6; changed model)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
a new chat would go to c1 now. Claude Code asks Haiku for a title
  provider messages as b1 (model claude-haiku-5)
turn s1 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6; changed model)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6; changed model)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
the laptop's own account has Fable again
  provider messages as m1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as m1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
read usage: b1 c1 m1
