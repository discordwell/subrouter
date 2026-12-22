  provider renews joann
  provider messages as harbor (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from harbor (x-subrouter-account harbor; x-subrouter-pool local)
  provider responses as joann (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from joann (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
sr codex remove ann@example.com: , no account is named "ann@example.com"; did you mean joann@example.com? nothing was removed
sr remove ann@example.com: , no account is named "ann@example.com"; did you mean joann@example.com? nothing was removed
sr remove ann: , no account is named "ann"; did you mean joann@example.com? nothing was removed
sr claude remove arbor: , no Claude profile is named "arbor"; did you mean harbor? nothing was removed
sr claude remove harbo: , no Claude profile is named "harbo"; did you mean harbor? nothing was removed
sr claude rename arbor lantern: , no local Claude profile named "arbor"
sr claude move arbor --cancel: , no local Claude profile named "arbor"
  provider messages as harbor (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from harbor (x-subrouter-account harbor; x-subrouter-pool local)
  provider responses as joann (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from joann (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
sr status says, <nil>:
Codex · Plus ($20) · % left         
Account            Week    5h  Rolls
─────────────────  ────  ────  ─────
joann@example.com   60%  100%  3d8h 

Claude · Max 20x ($200) · % left          
Account  Week  Fable    5h  Rolls   Status
───────  ────  ─────  ────  ──────  ──────
harbor    70%   100%  100%  20h29m  active

Total: 1 Codex, 1 Claude profile (2 accounts)
read usage: harbor joann
