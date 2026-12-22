  provider renews c1
  provider renews c2
  provider opens a socket as c1
socket x1 opens
  provider socket turn as c1
socket turn x1 -> 200 hello from c1
  provider socket turn as c1
socket turn x1 -> 200 hello from c1
  provider socket turn as c1
socket x1 closes: websocket: close 1013: account quota exhausted; reconnecting with available account
  provider opens a socket as c2
socket x1 opens
  provider socket turn as c2
socket turn x1 -> 200 hello from c2
  provider socket turn as c2
socket turn x1 -> 200 hello from c2
read usage: c1 c2
