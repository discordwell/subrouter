# Logins

A login is what an account signs in with. Subrouter knows three kinds:

| Kind | How you add it | How long it lasts |
|---|---|---|
| Browser login | `sr claude addr <name>`, `sr codex add <email>` | It renews itself. A Claude login ends some weeks after the sign-in all the same |
| One-year token, Claude only | `sr claude add <name>` | One year. It cannot show or use saved resets |
| API key | `sr add-key`, and `--provider <name>` for other providers | Until you end it |

For a plan take the browser login. `sr setup` makes the first one for each program by itself.

**Two plans, one browser.** The browser may be signed in to one of them already, and then takes that one again. Sign out there first, or open the address in a private window. At its end `sr claude addr` prints the email address of the account. Under a name that you have already it takes no other account: it says which one you signed in to, and changes nothing. Where it does not know yet whose account the old one is, or where you have the account under another name, it asks you first. `sr status <name>` shows the address.

**No browser on the machine,** as over ssh? For Claude, open the address that is printed on any other machine, and paste the code that you get. For Codex, `sr codex add <email> --device-auth` gives you a code to type in elsewhere.

`<name>` is your own name for a Claude account. Without one it is called by its email address, as the account that `sr setup` adds. For Codex you give the email address, and a sign-in as anybody else is refused.

## Your own logins stay yours

Each account in the pool has a sign-in of its own. Subrouter does not use or change the login that Claude Code has for itself, nor the one in `~/.codex`. It looks at the second only to see whether the pool has the same one. You can add the plan that you use yourself: it then has two sign-ins, and both use the same week.

Three commands do change the login in `~/.codex`: `sr switch`, `sr g` and `sr pick`. They make a pool account your own Codex login. From then on the pool does not serve that account. You need them only if you want just that. Without an address the first two show the accounts and ask which one: Enter alone changes nothing.

## One login, one place

A browser login has two tokens. One is good for some hours. The other gets the next pair, and it works once. Whoever uses it ends the old pair for everybody else. So a login that lies in two places dies in one of them within hours.

That is the reason for most rules here:

- Each login is one file under `~/.subrouter`, which only you can read, also on a Mac. One lock guards it.
- The place for the new pair is made before the old one is spent. So a full disk or a crash rarely costs a login.
- When a program goes away in the middle of a renewal, the renewal is finished and kept.
- To take a login to another machine, move it and don't copy it ([below](#move-an-account-to-another-machine)). Never copy `~/.subrouter` to a second machine and run both.

Claude Code may work with the same login, when you start it with `CLAUDE_CONFIG_DIR` set to the account's folder (`sr claude env <name>` prints it). It renews the login too. Subrouter then takes turns with it, under Claude Code's own lock.

## When a login ends

A Claude login ends some weeks after the browser sign-in, however much it is used. From eight days before that, `sr status` says so below the table, with the command that signs in again. From two days before the first date the line stands at the end of the page, among the things that only you can do:

```text
sr claude addr home: its login ends between 2026-12-30 and 2027-01-02
```

The same command signs an account in again. The account keeps its name.

A provider can also refuse a login before that. Then the row says so, the chats go on with other accounts, and a line below the table says how to sign in again. That holds until somebody signs in anew, or until the provider takes the same login again. When a provider only does not answer, that is no refusal, and nothing changes.

A Claude account whose organization does not allow such logins is asked nothing any more by itself. It comes back when you sign in again, or pin a chat to it.

## Add, look, remove

| You want | Type |
|---|---|
| See all accounts | `sr status` |
| Another name for a Claude account | `sr claude rename <old> <new>` |
| Take an account out | `sr claude remove <name>`, `sr codex remove <email>`. You have to type the whole name |

A new name that is one letter from an old one gets a question before the browser opens: `Did you mean "home"? [Y/n]`. For Claude, `--new` says that you mean it.

### A Codex account that does not serve

`not serving` in `sr status` means that the pool may not use the login. Either it is also your own login in `~/.codex`, or it was stored by an old version. The line below the table names the command that gives the pool a login of its own.

## Move an account to another machine

This needs a [box](machines.md). `sr claude move <name> <box>` sends the login there, waits until the box says that it can use it, and only then removes it here. If anything fails, the login stays here.

Stop every Claude Code that runs on the login itself before you move it. If a move is cut short, type the same command again. It finds out where the login is and finishes. `sr claude move <name> --cancel` keeps the login here in that case.

`sr claude push <name> <box>` moves a browser login too, and copies a one-year token. Without a name it asks which login goes when there are several.

`sr claude addr <name>` for an account that lives on one box signs in here and moves the new login there. For Codex you name the box: `SUBROUTER_CODEX_SERVER=<box> sr codex add <email>`. A Claude login goes only to a box with an `https` address.

## Where they lie

| What | Where |
|---|---|
| Claude logins | `~/.subrouter/codex/claude/<folder>/.credentials.json`. `claude.json` beside `claude/` says which folder is whose |
| Codex logins and API keys | `~/.subrouter/codex/accounts/` |

On a Linux server the folder is `/var/lib/subrouter` in place of `~/.subrouter`. Do not delete a file there by hand. `sr` removes the login and what belongs to it.

The file has to belong to the user whose daemon reads it. A login that cannot be read takes its account out at once, and the log says `no access token can be read`. Give the file back to that user, or sign in again with `sr claude addr <name>`.

On a Mac, Claude Code moves a login into the Keychain when it renews it on such a folder. The next request moves it back into the file. Nothing waits for a Keychain that does not answer, as long as the file is there.
