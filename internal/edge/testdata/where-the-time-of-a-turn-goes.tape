the provider thinks for three seconds and then says something every 200 ms
  provider messages as m1 (model claude-opus-5-6)
turn s-m1 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
the log on where the time went: provider=3000 held=200 dialed=1
the provider thinks for three seconds and then says something every 200 ms
  provider messages as b1 (model claude-opus-5-6)
turn s-b1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
the log on where the time went: provider=3000 held=200 dialed=1
read usage: b1 m1
