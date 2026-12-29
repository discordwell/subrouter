  provider renews a
  provider renews b
  provider renews c
$ sr reset --candidates
    2 account(s) eligible for a reset:
      a@example.com                    waits 4d 4h    credit expires in 8d 7h
      b@example.com                    waits 2d 12h   credit expires in 8d 7h
      c@example.com                    error: usage fetch failed: 429 Too Many Requests
$ sr reset --all
    2 account(s) eligible for a reset:
      a@example.com                    waits 4d 4h    credit expires in 8d 7h
      b@example.com                    waits 2d 12h   credit expires in 8d 7h
      c@example.com                    error: usage fetch failed: 429 Too Many Requests
    --all would redeem 2 reset credit(s); re-run with --yes to confirm
  provider claims reset_0 of a, whose week was 100% used
  provider claims reset_0 of b, whose week was 100% used
$ sr reset --all --yes
    2 account(s) eligible for a reset:
      a@example.com                    waits 4d 4h    credit expires in 8d 7h
      b@example.com                    waits 2d 12h   credit expires in 8d 7h
      c@example.com                    error: usage fetch failed: 429 Too Many Requests
    Reset 2/2 accounts:
      a@example.com: 7d 100%/4d 4h -> 0%/6d 23h (credit redeemed)
      b@example.com: 7d 100%/2d 12h -> 0%/6d 23h (credit redeemed)
$ sr reset --candidates
    rate-limit reset failed: 502 Bad Gateway
    no account's usage could be read (3 tried), so nothing could be checked for a reset and none was used:
      a@example.com: usage fetch failed: 429 Too Many Requests
      b@example.com: usage fetch failed: 429 Too Many Requests
      c@example.com: usage fetch failed: 429 Too Many Requests
$ sr reset --all --yes
    rate-limit reset failed: 502 Bad Gateway
    no account's usage could be read (3 tried), so nothing could be checked for a reset and none was used:
      a@example.com: usage fetch failed: 429 Too Many Requests
      b@example.com: usage fetch failed: 429 Too Many Requests
      c@example.com: usage fetch failed: 429 Too Many Requests
read usage: a b c
