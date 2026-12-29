  provider messages as a1-0 (model claude-opus-5-6)
turn m0-c claude-opus-5-6 -> 200 hello from a1-0 (x-subrouter-account a1-0; x-subrouter-pool local)
a bare claude starts on a1-0, and nothing happens. Within 75 minutes: a1-0
  provider messages as a1-1 (model claude-opus-5-6)
  provider messages as a2-1 (model claude-opus-5-6)
turn m1-c claude-opus-5-6 -> 200 hello from a2-1 (x-subrouter-account a2-1; x-subrouter-pool local)
  provider messages as a1-1 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1-1 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1-1 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1-1 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream) (and on)
a bare claude starts on a1-1, and its week is used up. Within 75 minutes: a2-1
  provider messages as a1-2 (model claude-opus-5-6)
  provider messages as a2-2 (model claude-opus-5-6)
turn m2-c claude-opus-5-6 -> 200 hello from a2-2 (x-subrouter-account a2-2; x-subrouter-pool local)
  provider messages as a1-2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1-2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1-2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1-2 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream) (and on)
a bare claude starts on a1-2, and its five hours are used up. Within 75 minutes: a2-2
  provider refuses the login of a turn
  provider messages as a2-3 (model claude-opus-5-6)
turn m3-c claude-opus-5-6 -> 200 hello from a2-3 (x-subrouter-account a2-3; x-subrouter-pool local)
a bare claude starts on a1-3, and its login has ended. Within 75 minutes: a2-3
  provider messages as a1-4 (model claude-opus-5-6)
turn m4-c claude-opus-5-6 -> 200 hello from a1-4 (x-subrouter-account a1-4; x-subrouter-pool local)
a bare claude starts on a1-4, and its owner keeps a fifth of its week. Within 75 minutes: a1-4
read usage: a1-0 a1-1 a1-2 a1-3 a1-4 a2-0 a2-1 a2-2 a2-3 a2-4 a3-0 a3-1 a3-2 a3-3 a3-4
