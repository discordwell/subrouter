  provider renews c1
  provider renews b1
  provider opens a socket as c1
socket x opens
  provider socket turn as c1
socket turn x -> 200 hello from c1
c1 is past its plan, and nobody else has one:
  provider socket turn as c1
socket turn x -> 200 hello from c1
the box has a plan again:
socket x closes: websocket: close 1013: another account may have room in its plan; reconnecting
  provider opens a socket as b1
socket x opens
  provider socket turn as b1
socket turn x -> 200 hello from b1
it is spent as well, and the chat goes on there, where its cache is, with the credits:
socket x closes: websocket: close 1013: another account may have room in its plan; reconnecting
  provider opens a socket as b1
socket x opens
  provider socket turn as b1
socket turn x -> 200 hello from b1
c1 has a plan again:
socket x closes: websocket: close 1013: another account may have room in its plan; reconnecting
  provider opens a socket as c1
socket x opens
  provider socket turn as c1
socket turn x -> 200 hello from c1
read usage: b1 c1
