$ sr gemini   [exit 0]
    ann, turn 1 of ann-1, a chat
$ sr google add work   [exit 1]
    subrouter: nothing was added. At a terminal it asks first, and --yes answers
$ sr google add ../work   [exit 2]
    subrouter: "../work" can't name an account: it takes small letters, digits and -, at most 32 of them
$ sr google add work
    It is your own decision whether Google's terms allow you several accounts. Add another one? [y/N]
    subrouter: nothing was added
  the folder: not there
$ sr google add work
    It is your own decision whether Google's terms allow you several accounts. Add another one? [y/N] y
    Google's program signs work in. Choose the account for it on Google's page.
    
    Google's page opens in the browser.
    Error: nobody signed in
    
    subrouter: nobody signed in, so nothing was changed: Error: not signed in; run 'agy login' to sign in
  nobody signed in. The folder: log
$ sr status   [exit 0]
    No accounts configured. Run 'subrouter add' to add one.
with an API key in its settings Google's program needs nobody to sign in
$ sr google add work   [exit 1]
    subrouter: nobody signed in, so nothing was changed: agy has written no login for work. Does it work with an API key (modelProvider in its settings)?
    Google's program signs work in. Choose the account for it on Google's page.
    Using Gemini API key; Google OAuth login is not needed.
$ sr add google work
    Google's program signs work in. Choose the account for it on Google's page.
    
    Google's page opens in the browser.
    
    work is signed in. subrouter gemini, subrouter agent gemini and subrouter image choose between agy and work from now on, and subrouter shows what each has left.
  the folder: antigravity-oauth-token, log, settings.json -> ../antigravity-cli/settings.json
  Google is asked what ann has left: 1
  Google is asked what ben has left: 1
$ sr status   [exit 0]
    Gemini · % left
    Account  Week  5h  Rolls
    --  --  --  --
    work  80%  90% (…)  …
    agy  60%  50% (…)  …
    Total: 2 Google accounts (2 accounts)
the daemon's page: [{Label:agy Error: Windows:[{Name:gemini-5h UsedPercent:50} {Name:gemini-weekly UsedPercent:40}]} {Label:work Error: Windows:[{Name:gemini-5h UsedPercent:10} {Name:gemini-weekly UsedPercent:20}]}]
$ sr google remove agy   [exit 1]
    subrouter: agy is the login that Google's program has itself. To sign it out: subrouter agy logout
$ sr google remove work   [exit 0]
    Removed work and its login here. Its conversations stay in ~/.gemini/antigravity-cli-work.
  the folder: log
$ sr status   [exit 0]
    Gemini · % left
    Account  Week  5h  Rolls
    --  --  --  --
    agy  60%  50% (…)  …
