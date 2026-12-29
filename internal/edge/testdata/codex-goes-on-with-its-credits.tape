  provider renews c1
  provider renews c2
  provider renews b1
  provider responses as c1 (model gpt-5.6-codex)
turn x gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
both accounts here are past their plans and have credits, and the box has a plan:
  provider responses as b1 (model gpt-5.6-codex)
turn x gpt-5.6-codex -> 200 hello from b1 (x-subrouter-account codex-owner-HASH; x-subrouter-peer box; x-subrouter-pool remote)
  provider responses as b1 (model gpt-5.6-codex)
turn y gpt-5.6-codex -> 200 hello from b1 (x-subrouter-account codex-owner-HASH; x-subrouter-peer box; x-subrouter-pool remote)
so is the box's, which has none:
  provider responses as b1 (model gpt-5.6-codex)
  provider responses as c1 (model gpt-5.6-codex)
turn x gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as b1 (model gpt-5.6-codex)
  provider responses as c1 (model gpt-5.6-codex)
turn y gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
sr status: c2@example.com ... on credits
sr status: c1@example.com ... on credits
six chats at once spread over them: map[c1:2 c2:4]
each goes on where its cache is, until the credits of c1 are used up:
  provider responses as c1 (model gpt-5.6-codex)
turn x gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
turn y gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
turn x gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
  provider responses as c2 (model gpt-5.6-codex)
turn y gpt-5.6-codex -> 200 hello from c2 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c2 (model gpt-5.6-codex)
turn x gpt-5.6-codex -> 200 hello from c2 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as c2 (model gpt-5.6-codex)
turn y gpt-5.6-codex -> 200 hello from c2 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
the box has a plan again:
  provider responses as b1 (model gpt-5.6-codex)
turn x gpt-5.6-codex -> 200 hello from b1 (x-subrouter-account codex-owner-HASH; x-subrouter-peer box; x-subrouter-pool remote)
  provider responses as b1 (model gpt-5.6-codex)
turn y gpt-5.6-codex -> 200 hello from b1 (x-subrouter-account codex-owner-HASH; x-subrouter-peer box; x-subrouter-pool remote)
nobody has a plan or a credit:
  provider responses as b1 (model gpt-5.6-codex)
  provider responses as c1 (model gpt-5.6-codex)
  a turn costs money with azure-key
turn x gpt-5.6-codex -> 200 hello from azure (x-subrouter-pool local)
the log of mac: the first answer on credits:" account=codex-owner-HASH way=https status=200 code="" limit="" headers="Content-Type Date"
the log of mac: the first answer on credits:" account=codex-owner-HASH way=https status=429 code=usage_limit_reached limit="" headers="Content-Length Content-Type Date"
read usage: b1 c1 c2
