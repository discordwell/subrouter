  provider renews ckept-here
  provider renews cended-here
  provider renews cweek-here
  provider renews ckept-there
  provider renews cended-there
  provider renews cweek-there
  provider renews held-there
turn p-kept-here claude-opus-5-6 -> 429 rate_limit_error: subrouter: pinned account "kept-here" is inside its owner's holdout: the rest of its week is kept back, and a pinned session is never moved to another account. Its week rolls at DATE 12:30 UTC. Pick another account (sr claude proxy --account) or launch pooled (sr claude proxy). (x-subrouter-reason account_selection)
kept-here: told within a minute: true. Its agent tries again by itself: false
  provider refuses the login of a turn
turn p-ended-here claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"ended-here\" (re-auth it with 'sr claude addr ended-here'), and no other account took this turn" (x-subrouter-account ended-here; x-subrouter-pool local; x-subrouter-reason login_refused)
ended-here: told within a minute: true. Its agent tries again by itself: true
  provider has held-here on hold and does not renew it
turn p-held-here claude-opus-5-6 -> 403 permission_error: subrouter: pinned account "held-here" is unusable: it is restricted by Anthropic (account_on_hold); re-login does not lift that. Pick another account (sr claude proxy --account) or launch pooled (sr claude proxy).
held-here: told within a minute: true. Its agent tries again by itself: false
  provider messages as week-here (model claude-opus-5-6)
turn p-week-here claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after HOURS; x-subrouter-account week-here; x-subrouter-pool local)
week-here: told within a minute: true. Its agent tries again by itself: true
  provider messages as hours-here (model claude-opus-5-6)
turn p-hours-here claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after HOURS; x-subrouter-account hours-here; x-subrouter-pool local)
hours-here: told within a minute: true. Its agent tries again by itself: true
  provider has held-here on hold and does not renew it
  provider refuses to renew cended-here
turn p-ckept-here gpt-5.6-codex -> 403 invalid_request_error: subrouter: pinned account "codex-owner-HASH" is inside its owner's holdout: the rest of its week is kept back, and a pinned session is never moved to another account. Its week rolls at DATE 12:29 UTC. Set SUBROUTER_CODEX_ACCOUNT_ID to another account, or unset it to launch pooled. (x-subrouter-reason account_selection)
ckept-here: told within a minute: true. Its agent tries again by itself: false
  provider refuses the login of a turn
turn p-cended-here gpt-5.6-codex -> 503 "subrouter: codex refused the login of account \"codex-owner-HASH\" (re-add it with 'sr add codex'), and no other account took this turn" (x-subrouter-account codex-owner-HASH; x-subrouter-pool local; x-subrouter-reason login_refused)
cended-here: told within a minute: true. Its agent tries again by itself: true
  provider responses as cweek-here (model gpt-5.6-codex)
turn p-cweek-here gpt-5.6-codex -> 429 usage_limit_reached: The usage limit has been reached (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
cweek-here: told within a minute: true. Its agent tries again by itself: true
turn p-kept-there claude-opus-5-6 -> 429 rate_limit_error: subrouter: pinned account "kept-there" is inside its owner's holdout: the rest of its week is kept back, and a pinned session is never moved to another account. Its week rolls at DATE 12:30 UTC. Pick another account (sr claude proxy --account) or launch pooled (sr claude proxy). (x-subrouter-peer box; x-subrouter-pool remote; x-subrouter-reason account_selection)
kept-there: told within a minute: true. Its agent tries again by itself: false
  provider refuses the login of a turn
  provider refuses the login of a turn
  provider refuses the login of a turn
  provider refuses the login of a turn (and on)
  provider messages as hours-here (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as week-here (model claude-fable-5; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider has held-here on hold and does not renew it
  provider refuses to renew cended-there
  provider refuses the login of a turn
  provider refuses the login of a turn
  provider refuses the login of a turn
  provider refuses the login of a turn (and on)
turn p-ended-there claude-opus-5-6 -> 503 "subrouter: claude refused the login of account \"ended-there\" (re-auth it on the server that holds it (host HOST) with 'sr claude addr ended-there'), and no other account took this turn" (x-subrouter-account ended-there; x-subrouter-peer box; x-subrouter-pool remote; x-subrouter-reason login_refused)
ended-there: told within a minute: false. Its agent tries again by itself: true
  provider messages as held-there (model claude-opus-5-6)
turn p-held-there claude-opus-5-6 -> 200 hello from held-there (x-subrouter-account held-there; x-subrouter-peer box; x-subrouter-pool remote)
held-there: told within a minute: true. Its agent tries again by itself: false
  provider messages as week-there (model claude-opus-5-6)
turn p-week-there claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after HOURS; x-subrouter-account week-there; x-subrouter-peer box; x-subrouter-pool remote)
week-there: told within a minute: true. Its agent tries again by itself: true
  provider messages as hours-there (model claude-opus-5-6)
turn p-hours-there claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after HOURS; x-subrouter-account hours-there; x-subrouter-peer box; x-subrouter-pool remote)
hours-there: told within a minute: true. Its agent tries again by itself: true
read usage: b1 cended-here cended-there ckept-here ckept-there cweek-here cweek-there ended-here ended-there held-here held-there hours-here hours-there kept-here kept-there m1 week-here week-there
