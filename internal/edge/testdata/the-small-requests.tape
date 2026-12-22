  provider renews c1
  provider models as a1
GET /v1/models -> 200 JSON
  provider models as c1
GET /v1/models?client_version=0.99.0 -> 200 JSON
GET /api/oauth/profile -> 200 JSON
  provider policy_limits as a1
GET /api/claude_code/policy_limits -> 200 JSON
  provider hello as a1
HEAD /api/hello -> 200 ""
  provider count_tokens as a1 (model claude-opus-5-6)
POST /v1/messages/count_tokens -> 200 JSON
  provider api.anthropic.com/v1/nothing as a1
GET /v1/nothing -> 404 JSON
read profile: a1
read usage: a1 c1
