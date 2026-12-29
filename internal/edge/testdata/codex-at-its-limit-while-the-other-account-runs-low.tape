  provider renews spent-0
  provider renews low-0
  provider opens a socket as spent-0
socket s-0 opens
  provider socket turn as spent-0
socket turn s-0 -> 200 hello from spent-0
the account on the laptop meets its limit, and the other one runs low
  provider socket turn as spent-0
socket s-0 closes: websocket: close 1013: account quota exhausted; reconnecting with available account
  provider opens a socket as low-0
socket s-0 opens
  provider socket turn as low-0
socket turn s-0 -> 200 hello from low-0
  provider socket turn as low-0
socket turn s-0 -> 200 hello from low-0
  provider opens a socket as low-0
socket new-0 opens
  provider socket turn as low-0
socket turn new-0 -> 200 hello from low-0
  provider renews spent-1
  provider renews low-1
  provider opens a socket as spent-1
socket s-1 opens
  provider socket turn as spent-1
socket turn s-1 -> 200 hello from spent-1
the account on the box meets its limit, and the other one runs low
  provider socket turn as spent-1
socket s-1 closes: websocket: close 1013: account quota exhausted; reconnecting with available account
  provider opens a socket as low-1
socket s-1 opens
  provider socket turn as low-1
socket turn s-1 -> 200 hello from low-1
  provider socket turn as low-1
socket turn s-1 -> 200 hello from low-1
  provider opens a socket as low-1
socket new-1 opens
  provider socket turn as low-1
socket turn new-1 -> 200 hello from low-1
read usage: low-0 low-1 spent-0 spent-1
