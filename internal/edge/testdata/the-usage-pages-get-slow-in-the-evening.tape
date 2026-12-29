Claude, the week is used up, and a page takes 12 seconds: week_reset of a0 after 1h00, 499h00 before it ends. 0 of 108 turns refused, 0 moves, now on a0 a0 a0, none slower than 8 s
Codex, the week is used up, and a page takes 20 seconds: credit of a1 after 1h00, 499h00 before it ends. 0 of 108 turns refused, 0 moves, now on a1 a1 a1, none slower than 64 s
Claude, the week is used up, and the claim takes 20 seconds more, and a page takes 25 seconds: week_reset of a2 after 1h00, 499h00 before it ends. 0 of 108 turns refused, 0 moves, now on a2 a2 a2, none slower than 54 s
Claude, the last hour of a reset that comes in that evening, and a page takes 25 seconds: week_reset of a3 after 1h20, 1h00 before it ends
Codex, the last hour of a credit, and a page takes 20 seconds: credit of a4 after 1h30, 1h00 before it ends
  the log of m0: WARN msg="saved resets: a claim waits for a page of its provider, which is slow" account=a0 provider=claude reset=week_reset waited=Ns
  the log of m0: WARN msg="saved resets: the page has come, and the claim goes on" account=a0 provider=claude reset=week_reset waited=Ns
  the log of m1: WARN msg="saved resets: a claim waits for a page of its provider, which is slow" account=a1@example.com provider=codex reset=credit waited=Ns
  the log of m1: WARN msg="saved resets: the page has come, and the claim goes on" account=a1@example.com provider=codex reset=credit waited=Ns
  the log of m2: WARN msg="saved resets: a claim waits for a page of its provider, which is slow" account=a2 provider=claude reset=week_reset waited=Ns
  the log of m2: WARN msg="saved resets: the page has come, and the claim goes on" account=a2 provider=claude reset=week_reset waited=Ns
  the log of m3: WARN msg="saved resets: a claim waits for a page of its provider, which is slow" account=a3 provider=claude reset=week_reset waited=Ns
  the log of m3: WARN msg="saved resets: the page has come, and the claim goes on" account=a3 provider=claude reset=week_reset waited=Ns
  the log of m4: WARN msg="saved resets: a claim waits for a page of its provider, which is slow" account=a4@example.com provider=codex reset=credit waited=Ns
  the log of m4: WARN msg="saved resets: the page has come, and the claim goes on" account=a4@example.com provider=codex reset=credit waited=Ns
read profile: a0 a2 a3
read usage: a0 a1 a2 a3 a4
