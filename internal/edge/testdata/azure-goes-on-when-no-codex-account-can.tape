  provider renews c1
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
a turn: c1
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
  a turn costs money with azure-key
the only Codex account has nothing left: azure
  a turn costs money with azure-key
the next turn: azure
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
  a turn costs money with azure-key
a new chat: azure
Azure was asked: azure-key made-up.openai.azure.com/openai/v1/responses, azure-key made-up.openai.azure.com/openai/v1/responses, azure-key made-up.openai.azure.com/openai/v1/responses
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
  a turn costs money with azure-key
Azure fails at a turn of the second chat: azure
  a turn costs money with azure-key
and at the next one it is asked again, since nobody else is there: azure
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
  a turn costs money with azure-key
  a turn costs money with azure-key
after a restart the first chat is answered by azure, and the second by azure
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
the account has room again: the first chat is answered by c1, the second by c1, and a new one by c1
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
nobody gets through to OpenAI for two minutes, which says nothing of its plans, and the turn waits: c1
Codex begins the first chat anew, on a socket, which cannot read what Azure has sealed:
socket x1 -> refused: 426
and an hour later, when nothing of it is at Azure any more:
  provider opens a socket as c1
socket x1 opens
  provider socket turn as c1
of the 8 times that Azure was asked, all but the one that failed are booked: 7
  provider renews c2
  provider responses as c2 (model gpt-5.6-codex)
a laptop without a Codex account, and its box has one: c2
the box's has nothing left either. Codex opens a socket, which Azure does not have, and by a 426 it asks again without one:
socket y2 -> refused: 426
  a turn costs money with azure-key
it is answered by azure
  provider responses as c2 (model gpt-5.6-codex)
the box's has room again, and the chat is answered by c2
  provider renews c3
  provider renews c4
  provider responses as c3 (model gpt-5.6-codex; has x-api-key)
a laptop with two accounts, and its box has one: c3
  provider responses as c3 (model gpt-5.6-codex; has x-api-key)
  provider responses as c2 (model gpt-5.6-codex)
its account says inside a 200 that it has nothing left: c2
  provider responses as c2 (model gpt-5.6-codex)
  provider responses as c4 (model gpt-5.6-codex; has x-api-key)
  a turn costs money with azure-key
the two others say so too: azure
read usage: c1 c2 c3 c4
