  provider renews a
  provider renews b
$ sr reset --candidates
    2 account(s) eligible for a reset:
      a@example.com                    waits 4d 4h    credit expires in 8d 7h
      b@example.com                    waits 2d 12h   credit expires in 8d 7h
$ sr reset --all
    2 account(s) eligible for a reset:
      a@example.com                    waits 4d 4h    credit expires in 8d 7h
      b@example.com                    waits 2d 12h   credit expires in 8d 7h
    --all would redeem 2 reset credit(s); re-run with --yes to confirm
  provider claims reset_0 of a, whose week was 100% used
  provider claims reset_0 of b, whose week was 100% used
$ sr reset --all --yes
    2 account(s) eligible for a reset:
      a@example.com                    waits 4d 4h    credit expires in 8d 7h
      b@example.com                    waits 2d 12h   credit expires in 8d 7h
    Reset 2/2 accounts:
      a@example.com: 7d 100%/4d 4h -> 0%/6d 23h (credit redeemed)
      b@example.com: 7d 100%/2d 12h -> 0%/6d 23h (credit redeemed)
read usage: a b
