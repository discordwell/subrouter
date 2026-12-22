  provider renews copper
you use another account in ~/.codex, and run sr import
Imported account: yours@example.com
yours@example.com is your own Codex login (~/.codex), so the pool does not serve it. To give the pool its own login for it: subrouter codex add yours@example.com
  provider renews copper
  provider responses as copper (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from copper (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
your own Codex renews its login
  provider renews copper
  provider responses as copper (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from copper (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
your own Codex renews its login
  provider renews copper
  provider responses as copper (model gpt-5.6-codex)
turn x1 gpt-5.6-codex -> 200 hello from copper (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
your own Codex renews its login
you hand copper to your own Codex
Switched to copper@example.com
copper@example.com is now your own Codex login (~/.codex), so the pool no longer serves it. To give the pool its own login for it: subrouter codex add copper@example.com
Restart any running Codex sessions to use the new account.
turn x1 gpt-5.6-codex -> 503 "subrouter: codex refused the login of account \"codex-owner-HASH\" (re-add it with 'sr add codex') and of account \"codex-owner-HASH\" (re-add it with 'sr add codex'), and no other acc" (x-subrouter-reason login_refused)
your own Codex renews its login
turn x1 gpt-5.6-codex -> 503 "subrouter: codex refused the login of account \"codex-owner-HASH\" (re-add it with 'sr add codex') and of account \"codex-owner-HASH\" (re-add it with 'sr add codex'), and no other acc" (x-subrouter-reason login_refused)
your own Codex renews its login
turn x1 gpt-5.6-codex -> 503 "subrouter: codex refused the login of account \"codex-owner-HASH\" (re-add it with 'sr add codex') and of account \"codex-owner-HASH\" (re-add it with 'sr add codex'), and no other acc" (x-subrouter-reason login_refused)
your own Codex renews its login
  provider gets a refresh token of copper for the second time, and ends its login
  provider renews yours
sr status says, <nil>:
Codex · Plus ($20) · % left                                
Account             Week    5h  Rolls  Resets   Status     
──────────────────  ────  ────  ─────  ───────  ───────────
yours@example.com    60%  100%  3d1h            not serving
copper@example.com                     unknown  not serving

  copper@example.com [codex]: token refresh failed (401): {"error":{"code":"refresh_token_reused","message":"Your refresh token cannot be used. Please try signing in again.","type":"invalid_request_error"}} (re-add with: subrouter codex add copper@example.com)

  copper@example.com does not serve the pool: it is your own Codex login (~/.codex). Give the pool its own login: subrouter codex add copper@example.com
  yours@example.com does not serve the pool: it came from your own Codex login (~/.codex). Give the pool its own login: subrouter codex add yours@example.com
  All at once: subrouter codex migrate-isolation

Total: 2 Codex (2 accounts)
is your own Codex still signed in: false
read usage: copper yours
