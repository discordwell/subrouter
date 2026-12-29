  provider renews m1
  provider renews b1
  provider responses as m1 (model gpt-5.6-codex)
turn x9 gpt-5.6-codex -> 200 hello from m1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
over HTTP, the laptop's account meets its limit
  provider responses as m1 (model gpt-5.6-codex)
  provider responses as b1 (model gpt-5.6-codex)
turn x9 gpt-5.6-codex -> 200 hello from b1 (x-subrouter-account codex-owner-HASH; x-subrouter-peer box; x-subrouter-pool remote)
  provider responses as b1 (model gpt-5.6-codex)
turn x9 gpt-5.6-codex -> 200 hello from b1 (x-subrouter-account codex-owner-HASH; x-subrouter-peer box; x-subrouter-pool remote)
  provider responses as b1 (model gpt-5.6-codex)
turn x9 gpt-5.6-codex -> 200 hello from b1 (x-subrouter-account codex-owner-HASH; x-subrouter-peer box; x-subrouter-pool remote)
  provider opens a socket as m1
socket x13 opens
  provider socket turn as m1
socket turn x13 -> 200 hello from m1
on its socket, the laptop's account meets its limit
  provider socket turn as m1
socket x13 closes: websocket: close 1013: account quota exhausted; reconnecting with available account
  provider opens a socket as b1
socket x13 opens
  provider socket turn as b1
socket turn x13 -> 200 hello from b1
  provider socket turn as b1
socket turn x13 -> 200 hello from b1
  provider socket turn as b1
socket turn x13 -> 200 hello from b1
on its socket, the box's account meets its limit, and the laptop's has room again
  provider socket turn as b1
socket x13 closes: websocket: close 1013: account quota exhausted; reconnecting with available account
  provider opens a socket as m1
socket x13 opens
  provider socket turn as m1
socket turn x13 -> 200 hello from m1
  provider socket turn as m1
socket turn x13 -> 200 hello from m1
read usage: b1 m1
