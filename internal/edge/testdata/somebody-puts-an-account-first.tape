  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
$ sr claude first c1 --until 3h, on mac
    c1 (server two) is as it was: two gets no commands from here: its record has no admin token (sr box add two --admin-token-file <file|->)
now also a server that the laptop may command
$ sr claude first c1 --until 3h, on mac
    c1 comes first for new Claude chats until 03:03. Asked by laptop. To take it back: sr claude first c1 --off
    0 chats run there, and it takes up to 15 now. Running chats stay where they are.
  provider messages as c1 (model claude-opus-5-6)
turn s2 claude-opus-5-6 -> 200 hello from c1 (x-subrouter-account c1; x-subrouter-peer two; x-subrouter-pool remote)
the chat that was there before
  provider messages as b1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
$ sr claude first, on mac
    c1 comes first for new Claude chats until 03:03. Asked by laptop. To take it back: sr claude first c1 --off
the box of the first account is silent for twenty minutes
  provider messages as b1 (model claude-opus-5-6)
turn s3 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
$ sr claude first c1 --until 5h, on mac
    no daemon this machine can reach holds a Claude account "c1" (server two (https://198.51.100.3:8443) could not be read: two does not answer: dial tcp 198.51.100.3:8443: i/o timeout)
it is back
  provider messages as c1 (model claude-opus-5-6)
turn s4 claude-opus-5-6 -> 200 hello from c1 (x-subrouter-account c1; x-subrouter-peer two; x-subrouter-pool remote)
c1 has used up its five hours
  provider messages as b1 (model claude-opus-5-6)
turn s5 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
$ sr claude first c1 --until 4h, on mac
    c1 comes first for new Claude chats until 04:44. Asked by laptop. To take it back: sr claude first c1 --off
    New chats go elsewhere for now: first, but takes none now: its 5-hour window is out, back in 1h18m
    the account takes no new chats
they are full again
  provider messages as c1 (model claude-opus-5-6)
turn s6 claude-opus-5-6 -> 200 hello from c1 (x-subrouter-account c1; x-subrouter-peer two; x-subrouter-pool remote)
and the four hours are over
  provider messages as b1 (model claude-opus-5-6)
turn s7 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
$ sr claude first, on mac
    No Claude account is put first.
read usage: b1 c1 m1
