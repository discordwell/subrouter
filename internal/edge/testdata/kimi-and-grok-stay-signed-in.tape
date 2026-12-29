kimi login work:
Open https://auth.kimi.com/go and enter code ABCD to sign in to the Kimi account named "work".
Added isolated Kimi account: kimi-subscription:work. Run: sr status
a turn: access-0. Renewed 0 times, presented again 0 times
it went to access-0 api.kimi.com/coding/v1/messages
the login has run out, and the vendor takes 16 seconds to answer the renewal: 503 "subrouter: kimi refused the login of account \"kimi-subscription:work\" (re-add it), and no other account took this turn\n". Renewed 1 times, presented again 1 times
a minute later: 503 "subrouter: kimi refused the login of account \"kimi-subscription:work\" (re-add it), and no other account took this turn\n". Renewed 0 times, presented again 2 times
it has run out again, and the disk is full for four seconds once the vendor has renewed it: 503 "subrouter: kimi refused the login of account \"kimi-subscription:work\" (re-add it), and no other account took this turn\n". Renewed 0 times, presented again 3 times
after a restart: 503 "subrouter: kimi refused the login of account \"kimi-subscription:work\" (re-add it), and no other account took this turn\n". Renewed 0 times, presented again 4 times
the login has ended for good: 503 "subrouter: kimi refused the login of account \"kimi-subscription:work\" (re-add it), and no other account took this turn\n". Renewed 0 times, presented again 4 times
add grok:
Open https://auth.x.ai/go and enter code ABCD to sign in to your Grok subscription.
Added Grok subscription account. Run: sr status
a turn: access-0. Renewed 0 times, presented again 0 times
it went to access-0 cli-chat-proxy.grok.com/v1/chat/completions
the login has run out, and the vendor takes 16 seconds to answer the renewal: 503 "subrouter: grok refused the login of account \"grok-subscription\" (re-add it), and no other account took this turn\n". Renewed 1 times, presented again 1 times
a minute later: 503 "subrouter: grok refused the login of account \"grok-subscription\" (re-add it), and no other account took this turn\n". Renewed 0 times, presented again 2 times
it has run out again, and the disk is full for four seconds once the vendor has renewed it: 503 "subrouter: grok refused the login of account \"grok-subscription\" (re-add it), and no other account took this turn\n". Renewed 0 times, presented again 3 times
after a restart: 503 "subrouter: grok refused the login of account \"grok-subscription\" (re-add it), and no other account took this turn\n". Renewed 0 times, presented again 4 times
the login has ended for good: 503 "subrouter: grok refused the login of account \"grok-subscription\" (re-add it), and no other account took this turn\n". Renewed 0 times, presented again 4 times
