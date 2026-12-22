  provider renews c1
  provider renews c2
  provider opens a socket as c1
socket x1 opens
  provider socket turn as c1
socket turn x1 -> 200 hello from c1
the model thinks for 40 seconds, and after five the daemon is updated
  provider socket turn as c1
socket turn x1 -> 200 hello from c1
socket x1 closes: write tcp 127.0.0.1:40008->DAEMON: broken pipe
  provider opens a socket as c1
socket x1 opens
  provider socket turn as c1
socket turn x1 -> 200 hello from c1
read usage: c1 c2
