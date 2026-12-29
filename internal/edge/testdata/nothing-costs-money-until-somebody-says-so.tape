  provider renews c1
sr status: Set up here and not used, since it costs money by use: Azure, the key for Fable, an API key of OpenAI, an API key of Anthropic. `subrouter config set pay_when_plans_are_spent on` has turns go there once no plan and no credit has room, and `off` in place of `on` ends this line.
the log: 2 line
  provider responses as c1 (model gpt-5.6-codex; has x-api-key)
  a turn of Codex: 429 "{\"error\":{\"message\":\"The usage limit has been reached\",\"resets_in_seconds\":289799,\"type\":\"usage_limit_reached\"},\"type\":\"error\"}\n"
  one of Claude Code: 503 "no non-exhausted claude accounts available; next account frees up in 3d8h (retry after Ns); set up here and not used, since it costs money by use: an API key of Anth"
  one of Fable: 503 "no non-exhausted claude accounts available; next account frees up in 3d8h (retry after Ns); set up here and not used, since it costs money by use: the key for Fable,"
  one of OpenRouter, for which a key is the only way: sk-or-own
  a turn costs money with sk-own
turn x2 gpt-5.6-codex -> 200 hello from sk-own (x-subrouter-account apikey:sk-own; x-subrouter-pool local)
he said: sr config set pay_when_plans_are_spent on
  a turn costs money with sk-own
  a turn of Codex: sk-own
  a turn costs money with sk-ant-own
  one of Claude Code: sk-ant-own
  a turn costs money with fable-key
  one of Fable: fable-key
  one of OpenRouter, for which a key is the only way: sk-or-own
  a turn costs money with sk-ant-own
turn y3 claude-opus-5-6 -> 200 hello from sk-ant-own (x-subrouter-account claude:sk-ant-own; x-subrouter-pool local)
both plans have room again
  provider responses as c1 (model gpt-5.6-codex; changed input; changed model; without max_tokens; without messages; has x-api-key)
  a turn of Codex: c1
  provider messages as a1 (model claude-opus-5-6; changed messages; without max_tokens)
  one of Claude Code: a1
  provider messages as a1 (model any Fable; changed messages; changed model; without max_tokens)
  one of Fable: a1
  one of OpenRouter, for which a key is the only way: sk-or-own
  provider messages as a1 (model claude-opus-5-6)
turn y3 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
off, and sr status says nothing of it: true
read usage: a1 c1
