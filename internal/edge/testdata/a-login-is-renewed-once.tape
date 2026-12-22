  provider renews c1
ten turns on each met a login that had run out: Claude's was renewed 1 times, Codex's 1
  provider messages as a1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider responses as c1 (model gpt-5.6-codex)
turn x0 gpt-5.6-codex -> 200 hello from c1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
after a restart both are good, renewed 1 and 1 times
sr status asked at the same moment as two turns: renewed 1 and 1 times
read usage: a1 c1
