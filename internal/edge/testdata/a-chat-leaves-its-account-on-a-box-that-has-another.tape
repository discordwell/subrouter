  provider renews m1
  provider renews b1
  provider renews b1-late
  provider responses as b1 (model gpt-5.6-codex)
turn http gpt-5.6-codex -> 200 hello from b1 (x-subrouter-account codex-owner-HASH; x-subrouter-peer box; x-subrouter-pool remote)
  provider opens a socket as b1
socket socket opens
  provider socket turn as b1
socket turn socket -> 200 hello from b1
the week of b1 is used up. m1 on the laptop loses its week next, and the other account of the box long after
  provider socket turn as b1
socket socket closes: websocket: close 1013: account quota exhausted; reconnecting with available account
  provider opens a socket as m1
socket socket opens
  provider socket turn as m1
socket turn socket -> 200 hello from m1
  provider responses as m1 (model gpt-5.6-codex)
turn http gpt-5.6-codex -> 200 hello from m1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
read usage: b1 b1-late m1
