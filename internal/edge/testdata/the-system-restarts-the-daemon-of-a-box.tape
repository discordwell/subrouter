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
tunnel-cla-0: answered within two minutes and a half on b1: true
tunnel-cla-1: answered within two minutes and a half on b1: true
tunnel-gpt-0: ITS AGENT GAVE UP within a minute: true
tunnel-gpt-1: ITS AGENT GAVE UP within a minute: true
mac-cla-0: answered within two minutes and a half on b1: true
mac-cla-1: answered within two minutes and a half on b1: true
mac-gpt-0: answered within two minutes and a half on bx: true
mac-gpt-1: answered within two minutes and a half on bx: true
two-cla-0: answered within two minutes and a half on b1: true
two-cla-1: answered within two minutes and a half on b1: true
two-gpt-0: answered within two minutes and a half on bx: true
two-gpt-1: answered within two minutes and a half on bx: true
the box was away until its last answer was through, for 107 seconds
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
