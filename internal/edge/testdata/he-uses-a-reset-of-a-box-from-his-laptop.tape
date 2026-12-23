  provider renews b2
his laptop knows the box as a peer alone
$ sr claude reset b1
    Claude account "b1" is on box (https://198.51.100.2:8443) (peer link), which this machine reaches only through its daemon's peer link; the peer link carries no admin path, so no reset can be sent there from here. Run `sr claude reset b1` on that box, or add it to servers.json and pass --server
now also as a server that he may command
  provider claims reset_b1 of b1, whose week was 100% used
$ sr claude reset b1
    b1 (server box, via public admin): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 0% (before: the daemon's read 1m ago); weekly reset still Tue Jan 4 18:30 UTC; 0 resets left
  provider claims reset_b2 of b2, whose week was 100% used
$ sr codex reset codex-owner-HASH
    codex-owner-HASH (server box, via public admin): reset credit redeemed — 7d 100% -> 0% used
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
