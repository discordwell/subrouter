  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
the open connections to the box stand still. New ones work, and another chat goes on on one of them
turn s1 claude-opus-5-6 -> 502 "peer box could not be reached"
the first chat had its answer within 20 seconds: false
read usage: b1 m1
