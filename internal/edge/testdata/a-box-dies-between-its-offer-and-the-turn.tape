  provider renews mg
  provider renews bg
  provider messages as b1 (model claude-opus-5-6)
turn before claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn claude-opus-5-Ns claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
the box is away for Ns just after its offer: a new chat of claude-opus-5-6 began on m1, the last try within 90 seconds true
  provider responses as bg (model gpt-5.6-codex)
turn gpt-5.6-codex20s gpt-5.6-codex -> 200 hello from bg (x-subrouter-account codex-owner-HASH; x-subrouter-peer box; x-subrouter-pool remote)
the box is away for Ns just after its offer: a new chat of gpt-5.6-codex began on bg, the last try within 90 seconds true
  provider messages as m1 (model claude-opus-5-6)
turn claude-opus-5-610m0s claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
the box is away for 10m0s just after its offer: a new chat of claude-opus-5-6 began on m1, the last try within 90 seconds true
  provider responses as mg (model gpt-5.6-codex)
  provider responses as mg (model gpt-5.6-codex)
  provider responses as mg (model gpt-5.6-codex)
  provider responses as mg (model gpt-5.6-codex) (and on)
turn gpt-5.6-codex10m0s gpt-5.6-codex -> 429 usage_limit_reached: The usage limit has been reached (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider responses as mg (model gpt-5.6-codex)
  provider responses as mg (model gpt-5.6-codex)
  provider responses as mg (model gpt-5.6-codex)
  provider responses as mg (model gpt-5.6-codex) (and on)
  provider responses as bg (model gpt-5.6-codex)
turn gpt-5.6-codex10m0s gpt-5.6-codex -> 200 hello from bg (x-subrouter-account codex-owner-HASH; x-subrouter-peer box; x-subrouter-pool remote)
the box is away for 10m0s just after its offer: a new chat of gpt-5.6-codex began on bg, the last try within 90 seconds false
read usage: b1 bg m1 mg
