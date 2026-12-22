  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
its box refuses connections for 70 seconds, and Claude Code counts the tokens of the chat
  provider count_tokens as m1 (model claude-opus-5-6; changed messages)
POST /v1/messages/count_tokens -> 200 JSON
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
read usage: b1 c1 m1
