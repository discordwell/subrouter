$ sr agent gemini -m gemini-4-neon -e low -f brief.md   [exit 1]
    failed on ["home"]: Google has closed home: TOS_VIOLATION: Gemini has been disabled in this account for violation of Terms of Service. What mends it: sr google add home signs it in again, and sr google resume has the others go on
the one beside agy's own that is left has more to lose than that, and stands still
$ sr agent gemini -m gemini-4-neon -e low -f brief.md   [exit 0]
    done on ["agy"]: ann, turn 1 of ann-1
  Google is asked what ann has left: 1
$ sr agent resume JOB -f brief.md   [exit 4]
    not_started on []: Google has closed home: TOS_VIOLATION: Gemini has been disabled in this account for violation of Terms of Service
    What mends it: sr google add home signs it in again, and sr google resume has the others go on
$ sr status   [exit 0]
    Gemini · % left
    Account  Week  5h  Rolls  Status
    --  --  --  --  --
    agy  20%  90% (…)  …
    home  80%  90% (…)  …  closed by Google
    work  50%  90% (…)  …  stands still
      home [google]: Google has closed home: TOS_VIOLATION: Gemini has been disabled in this account for violation of Terms of Service. What mends it: sr google add home signs it in again, and sr google resume has the others go on
      work [google]: Google has closed home, and the other accounts beside agy's own stand still since then. What mends it: sr google resume
    Total: 3 Google accounts (3 accounts)
to remove the closed one has nobody go on
$ sr google remove home   [exit 0]
    Removed home and its login here. Its conversations stay in ~/.gemini/antigravity-cli-home.
$ sr agent gemini -m gemini-4-neon -e low -f brief.md   [exit 0]
    done on ["agy"]: ann, turn 1 of ann-2
  Google is asked what ann has left: 1
$ sr google resume   [exit 0]
    These take work again: agy and work.
$ sr agent gemini -m gemini-4-neon -e low -f brief.md   [exit 0]
    done on ["work"]: ben, turn 1 of ben-1
  Google is asked what ben has left: 1
now agy's own is closed
$ sr agent gemini -m gemini-4-neon -e low -f brief.md   [exit 1]
    failed on ["agy"]: Google has closed agy: TOS_VIOLATION: Gemini has been disabled in this account for violation of Terms of Service. What mends it: sr google add agy signs it in again, and sr google resume has the others go on
  Google is asked what ann has left: 1
  Google is asked what ben has left: 1
$ sr agent gemini -m gemini-4-neon -e low -f brief.md   [exit 4]
    not_started on []: Google has closed agy: TOS_VIOLATION: Gemini has been disabled in this account for violation of Terms of Service
    What mends it: sr google add agy signs it in again, and sr google resume has the others go on
$ sr gemini   [exit 4]
    subrouter: Google has closed agy: TOS_VIOLATION: Gemini has been disabled in this account for violation of Terms of Service. What mends it: sr google add agy signs it in again, and sr google resume has the others go on
$ sr google add agy   [exit 0]
    Google's program signs agy in. Choose the account for it on Google's page.
    Google's page opens in the browser.
    agy is signed in. subrouter gemini, subrouter agent gemini and subrouter image choose between agy and work from now on, and subrouter shows what each has left.
    Google has closed agy, so the accounts beside agy's own stand still until: subrouter google resume
  Google is asked what ann has left: 1
$ sr agent gemini -m gemini-4-neon -e low -f brief.md   [exit 0]
    done on ["agy"]: ann, turn 1 of ann-4
  Google is asked what ann has left: 1
$ sr google resume   [exit 0]
    These take work again: agy and work.
