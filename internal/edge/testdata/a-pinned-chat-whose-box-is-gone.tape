  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
the box of a pinned chat has been away for 20 minutes
turn s1 claude-opus-5-6 -> 503 api_error: subrouter: the box that has this session cannot be reached: no answer since 00:06. Retry shortly. (retry-after 5)
  provider messages as m1 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
it is back
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
read usage: b1 c1 m1
