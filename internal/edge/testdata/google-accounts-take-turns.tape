$ sr agent gemini -m gemini-4-neon -e low -f brief.md   [exit 0]
    done on ["work"]: ben, turn 1 of ben-1
  Google is asked what ben has left: 1
$ sr image a hover tank   [exit 0]
    a-hover-tank.jpg, 8 x 8, 0 s
  Google is asked what ben has left: 1
the other has its five hours used up
$ sr agent gemini -m gemini-4-neon -e low -f brief.md   [exit 0]
    done on ["agy"]: ann, turn 1 of ann-1
  Google is asked what ann has left: 2
  Google is asked what ben has left: 1
$ sr image a tank -o tank.jpg   [exit 0]
    tank.jpg, 8 x 8, 0 s
  Google is asked what ann has left: 1
$ sr gemini   [exit 0]
    On agy.
    ann, turn 1 of ann-3, a chat
a conversation goes on where it lies
$ sr agent resume JOB -f brief.md   [exit 0]
    done on ["agy"]: ann, turn 2 of ann-1
  Google is asked what ann has left: 2
$ sr agent resume JOB -f brief.md   [exit 75]
    not_started on []: Google's gemini-5h limit is used up until TIME
$ sr gemini --conversation ben-1   [exit 0]
    On work.
    ben, turn 2 of ben-1, a chat
$ sr gemini --continue   [exit 0]
    On work.
    ben, turn 3 of ben-1, a chat
an agent in a chat of work starts Google's program on its own login
$ sr gemini --conversation ben-1   [exit 0]
    On work.
    ben, turn 4 of ben-1, a chat
    ann, turn 1 of ann-4, a chat
a look at the accounts while a chat is open
$ sr gemini --conversation ben-1   [exit 0]
    On work.
    ben, turn 5 of ben-1, a chat
    Gemini · % left
    Account  Week  5h  Rolls  Chats  Status
    --  --  --  --  --  --
    work  79%  0% (…)  …  1  5h out, back …
    agy  10%  90% (…)  …
    Total: 2 Google accounts (2 accounts)
now ann has used up her week
$ sr agent gemini -m gemini-4-neon -e low -f brief.md   [exit 75]
    not_started on []: no Google account here has anything left. The first that is back is work: Google's gemini-5h limit is used up until TIME
  Google is asked what ann has left: 1
$ sr agent gemini -m gemini-4-neon -e low -f brief.md   [exit 75]
    not_started on []: no Google account here has anything left. The first that is back is work: Google's gemini-5h limit is used up until TIME
$ sr gemini   [exit 75]
    subrouter: no Google account here has anything left. The first that is back is work: Google's gemini-5h limit is used up until TIME
$ sr image a tank -o tank.jpg   [exit 75]
    subrouter: no Google account here has anything left. The first that is back is work: Google's gemini-5h limit is used up until TIME
$ sr status   [exit 0]
    Gemini · % left
    Account  Week  5h  Rolls  Status
    --  --  --  --  --
    work  79%  0% (…)  …  5h out, back …
    agy  0%  90% (…)  …  week out
    Total: 2 Google accounts (2 accounts)
