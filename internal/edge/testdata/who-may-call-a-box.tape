with no token: /_subrouter/health 200, /_subrouter/ready 200, /v1/messages 401, /_subrouter/usage-status 401, /_subrouter/accounts 401, /_subrouter/sessions 404, /_subrouter/pool 404, /_subrouter/pool.json 404, / 401, /_subrouter/account-import 404, /_subrouter/first 404, /_subrouter/drain 404, /_subrouter/nothing 404
with a token that nobody gave out: /_subrouter/health 200, /_subrouter/ready 200, /v1/messages 401, /_subrouter/usage-status 401, /_subrouter/accounts 401, /_subrouter/sessions 404, /_subrouter/pool 404, /_subrouter/pool.json 404, / 401, /_subrouter/account-import 404, /_subrouter/first 404, /_subrouter/drain 404, /_subrouter/nothing 404
  provider messages as b1 (model claude-opus-5-6)
with a client's token: /_subrouter/health 200, /_subrouter/ready 200, /v1/messages 200, /_subrouter/usage-status 403, /_subrouter/accounts 403, /_subrouter/sessions 404, /_subrouter/pool 404, /_subrouter/pool.json 404, / 200, /_subrouter/account-import 404, /_subrouter/first 404, /_subrouter/drain 404, /_subrouter/nothing 404
  provider messages as b1 (model claude-opus-5-6)
with another machine's token: /_subrouter/health 200, /_subrouter/ready 200, /v1/messages 200, /_subrouter/usage-status 200, /_subrouter/accounts 403, /_subrouter/sessions 404, /_subrouter/pool 404, /_subrouter/pool.json 404, / 200, /_subrouter/account-import 404, /_subrouter/first 404, /_subrouter/drain 404, /_subrouter/nothing 404
at the port for its own programs somebody from elsewhere gets no connection: true
read usage: b1 c1
