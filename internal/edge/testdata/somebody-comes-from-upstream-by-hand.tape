upstream's program: 8 of 8 chats are answered, each by the account that it had: true
this program in its place: 8 of 8 chats are answered, each by the account that it had: true
from another machine, the administrator's opened commands, imports, and opens turns, commands, imports now
here, the administrator's opened commands, imports, and opens turns, commands, imports now
its log: WARN config.json is begun with the settings from before taken="shared-import from --account-import-token, memory from GOMEMLIMIT, shared-admin from SUBROUTER_ADMIN_TOKEN_FILE, token from SUBROUTER_PROXY_TOKEN, boxes from codex/servers.json, sessions.json from ~/.subrouter/sessions.json, listen from --addr" gone="--min-new-session-headroom (each new chat goes where most of a week would be lost), SUBROUTER_CODEX_OVERLOAD_FAILOVER (how long a turn waits for a busy provider, and when it goes to another account, is no setting any more)" "to do"="codex/servers.json: team (http://100.64.0.9:31415) served sr codex and sr claude here, and this machine's own daemon does now. It uses that one's accounts too once it has a token there: subrouter token mint <this machine> --role peer, there, and then sr box add team --token-file <file|->; codex/servers.json: office (http://192.168.1.9:31415) is no box yet: boxes.office.address is plain http, and a token goes in the clear to this machine or a Tailscale address alone; use https; codex/servers.json: guests (https://router.example.com) is a tenant's place on somebody's server, and no box. Codex and Claude Code are pointed at it themselves: README, Multi-tenant mode"
$ sr status   [exit 0]
    Settings of this machine:
    From before config.json, codex/servers.json: team (http://100.64.0.9:31415) served sr codex and sr claude here, and this machine's own daemon does now. It uses that one's accounts too once it has a token there: subrouter token mint <this machine> --role peer, there, and then sr box add team --token-file <file|->
    From before config.json, codex/servers.json: office (http://192.168.1.9:31415) is no box yet: boxes.office.address is plain http, and a token goes in the clear to this machine or a Tailscale address alone; use https
    From before config.json, codex/servers.json: guests (https://router.example.com) is a tenant's place on somebody's server, and no box. Codex and Claude Code are pointed at it themselves: README, Multi-tenant mode
$ sr config   [exit 0]
    listen               0.0.0.0:PORT                                           config.json
    token                [secret]                                                config.json
    boxes.team           http://100.64.0.9:31415, admin token, no pin, no token  config.json
    config.json was begun on DATE with the settings from before: shared-import from --account-import-token, memory from GOMEMLIMIT, shared-admin from SUBROUTER_ADMIN_TOKEN_FILE, token from SUBROUTER_PROXY_TOKEN, boxes from codex/servers.json, sessions.json from ~/.subrouter/sessions.json, listen from --addr. These set nothing any more: --min-new-session-headroom (each new chat goes where most of a week would be lost), SUBROUTER_CODEX_OVERLOAD_FAILOVER (how long a turn waits for a busy provider, and when it goes to another account, is no setting any more). All of it stands where it stood, for the build before.
    From before config.json, codex/servers.json: team (http://100.64.0.9:31415) served sr codex and sr claude here, and this machine's own daemon does now. It uses that one's accounts too once it has a token there: subrouter token mint <this machine> --role peer, there, and then sr box add team --token-file <file|->
    From before config.json, codex/servers.json: office (http://192.168.1.9:31415) is no box yet: boxes.office.address is plain http, and a token goes in the clear to this machine or a Tailscale address alone; use https
    From before config.json, codex/servers.json: guests (https://router.example.com) is a tenant's place on somebody's server, and no box. Codex and Claude Code are pointed at it themselves: README, Multi-tenant mode
$ sr doctor   [exit 0]
    ok    settings             config.json was begun on DATE with the settings from before: shared-import from --account-import-token, memory from GOMEMLIMIT, shared-admin from SUBROUTER_ADMIN_TOKEN_FILE, token from SUBROUTER_PROXY_TOKEN, boxes from codex/servers.json, sessions.json from ~/.subrouter/sessions.json, listen from --addr. These set nothing any more: --min-new-session-headroom (each new chat goes where most of a week would be lost), SUBROUTER_CODEX_OVERLOAD_FAILOVER (how long a turn waits for a busy provider, and when it goes to another account, is no setting any more). All of it stands where it stood, for the build before.
    warn  settings             From before config.json, codex/servers.json: team (http://100.64.0.9:31415) served sr codex and sr claude here, and this machine's own daemon does now. It uses that one's accounts too once it has a token there: subrouter token mint <this machine> --role peer, there, and then sr box add team --token-file <file|->
    warn  settings             From before config.json, codex/servers.json: office (http://192.168.1.9:31415) is no box yet: boxes.office.address is plain http, and a token goes in the clear to this machine or a Tailscale address alone; use https
    warn  settings             From before config.json, codex/servers.json: guests (https://router.example.com) is a tenant's place on somebody's server, and no box. Codex and Claude Code are pointed at it themselves: README, Multi-tenant mode
    warn  settings             No command reaches team: at its address it does not answer: dial tcp 100.64.0.9:31415: connect: network is unreachable, and over Tailscale it has no Tailscale address here.
    ok    Claude settings      $HOME/.claude/settings.json: absent, so no socket recipe
its second start: 8 of 8 chats are answered, each by the account that it had: true
which takes nothing over again: true
no login was renewed meanwhile: true
upstream's program again: 8 of 8 chats are answered, each by the account that it had: true
and each token opens there what it did: true
read usage: a1 a2 c1 c2
