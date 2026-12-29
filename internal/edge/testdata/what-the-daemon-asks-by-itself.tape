what it sends, and in whose name
  User-Agent: Go-http-client/1.1 | Accept: application/json | Accept-Encoding: gzip
      GET auth.x.ai/.well-known/openid-configuration
  User-Agent: Go-http-client/1.1 | Accept: application/json | Authorization | Accept-Encoding: gzip
      GET api.kimi.com/coding/v1/usages
  User-Agent: Go-http-client/1.1 | Authorization | Accept-Encoding: gzip
      GET api.deepseek.com/models
      GET api.fireworks.ai/inference/v1/models
      GET api.kimi.com/coding/v1/models
      GET api.together.ai/v1/models
      GET api.x.ai/v1/models
      GET api.z.ai/api/coding/paas/v4/models
      GET coding-intl.dashscope.aliyuncs.com/v1/models
      GET opencode.ai/zen/v1/models
      GET openrouter.ai/api/v1/key
      GET token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1/models
  User-Agent: Go-http-client/1.1 | Authorization | Chatgpt-Account-Id | Accept-Encoding: gzip
      GET chatgpt.com/backend-api/wham/usage
  User-Agent: Go-http-client/1.1 | Content-Length | Accept: application/json | Content-Type: application/x-www-form-urlencoded | Accept-Encoding: gzip
    client_id=ID&grant_type=refresh_token&refresh_token=...
      POST auth.x.ai/token
  User-Agent: Go-http-client/1.1 | Content-Length | Accept: application/json | Content-Type: application/x-www-form-urlencoded | X-Msh-Device-Id | X-Msh-Device-Model | X-Msh-Device-Name | X-Msh-Os-Version | X-Msh-Platform: kimi_cli | X-Msh-Version: subrouter | Accept-Encoding: gzip
    client_id=ID&grant_type=refresh_token&refresh_token=...
      POST auth.kimi.com/api/oauth/token
  User-Agent: Go-http-client/1.1 | Content-Length | Accept: text/event-stream | Authorization | Chatgpt-Account-Id | Content-Type: application/json | Originator: codex_exec | Session-Id: ID | Thread-Id: ID | Accept-Encoding: gzip
    {"model":"gpt-6.2-sol","stream":true,"store":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Reply with one word: ok"}]}],"reasoning":{"effort":"low"},"text":{"verbosity":"low"}}
      POST chatgpt.com/backend-api/codex/responses, asks gpt-6.2-sol
  User-Agent: Go-http-client/1.1 | Content-Length | Anthropic-Beta: oauth-2025.04.20 | Content-Type: application/json | Accept-Encoding: gzip
    {"client_id":"ID","grant_type":"refresh_token","refresh_token":"..."}
      POST platform.claude.com/v1/oauth/token
  User-Agent: Go-http-client/1.1 | Content-Length | Content-Type: application/json | Accept-Encoding: gzip
    {"client_id":"app_EMoamEEZ73f0CkXaXp7hrann","grant_type":"refresh_token","refresh_token":"..."}
      POST auth.openai.com/oauth/token
  User-Agent: claude-cli/2.1.199 (external, cli) | Content-Length | Anthropic-Beta: claude-code-20250219,oauth-2025.04.20 | Anthropic-Version: 2023.06.01 | Authorization | Content-Type: application/json | X-App: cli | Accept-Encoding: gzip
    {"model":"any Fable","max_tokens":1,"system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."}],"messages":[{"role":"user","content":"."}]}
      POST api.anthropic.com/v1/messages, asks any Fable
  User-Agent: claude-cli/2.1.284 (external, cli) | Accept: application/json, text/plain, */* | Anthropic-Beta: oauth-2025.04.20 | Authorization | Content-Type: application/json | Accept-Encoding: gzip
      GET api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1
  User-Agent: claude-cli/2.1.284 (external, cli) | Accept: application/json, text/plain, */* | Authorization | Cache-Control: no-cache | Content-Type: application/json | Accept-Encoding: gzip
      GET api.anthropic.com/api/oauth/profile
  User-Agent: claude-cli/2.1.284 (external, cli) | Anthropic-Beta: oauth-2025.04.20 | Authorization | Content-Type: application/json | Accept-Encoding: gzip
      GET api.anthropic.com/api/oauth/usage?cedar_ember=1
  User-Agent: claude-cli/2.1.284 (external, cli) | Content-Length | Accept: application/json, text/plain, */* | Anthropic-Beta: oauth-2025.04.20 | Authorization | Content-Type: application/json | Accept-Encoding: gzip
    {"program":"cedar_ember","grant_id":"...","request_id":"..."}
      POST api.anthropic.com/api/organizations/org-c-reset-0001/reset_rate_limits
  User-Agent: codex_cli_rs/0.0.0 | Accept: application/json | Authorization | Chatgpt-Account-Id | Oai-Client-Id: codex | Oai-Language: en-US | Accept-Encoding: gzip
      GET chatgpt.com/backend-api/wham/rate-limit-reset-credits
  User-Agent: codex_cli_rs/0.0.0 | Content-Length | Accept: application/json | Authorization | Chatgpt-Account-Id | Content-Type: application/json | Oai-Client-Id: codex | Oai-Language: en-US | Accept-Encoding: gzip
    {"credit_id":"...","redeem_request_id":"..."}
      POST chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume
  nothing is asked
      a connection to api.anthropic.com
how often: in an hour in which chats work | a night of eight hours | a quarter of an hour in which somebody looks | half an hour with three starts, once Anthropic refuses the two newest versions of Fable | half an hour in which the two machines know each other | ten minutes in which one is silent
Claude, a plan
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1: every 3 min | 48 | every 2 min | 6 | every 5 min | 2
  POST platform.claude.com/v1/oauth/token: 0 | 1 | 0 | 0 | 0 | 0
Claude, a saved reset ends in the night
  GET api.anthropic.com/api/oauth/profile: 0 | 1 | 0 | 0 | 0 | 0
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1: every 3 min | 49 | every 2 min | 6 | every 5 min | 2
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1: 0 | 2 | 0 | 0 | 0 | 0
  POST api.anthropic.com/api/organizations/org-c-reset-0001/reset_rate_limits: 0 | 1 | 0 | 0 | 0 | 0
  POST platform.claude.com/v1/oauth/token: 0 | 1 | 0 | 0 | 0 | 0
Claude, a token that is good for a year
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1: every 3 min | 48 | every 2 min | 5 | every 5 min | 2
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1: 0 | 0 | every 15 min | 0 | every 30 min | 0
  POST api.anthropic.com/v1/messages, asks any Fable: every 3 min | 48 | every 2 min | 5 | every 5 min | 2
Claude, its login has ended
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1: every 2 min | 23 | 0 | 0 | 0 | 0
  POST api.anthropic.com/v1/messages, asks any Fable: every 2 min | 23 | 0 | 0 | 0 | 0
  POST platform.claude.com/v1/oauth/token: 0 | 1 | 0 | 0 | 0 | 0
Claude, its organization is barred
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1: 1 | 0 | 0 | 0 | 0 | 0
  POST api.anthropic.com/v1/messages, asks any Fable: 1 | 0 | 0 | 0 | 0 | 0
Claude, its usage page fails
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1: every 3 min | 48 | every 2 min | 5 | every 5 min | 2
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1: 0 | 0 | every 15 min | 0 | every 30 min | 0
  POST api.anthropic.com/v1/messages, asks any Fable: every 3 min | 48 | every 2 min | 5 | every 5 min | 2
  POST platform.claude.com/v1/oauth/token: 0 | 1 | 0 | 0 | 0 | 0
Claude, its usage page names no limit of Fable
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1: every 3 min | 48 | every 2 min | 6 | every 5 min | 2
  POST api.anthropic.com/v1/messages, asks any Fable: every 3 min | 48 | every 2 min | 6 | every 5 min | 2
  POST platform.claude.com/v1/oauth/token: 0 | 1 | 0 | 0 | 0 | 0
Claude, its usage page puts everybody off with a 429
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1: every 5 min | 48 | every 10 min | 4 | every 5 min | 2
  POST platform.claude.com/v1/oauth/token: 0 | 1 | 0 | 0 | 0 | 0
Claude, its week is used up until tomorrow
  GET api.anthropic.com/api/oauth/usage?cedar_ember=1: 0 | 24 | every 2 min | 0 | every 5 min | 2
  POST api.anthropic.com/v1/messages, asks any Fable: every 15 min | 12 | 0 | 3 | every 15 min | 0
  POST platform.claude.com/v1/oauth/token: 0 | 1 | 0 | 0 | 0 | 0
Codex, a credit ends in the night
  GET chatgpt.com/backend-api/wham/rate-limit-reset-credits: 1 | 4 | 0 | 0 | 0 | 0
  GET chatgpt.com/backend-api/wham/usage: every 3 min | 49 | every 2 min | 3 | every 5 min | 1
  POST chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume: 0 | 1 | 0 | 0 | 0 | 0
Codex, a plan
  GET chatgpt.com/backend-api/wham/usage: every 3 min | 48 | every 2 min | 3 | every 5 min | 1
  POST auth.openai.com/oauth/token: 0 | 1 | 0 | 0 | 0 | 0
Codex, it holds a credit
  GET chatgpt.com/backend-api/wham/rate-limit-reset-credits: 1 | 8 | 0 | 3 | 0 | 0
  GET chatgpt.com/backend-api/wham/usage: every 3 min | 48 | every 2 min | 3 | every 5 min | 1
Codex, its login has ended
  GET chatgpt.com/backend-api/wham/usage: 1 | 4 | 0 | 0 | 0 | 0
  POST auth.openai.com/oauth/token: 1 | 0 | 0 | 0 | 0 | 0
Codex, its week begins with its first turn
  GET chatgpt.com/backend-api/wham/usage: every 3 min | 48 | every 2 min | 3 | every 5 min | 1
  POST chatgpt.com/backend-api/codex/responses, asks gpt-6.2-sol: 0 | 1 | 0 | 0 | 0 | 0
Codex, its week is used up until tomorrow
  GET chatgpt.com/backend-api/wham/usage: 0 | 24 | every 2 min | 0 | every 5 min | 0
Codex, its week is used up until tomorrow, and it keeps a credit
  GET chatgpt.com/backend-api/wham/rate-limit-reset-credits: every 10 min | 48 | every 15 min | 3 | every 10 min | 1
  GET chatgpt.com/backend-api/wham/usage: 0 | 24 | every 2 min | 0 | every 5 min | 0
a key of deepseek
  GET api.deepseek.com/models: 0 | 0 | every 0.5 min | 0 | every 5 min | 0
a key of fireworks
  GET api.fireworks.ai/inference/v1/models: 0 | 0 | every 0.5 min | 0 | every 5 min | 0
a key of grok
  GET api.x.ai/v1/models: 0 | 0 | every 0.5 min | 0 | every 5 min | 0
a key of kimi
  GET api.kimi.com/coding/v1/models: 0 | 0 | every 0.5 min | 0 | every 5 min | 0
  GET api.kimi.com/coding/v1/usages: 0 | 0 | every 0.5 min | 0 | every 5 min | 0
a key of opencode-zen
  GET opencode.ai/zen/v1/models: 0 | 0 | every 0.5 min | 0 | every 5 min | 0
a key of openrouter
  GET openrouter.ai/api/v1/key: 0 | 0 | every 0.5 min | 0 | every 5 min | 0
a key of qwen
  GET coding-intl.dashscope.aliyuncs.com/v1/models: 0 | 0 | every 0.5 min | 0 | every 5 min | 0
a key of qwen-token
  GET token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1/models: 0 | 0 | every 0.5 min | 0 | every 5 min | 0
a key of together
  GET api.together.ai/v1/models: 0 | 0 | every 0.5 min | 0 | every 5 min | 0
a key of zai
  GET api.z.ai/api/coding/paas/v4/models: 0 | 0 | every 0.5 min | 0 | every 5 min | 0
a login of Kimi or Grok
  GET api.kimi.com/coding/v1/usages: every 3 min | 0 | every 0.5 min | 0 | every 5 min | 0
  GET auth.x.ai/.well-known/openid-configuration: 0 | 0 | 0 | 0 | every 30 min | 0
  POST auth.kimi.com/api/oauth/token: every 15 min | 0 | every 10 min | 0 | every 10 min | 0
  POST auth.x.ai/token: 1 | 0 | every 15 min | 0 | every 30 min | 0
no account
  a connection to api.anthropic.com: 0 | 0 | 0 | 0 | 0 | 10
