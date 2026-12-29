  provider renews bx
  provider renews by
  provider renews cx
  provider messages as b1 (model claude-opus-5-6)
turn mac-cla claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn mac-gpt gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn two-cla claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn two-gpt gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn tunnel-0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
  provider responses as bx (model gpt-5.6-codex)
turn tunnel-1 gpt-5.6-codex -> 200 hello from bx (x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn tunnel-2 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn tunnel-3 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
  provider messages as b1 (model claude-fable-5-2)
turn tunnel-4 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-pool local)
  provider responses as bx (model gpt-5.6-codex)
turn tunnel-5 gpt-5.6-codex -> 200 hello from bx (x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn tunnel-6 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
  provider messages as b2 (model claude-opus-5-6)
turn full claude-opus-5-6 -> 200 hello from b2 (x-subrouter-account b2; x-subrouter-peer one; x-subrouter-pool remote)
each chat has been answered on the box, and a claim ended a minute ago: 1 reset used
the box was away for 90 seconds
late-cla: answered within three minutes
late-gpt: answered within three minutes
long-cla: answered within three minutes
long-gpt: answered within three minutes
mac-cla: answered within three minutes
mac-gpt: answered within three minutes
tunnel-0: answered within three minutes
tunnel-1: answered within three minutes
tunnel-2: answered within three minutes
tunnel-3: answered within three minutes
tunnel-4: answered within three minutes
tunnel-5: answered at once
tunnel-6: answered within three minutes
two-cla: answered within three minutes
two-gpt: answered within three minutes
no Claude account has room, and only the reset of b2 helps
the chat that lives there: answered by b2 at once, with 2 resets used
a new chat: answered by b2 at once, with 2 resets used
  provider messages as m1 (model any Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
almost three hours later: mac-cla on b1, mac-gpt on bx, tunnel-0 on b1, tunnel-1 on bx, tunnel-2 on b1, tunnel-3 on b1, tunnel-4 on b1, tunnel-5 on bx, tunnel-6 on b1, two-cla on b1, two-gpt on bx. 2 resets of b2 used
b1: its login works: true
b2: its login works: true
bx: its login works: true
by: its login works: true
read profile: b2
read usage: b1 b2 bx by c1 cx m1
