  provider renews b2
his laptop knows the box as a peer alone
$ sr claude reset b1
    b1 (server box): not claimed: box gets no commands from here: its record has no admin token (sr box add box --admin-token-file <file|->)
now also as a server that he may command
  provider claims reset_b1 of b1, whose week was 100% used
$ sr claude reset b1
    b1 (server box): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Tue Jan 4 18:30 UTC; 0 resets left
  provider claims reset_b2 of b2, whose week was 100% used
$ sr codex reset codex-owner-HASH
    b2@example.com (server box): reset credit redeemed — 7d 100% -> 0% used
  provider claims reset_m1 of m1, whose week was 100% used
$ sr claude reset m1
    m1 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Tue Jan 4 18:30 UTC; 0 resets left
$ sr claude reset nobody
    no daemon this machine can reach holds a Claude account "nobody"
m1: used 1
b1: used 1
b2: used 1
read profile: b1 m1
read usage: b1 b2 m1
