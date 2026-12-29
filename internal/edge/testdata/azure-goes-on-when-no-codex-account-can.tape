  provider renews c1
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
a turn: c1
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
the only Codex account has nothing left: azure
the next turn: azure
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
a new chat: azure
Azure was asked: azure-key made-up.openai.azure.com/openai/v1/responses, azure-key made-up.openai.azure.com/openai/v1/responses, azure-key made-up.openai.azure.com/openai/v1/responses
the account has room again, and Azure has the cache of the first chat: azure
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
a new chat: c1
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
Azure fails at a turn of the second chat: c1
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
and at the next one it is asked no more: c1
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
after a restart the first chat is answered by azure, and the second by c1
25 minutes later the first chat goes on, and is answered by azure
25 minutes later the first chat goes on, and is answered by azure
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
after an hour without a turn it is answered by c1
of the 8 times that Azure was asked, all but the one that failed are booked: 7
  provider renews c2
  provider responses as c2 (model gpt-5.6-codex)
a laptop without a Codex account, and its box has one: c2
the box's has nothing left either. Codex opens a socket, which Azure does not have, and by a 426 it asks again without one:
socket y2 -> refused: 426
it is answered by azure
  provider renews c3
  provider renews c4
  provider responses as c3 (model gpt-5.6-codex; has x-api-key)
a laptop with two accounts, and its box has room again: c3
  provider responses as c3 (model gpt-5.6-codex; has x-api-key)
  provider responses as c2 (model gpt-5.6-codex)
its account says inside a 200 that it has nothing left: c2
  provider responses as c2 (model gpt-5.6-codex)
  provider responses as c4 (model gpt-5.6-codex; has x-api-key)
the two others say so too: azure
read usage: c1 c2 c3 c4
