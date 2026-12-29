  provider messages as b1 (model claude-opus-5-6)
turn ID claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
$ sr status 5f3c1a20, on mac
    chat 5f3c1a20, claude-opus, on b1 on one since 00:03.
      why      loses 70% of a week in 20h, when its week rolls
      before   not recorded
b1 has used up its week
  provider messages as b1 (model claude-opus-5-6)
  provider messages as c1 (model claude-opus-5-6)
turn ID claude-opus-5-6 -> 200 hello from c1 (x-subrouter-account c1; x-subrouter-peer two; x-subrouter-pool remote)
$ sr status 5f3c1a20, on mac
    chat 5f3c1a20, claude-opus, on c1 on two since 00:05.
      why      loses 60% of a week in 60h, when its week rolls
      before   b1 on one, left because it was at its limit
two quiet hours later
$ sr status 5f3c1a20, on mac
    chat 5f3c1a20, claude-opus, on c1 on two since 00:05.
      why      loses 60% of a week in 60h, when its week rolls
      before   b1 on one, left because it was at its limit
b1 has a new week, and three hours have gone by
  provider messages as b1 (model claude-opus-5-6)
turn ID claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer one; x-subrouter-pool remote)
$ sr status 5f3c1a20, on mac
    chat 5f3c1a20, claude-opus, on b1 on one since 05:07.
      why      loses 90% of a week in 33h, when its week rolls
      before   c1 on two, left because the chat had been idle for longer than a chat stays warm
$ sr status 5f3c1a20, on one
    chat 5f3c1a20, claude-opus, on b1 on this machine.
      why      not recorded here
      before   not recorded
$ sr status --json 5f3c1a20
    {"chat":"ID","model":"claude-opus","account":"b1","on":"one","since":"TIME","why":"loses 90% of a week in 33h, when its week rolls","before":{"account":"c1","on":"two"},"left":"the chat had been idle for longer than a chat stays warm","subagents":0,"subagents_there":0}
read usage: b1 c1 m1
