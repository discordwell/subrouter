  provider renews bx
  provider renews cx
  provider messages as b1 (model claude-opus-5-6)
turn tunnel-cla-0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn tunnel-cla-1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
  provider responses as bx (model gpt-5.6-codex)
turn tunnel-gpt-0 gpt-5.6-codex -> 200 hello from bx (x-subrouter-pool local)
  provider responses as bx (model gpt-5.6-codex)
turn tunnel-gpt-1 gpt-5.6-codex -> 200 hello from bx (x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn mac-cla-0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn mac-cla-1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn mac-gpt-0 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn mac-gpt-1 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn two-cla-0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn two-cla-1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn two-gpt-0 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn two-gpt-1 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
the system stops the daemon of a box in the middle of an answer that takes 110 seconds, and starts it when that is through
tunnel-cla-0: answered after 110 seconds, on b1
tunnel-cla-1: answered after 127 seconds, on b1
tunnel-gpt-0: ITS AGENT GAVE UP after 37 seconds, on 
tunnel-gpt-1: ITS AGENT GAVE UP after 37 seconds, on 
mac-cla-0: answered after 96 seconds, on b1
mac-cla-1: answered after 91 seconds, on b1
mac-gpt-0: answered after 86 seconds, on bx
mac-gpt-1: answered after 81 seconds, on bx
two-cla-0: answered after 104 seconds, on b1
two-cla-1: answered after 99 seconds, on b1
two-gpt-0: answered after 94 seconds, on bx
two-gpt-1: answered after 89 seconds, on bx
the box was away for 107 seconds
  provider messages as b1 (model claude-opus-5-6)
turn tunnel-cla-0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn tunnel-cla-1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-pool local)
  provider responses as bx (model gpt-5.6-codex)
turn tunnel-gpt-0 gpt-5.6-codex -> 200 hello from bx (x-subrouter-pool local)
  provider responses as bx (model gpt-5.6-codex)
turn tunnel-gpt-1 gpt-5.6-codex -> 200 hello from bx (x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn mac-cla-0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn mac-cla-1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn mac-gpt-0 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn mac-gpt-1 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn two-cla-0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn two-cla-1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn two-gpt-0 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn two-gpt-1 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
read usage: b1 bx c1 cx m1
