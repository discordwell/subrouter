  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
the lid was closed for 20 minutes, right after a request to the box had failed. The box answers later than the provider
turn s1 claude-opus-5-6 -> 503 api_error: subrouter: the box that has this session cannot be reached: this machine has no connection. Retry shortly. (retry-after 5)
  provider messages as m1 (model claude-opus-5-6; changed messages)
turn s2 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
read usage: b1 m1
