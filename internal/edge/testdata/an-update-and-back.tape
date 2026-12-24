  provider renews mx
  provider renews bx
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
box one is updated. The copy of the list of profiles, which only the newer version writes, was there: true, is there: true
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
mac: 1 resets claimed, the ended login serves by no login, a revoked token gets it has none
one: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
two: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
  provider renews bx
  provider renews b1
  provider renews c1
  provider renews m1
  provider renews mx
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
box two is updated. The copy of the list of profiles, which only the newer version writes, was there: true, is there: true
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
mac: 1 resets claimed, the ended login serves by no login, a revoked token gets it has none
one: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
two: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
the laptop is updated. The copy of the list of profiles, which only the newer version writes, was there: true, is there: true
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
mac: 1 resets claimed, the ended login serves by no login, a revoked token gets it has none
one: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
two: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
box one stops: nothing was written
In the way:
  SUBROUTER_PROXY_TOKEN: programs on this machine get turns only with it, and with config.json they would get them with nothing. First take it out of the service, if they may, or put the same secret into cloud.json as localProxyToken: then it becomes the token of this machine
SETTING              VALUE            FROM
listen               DAEMON  --addr
public_listen        0.0.0.0:8443     --public-addr
public_admin         false            default
token                [secret]         cloud.json
tailscale_access     -                default
claude_socket        -                default
identity             -                default
claim_resets         true             SUBROUTER_AUTO_RESET
start_codex_weeks    true             default
memory               -                default
turns                6                admission.json
claude_code_version  -                default
log_level            info             default
accounts.spent-one   turns 4          admission.json

What changes with it:
  SUBROUTER_PROXY_TOKEN: a shared token opens nothing any more. Each caller from elsewhere needs its own (subrouter token mint)

Written to $HOME/.subrouter/config.json. The places from before are as they were, and the daemon runs as it did. It counts after `subrouter daemon restart`, or with the next deploy.
To go back, run the build from before, which does not know the file: what was changed in it since then, a box, a token, a limit, does not count there. Or move config.json and config.last-good.json away, both, and start a new worker the same way.
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
box one imports its settings. The copy of the list of profiles, which only the newer version writes, was there: true, is there: true
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
mac: 1 resets claimed, the ended login serves by no login, a revoked token gets it has none
one: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
  provider refuses to renew ended-two
two: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
  provider renews signed-two
  provider renews spent-two
  provider renews bx
  provider renews b1
  provider renews c1
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider renews m1
  provider renews mx
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
SETTING              VALUE                                   FROM
listen               DAEMON                         --addr
public_listen        -                                       default
public_admin         false                                   default
token                -                                       default
tailscale_access     -                                       default
claude_socket        -                                       default
identity             -                                       default
claim_resets         true                                    SUBROUTER_AUTO_RESET
start_codex_weeks    true                                    default
memory               -                                       default
turns                6                                       admission.json
claude_code_version  -                                       default
log_level            info                                    default
accounts.spent-mac   turns 4                                 admission.json
boxes.one            https://198.51.100.2:8443, admin token  peers.json, servers.json
boxes.two            https://198.51.100.3:8443, admin token  peers.json, servers.json

Written to $HOME/.subrouter/config.json. The places from before are as they were, and the daemon runs as it did. It counts after `subrouter daemon restart`, or with the next deploy.
To go back, run the build from before, which does not know the file: what was changed in it since then, a box, a token, a limit, does not count there. Or move config.json and config.last-good.json away, both, and start a new worker the same way.
the laptop imports its settings. The copy of the list of profiles, which only the newer version writes, was there: true, is there: true
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
mac: 1 resets claimed, the ended login serves by no login, a revoked token gets it has none
one: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
two: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
the laptop goes back. The copy of the list of profiles, which only the newer version writes, was there: true, is there: true
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
mac: 1 resets claimed, the ended login serves by no login, a revoked token gets it has none
one: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
two: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
box one goes back. The copy of the list of profiles, which only the newer version writes, was there: true, is there: true
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
mac: 1 resets claimed, the ended login serves by no login, a revoked token gets it has none
one: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
two: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider renews c1
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider renews bx
  provider renews b1
  provider renews mx
  provider renews m1
the laptop is updated again. The copy of the list of profiles, which only the newer version writes, was there: true, is there: true
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as b1 (model claude-opus-5-6)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
mac: 1 resets claimed, the ended login serves by no login, a revoked token gets it has none
one: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
two: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider renews signed-one
  provider renews spent-one
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-mac (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as spent-one (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
box one is updated again. The copy of the list of profiles, which only the newer version writes, was there: true, is there: true
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as spent-two (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as b1 (model claude-opus-5-6)
turn s0 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-fable-5-2)
turn s1 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider responses as bx (model gpt-5.6-codex)
turn s2 gpt-5.6-codex -> 200 hello from bx (x-subrouter-account codex-owner-HASH; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-haiku-5)
turn s3 claude-haiku-5 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as b1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
  provider messages as m1 (model claude-opus-5-6)
turn home claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
mac: 1 resets claimed, the ended login serves by no login, a revoked token gets it has none
one: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
two: 1 resets claimed, the ended login serves by no login, a revoked token gets 401
  provider messages as m1 (model claude-opus-5-6; changed messages)
m1 goes by the new login
  provider responses as mx (model gpt-5.6-codex; changed input; changed instructions; changed model; changed store; without max_tokens; without messages)
mx goes by the new login
  provider messages as b1 (model claude-opus-5-6; changed messages)
b1 goes by the new login
  provider responses as bx (model gpt-5.6-codex; changed input; changed instructions; changed model; changed store; without max_tokens; without messages)
bx goes by the new login
  provider messages as c1 (model claude-opus-5-6; changed messages)
c1 goes by the new login
read profile: spent-mac spent-one spent-two
read usage: b1 bx c1 crowded-mac crowded-one crowded-two ended-mac ended-one ended-two gone-mac gone-one gone-two m1 mx signed-mac signed-one signed-two spent-mac spent-one spent-two
