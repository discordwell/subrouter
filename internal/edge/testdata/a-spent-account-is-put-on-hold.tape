  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from a1 (x-subrouter-account a1; x-subrouter-pool local)
  provider messages as a1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later. (retry-after 60; x-subrouter-account a1; x-subrouter-pool local)
a1 waits for its five hours. Anthropic puts it on hold, and then its token runs out
  provider messages as a1 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
  provider messages as a1 (model the newest Fable; changed max_tokens; changed messages; changed model; changed system; without stream)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 1h44m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 1h40m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 1h36m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
turn s1 claude-opus-5-6 -> 503 "no non-exhausted claude accounts available; next account frees up in 1h32m (retry after Ns)" (retry-after 60; x-subrouter-reason pool_exhausted)
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused) (and on)
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused) (and on)
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused) (and on)
  provider has a1 on hold and does not renew it
turn s1 claude-opus-5-6 -> 503 "subrouter: claude has put account \"a1\" on hold and says \"account_on_hold: this account is restricted\" (a new sign-in does not lift that: ask its support, or add another account), and no other account took this turn" (x-subrouter-reason login_refused)
read usage: a1
