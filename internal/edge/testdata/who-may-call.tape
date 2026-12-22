turn s1 claude-opus-5-6 -> 401 "unauthorized"
GET /_subrouter/health -> 200 JSON
GET /_subrouter/accounts -> 200 JSON
GET /_subrouter/usage-status -> 200 JSON
GET /_subrouter/sessions -> 200 JSON
turn s1 claude-opus-5-6 -> 401 "unauthorized"
GET /_subrouter/health -> 200 JSON
GET /_subrouter/accounts -> 200 JSON
GET /_subrouter/usage-status -> 200 JSON
GET /_subrouter/sessions -> 200 JSON
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
GET /_subrouter/health -> 200 JSON
GET /_subrouter/accounts -> 200 JSON
GET /_subrouter/usage-status -> 200 JSON
GET /_subrouter/sessions -> 200 JSON
its owner asks GET /_subrouter/ready -> 200
its owner asks GET /_subrouter/accounts -> 200
its owner asks GET /_subrouter/usage-status -> 200
its owner asks GET /_subrouter/sessions -> 200
its owner asks GET /_subrouter/pool -> 200
its owner asks GET /_subrouter/nothing -> 404
read usage: a1
