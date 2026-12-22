  provider renews c1
  provider renews c2
  provider refuses a socket of c1: 429
socket x1 -> refused: 429
socket turn x1 -> 429 "websocket: bad handshake"
  provider refuses a socket of c1: 429
socket x1 -> refused: 429
socket turn x1 -> 429 "websocket: bad handshake"
  provider opens a socket as c1
socket x1 opens
  provider socket turn as c1
socket turn x1 -> 200 hello from c1
read usage: c1 c2
