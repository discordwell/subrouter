  provider renews a
  provider renews b
  provider opens a socket as a
socket x0 opens
  provider socket turn as a
socket turn x0 -> 200 hello from a
the agent leaves while the provider thinks: a provider is asked 0 times after that. Its next turn goes to a
  provider opens a socket as b
socket x1 opens
  provider socket turn as b
socket turn x1 -> 200 hello from b
the agent leaves after the turn was put off: a provider is asked 0 times after that. Its next turn goes to b
socket x2 closes: write tcp DAEMON->DAEMON: broken pipe
  provider opens a socket as b
socket x2 opens
  provider socket turn as b
socket turn x2 -> 200 hello from b
the agent leaves after the model had no room: a provider is asked 0 times after that. Its next turn goes to b
read usage: a b
