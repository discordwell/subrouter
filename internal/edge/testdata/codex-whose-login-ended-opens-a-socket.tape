  provider renews c1
  provider renews c2
0 minutes later
  provider refuses a socket of c1: 401
socket x1 -> refused: 401
socket turn x1 -> 401 "websocket: bad handshake"
1 minutes later
  provider refuses a socket of c1: 401
socket x1 -> refused: 401
socket turn x1 -> 401 "websocket: bad handshake"
  provider refuses to renew c1
  provider refuses to renew c1
14 minutes later
  provider opens a socket as c2
socket x1 opens
  provider socket turn as c2
socket turn x1 -> 200 hello from c2
  provider refuses to renew c1
  provider refuses to renew c1
  provider refuses to renew c1
  provider refuses to renew c1 (and on)
60 minutes later
  provider socket turn as c2
socket turn x1 -> 200 hello from c2
read usage: c1 c2
