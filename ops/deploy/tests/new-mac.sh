#!/usr/bin/env bash
# new-mac.sh <this build> <the next one> <folder with the files of release 0.2.0>: a Mac that has nothing of Subrouter gets it by the
# lines that a person types, up to an answered turn of a made-up provider, an update, a locked Keychain and the end of it. Then the same
# Mac is set up by the published files of release 0.2.0, and goes to this build and back. mac.yml plays it on machines of GitHub's.
#
# It is for a Mac that is thrown away after it. It writes into the home folder, launchd, the login Keychain and /etc/hosts, so it runs
# nowhere else: not without GITHUB_ACTIONS, and not where anything of Subrouter is.
set -uo pipefail
NEW=$1 NEXT=$2 RELEASE=$3 HERE=$(cd "$(dirname "$0")" && pwd) TREE=$(cd "$(dirname "$0")/../../.." && pwd)
[ "${GITHUB_ACTIONS:-}" = true ] || { echo "new-mac.sh writes into this Mac's home folder, launchd and Keychain. It runs on a machine of GitHub's alone." >&2; exit 2; }
JOB=gui/$(id -u)/ai.manaflow.subrouter PLIST=$HOME/Library/LaunchAgents/ai.manaflow.subrouter.plist AT=http://127.0.0.1:31415 WEB=http://127.0.0.1:9001 T=$(mktemp -d) FAILS=0
! ls -d "$PLIST" "$HOME/.subrouter" "$HOME/.config/subrouter" "$HOME/bin/subrouter" 2>/dev/null || { echo "there is something of Subrouter on this Mac already" >&2; exit 2; }
case $(uname -m) in arm64) ARCH=arm64 ;; *) ARCH=amd64 ;; esac
export PATH="$HOME/bin:$PATH" T HERE AT WEB PLIST JOB NO_COLOR=1
within() { perl -e 'alarm shift; exec @ARGV or exit 127' "$@"; } # seconds, command: a Mac has no timeout
does() { # words, a line for a shell, seconds
  local began=$SECONDS
  if within "${3:-120}" bash -c "$2" > "$T/said" 2>&1; then echo "  PASS $1"; else echo "  FAIL $1"; sed 's/^/       /' "$T/said" | tail -40; FAILS=$((FAILS + 1)); fi
  [ $((SECONDS - began)) -lt "${SLOW:-999}" ] || { echo "       It took $((SECONDS - began)) seconds, and said:"; sed 's/^/       /' "$T/said" | tail -12; }
}
needs() { [ "$FAILS" = 0 ] || { echo "NEW MAC FAILED: $FAILS. What comes after that would say nothing."; exit 1; }; }

mkdir -p "$T/web/0.2.0" "$T/web/latest"
(cd "$RELEASE" && shasum -a 256 -c --ignore-missing --quiet SHA256SUMS) || exit 2
cp "$RELEASE"/* "$T/web/0.2.0/"; cp "$RELEASE/subrouter_0.2.0_darwin_$ARCH" "$TREE/install.sh" "$T/web/latest/"; cp "$NEW" "$T/web/latest/subrouter_0.3.0_darwin_$ARCH"
(cd "$T/web/latest" && shasum -a 256 subrouter_* > SHA256SUMS)
# A made-up login is no business of a real provider's: their names lead nowhere from here on.
for name in chatgpt.com api.openai.com auth.openai.com api.anthropic.com console.anthropic.com platform.claude.com claude.ai; do printf '127.0.0.1 %s\n::1 %s\n' "$name" "$name"; done | sudo tee -a /etc/hosts > /dev/null || exit 2
# A login Keychain whose password is known, so that it can be locked and opened again.
CHAIN=$HOME/Library/Keychains/new-mac.keychain-db; export CHAIN
security create-keychain -p new-mac "$CHAIN" && security list-keychains -d user -s "$CHAIN" && security default-keychain -d user -s "$CHAIN" &&
  security set-keychain-settings "$CHAIN" && security unlock-keychain -p new-mac "$CHAIN" || exit 2
python3 "$HERE/box_rehearsal.py" upstream > "$T/provider.log" 2>&1 & PROVIDER=$!
python3 -m http.server 9001 -b 127.0.0.1 -d "$T/web" > /dev/null 2>&1 & SERVER=$!
trap 'kill $PROVIDER $SERVER 2>/dev/null; rm -rf "$T"' EXIT
for _ in $(seq 100); do curl -s -o /dev/null $WEB/ && curl -s -o /dev/null -X POST -d x http://127.0.0.1:9000/ && break; sleep 0.2; done

typed() { echo "curl -fsSL $WEB/$1/install.sh | SUBROUTER_VERSION=$2 SUBROUTER_DOWNLOAD_BASE=$WEB/$1 sh"; }
UP='{ for _ in $(seq 60); do curl -fs -m 2 $AT/_subrouter/health > /dev/null && break; sleep 1; done; curl -fs -m 2 $AT/_subrouter/health > /dev/null || { tail -30 ~/Library/Logs/subrouter.err.log; false; }; }'
ASK='curl -s -N -m 200 -H "Content-Type: application/json"'
TURN="$ASK"' -H "X-Subrouter-Agent: codex" -H "X-Subrouter-Session: s1" -d "{\"model\":\"gpt-test\",\"stream\":true,\"input\":\"turn-quick\"}" $AT/v1/responses | tee /dev/stderr | grep -q response.completed'
CLAUDE="$ASK"' -H "X-Subrouter-Agent: claude" -H "X-Subrouter-Session: s2" -d "{\"model\":\"claude-opus-5-6\",\"stream\":true,\"max_tokens\":9,\"messages\":[{\"role\":\"user\",\"content\":\"turn-quick\"}]}" $AT/v1/messages | tee /dev/stderr | grep -q message_stop'
IMPORT='curl -fsS -H "Authorization: Bearer $(cat $T/import)" -H "Content-Type: application/json" -d "{\"provider\":\"claude\",\"claude\":{\"name\":\"work\",\"credential\":{\"accessToken\":\"sk-ant-oat01-work\",\"refreshToken\":\"sk-ant-ort01-work\",\"expiresAt\":4102444800000}}}" $AT/_subrouter/account-import'
# plist.py [NAME=VALUE ...]: the one thing that no person does, a provider that is made up, and what a guide has a person set by hand.
cat > "$T/plist.py" <<'PY'
import os, plistlib, sys
path = os.environ["PLIST"]
with open(path, "rb") as f:
    plist = plistlib.load(f)
plist["ProgramArguments"] += ["--fetch-usage=false", "--codex-upstream", "http://127.0.0.1:9000/backend-api/codex", "--claude-upstream", "http://127.0.0.1:9000"]
plist.setdefault("EnvironmentVariables", {}).update(dict(word.split("=", 1) for word in sys.argv[1:]))
with open(path, "wb") as f:
    plistlib.dump(plist, f)
PY
# enter.py COMMAND...: a person at a terminal who reads what it is about to do, and presses Enter once.
cat > "$T/enter.py" <<'PY'
import os, pty, sys
said = b""
def read(fd):
    global said
    more = os.read(fd, 4096)
    if b"Enter" in more and b"Enter" not in said:
        os.write(fd, b"\n")
    said += more
    return more
sys.exit(os.waitstatus_to_exitcode(pty.spawn(sys.argv[1:], read)))
PY

echo "== a Mac with nothing"
does "install.sh by the line that a person types, which names the next one" "$(typed latest 0.3.0) | tee /dev/stderr | grep -A1 'Nothing runs yet' | grep 'subrouter setup'"
does "macOS runs it" '{ [ "$(uname -m)" != arm64 ] || codesign -v ~/bin/subrouter; } && ~/bin/subrouter version'
does "an account" 'python3 $HERE/box_rehearsal.py account ~/.subrouter/codex/accounts'
does "sr setup asks once, and Enter is the answer" 'python3 $T/enter.py ~/bin/subrouter setup --storage local --no-config < /dev/null'
does "the LaunchAgent answers" "$UP"
does "it is one of this login" 'launchctl print $JOB | grep "state = running"'
needs
does "with the made-up provider" 'python3 $T/plist.py && sr daemon restart && '"$UP"
does "a turn is answered" "$TURN"
does "sr status" 'sr status | tee /dev/stderr | grep -q worker@example.com'
does "sr doctor" 'sr doctor > $T/doctor; cat $T/doctor; grep "^ *ok .*daemon" $T/doctor && ! grep "^ *fail" $T/doctor'
# A turn that is under way while the build changes: it ends once the file is there.
does "sr update cuts no answer" "$ASK"' -H "X-Subrouter-Agent: codex" -H "X-Subrouter-Session: long" -d "{\"model\":\"gpt-test\",\"stream\":true,\"input\":\"turn-stream until:'"$T"'/over\"}" $AT/v1/responses > $T/long & long=$!
  for _ in $(seq 20); do [ -s $T/long ] && break; sleep 0.5; done; sr update '"$NEXT"' && touch $T/over && wait $long && grep -c delta $T/long && grep -q response.completed $T/long' 240
does "the next build answers" 'curl -fs $AT/_subrouter/health | tee /dev/stderr | grep -q next && '"$TURN"
does "sr update previous goes back" 'sr update previous && '"$UP"' && ! curl -fs $AT/_subrouter/health | grep next && '"$TURN" 240
does "no release comes by itself where nobody has asked for it" '! launchctl print $JOB.update && ! ls ~/Library/LaunchAgents/ai.manaflow.subrouter.update.plist'
# Behind a proxy that is not there it reaches no GitHub, so that no real release takes the place of this build. The job stands before that.
does "sr update --auto has launchd look for one" 'HTTPS_PROXY=http://127.0.0.1:9 sr update --auto; launchctl print $JOB.update | grep -A6 "arguments = {" | tee /dev/stderr | grep -- --auto'
does "and sr update --auto off ends that" 'sr update --auto off && ! launchctl print $JOB.update && ! ls ~/Library/LaunchAgents/ai.manaflow.subrouter.update.plist && '"$UP && $TURN"
does "it comes back when it is killed" 'was=$(launchctl print $JOB | sed -n "s/.*pid = //p" | head -1); kill -9 $was && sleep 3 && '"$UP"

echo "== its Keychain is locked, and nobody types the password"
does "a Claude login" 'subrouter token mint new-mac --role import | grep -o "srk_[^ ]*" > $T/import; '"$IMPORT"' && sr claude list | tee /dev/stderr | grep work'
does "it answers a turn" "$CLAUDE"
security add-generic-password -U -s new-mac -a me -w secret; security lock-keychain "$CHAIN"
does "a question to the Keychain hangs" 'security find-generic-password -s new-mac -w & asked=$!; sleep 4; kill -0 $asked && kill $asked' 20
does "the daemon starts and is ready all the same" 'sr daemon restart && '"$UP"' && curl -fs -m 15 --retry 10 --retry-all-errors --retry-delay 1 $AT/_subrouter/ready' 90
does "a turn of Codex is answered" "$TURN" 30
does "a turn of Claude is answered" "$CLAUDE" 30
for words in status list doctor "claude list" sessions; do SLOW=5 does "sr $words does not wait for it" "sr $words" 40; done

echo "== the end of it"
does "sr cleanup says what it will do, and with --yes does it" 'sr cleanup --purge | tee /dev/stderr | grep -q -- "--yes" && sr cleanup --purge --yes' 180
does "nothing is left but the program" '! ls -d $PLIST ~/.subrouter ~/.config/subrouter && ! launchctl print $JOB 2>/dev/null && ! curl -fs -m 2 $AT/_subrouter/health'
security unlock-keychain -p new-mac "$CHAIN" || exit 2
rm -f ~/bin/subrouter ~/bin/sr ~/bin/cx ~/Library/Logs/subrouter*

echo "== a Mac that release 0.2.0 set up"
AGAIN='{ launchctl bootout $JOB && for _ in $(seq 60); do launchctl print $JOB >/dev/null 2>&1 || break; sleep 1; done; launchctl bootstrap gui/$(id -u) $PLIST; }'
CHATS='bash $HERE/ask.sh chats $T/chats'
{ for n in 1 2 3 4 5; do echo "c$n gpt-test $AT -"; done; echo "k1 claude-opus-5-6 $AT -"; } > "$T/chats"
head -c 24 /dev/urandom | base64 | tr -d '/+=' > "$T/import"
does "its install.sh, and subrouter install-daemon" "$(typed 0.2.0 0.2.0)"' && for one in worker second owner; do python3 $HERE/box_rehearsal.py account ~/.subrouter/codex/accounts $one; done; ~/bin/subrouter install-daemon'
does "it answers, with an account that is kept" 'python3 $T/plist.py SUBROUTER_ACCOUNT_IMPORT_TOKEN=$(cat $T/import) SUBROUTER_RESERVED_ACCOUNTS=owner@example.com=0.2 && '"$AGAIN && $UP"
# Claude Code moves a login into the Keychain when it renews it, under a name with a hash of the folder, and takes the file away.
MOVES='at=$(dirname "$(ls ~/.subrouter/codex/claude/work*/.credentials.json)") && login=$(python3 -c "import json,sys; print(json.dumps(json.load(open(sys.argv[1]))))" $at/.credentials.json) &&
  security add-generic-password -U -s "Claude Code-credentials-$(printf %s "$at" | shasum -a 256 | cut -c1-8)" -a "$(id -un)" -w "$login" && rm $at/.credentials.json'
does "a Claude login, which Claude Code has moved into the Keychain" "$IMPORT && $MOVES && $AGAIN && $UP"
does "its chats are answered" "$CHATS"' > $T/was; cat $T/was; ! grep -v " by-" $T/was && grep -x "k1 by-work" $T/was'
needs
does "this build by the line that a person types, which names the next one" "$(typed latest 0.3.0) | tee /dev/stderr | grep -A1 'The daemon goes on in the build of before' | grep 'subrouter setup'"
does "and that one" 'subrouter setup --yes | tee /dev/stderr | grep "has these settings of before now"'
does "it answers" "$UP"' && curl -fs $AT/_subrouter/health | grep "\"version\": \"0.3.0\""'
does "each chat keeps its account" "$CHATS"' | tee /dev/stderr | diff $T/was -'
does "the login is a private file now, and has left the Keychain" 'ls -l ~/.subrouter/codex/claude/work*/.credentials.json | tee /dev/stderr | grep "^-rw------- " && ! security dump-keychain $CHAIN | grep "Claude Code-credentials"'
does "Claude Code moves it back, and the Keychain is locked" "$MOVES"' && security lock-keychain $CHAIN'
does "the daemon starts, and Codex is answered" 'sr daemon restart && '"$UP && $TURN" 90
for words in status "claude list" doctor; do does "sr $words says that the Keychain does not answer" "sr $words > \$T/words 2>&1; cat \$T/words; grep -qi keychain \$T/words" 60; done
security unlock-keychain -p new-mac "$CHAIN" || exit 2
does "once it is open the Claude chat goes on" 'for _ in $(seq 50); do '"$CLAUDE"' && exit 0; sleep 3; done; exit 1' 200
does "the account is still kept" 'grep -A3 owner@example.com ~/.subrouter/config.json | tee /dev/stderr | grep "\"keep\": 0.2"'
does "sr status has nothing to say of the settings" '! sr status | grep "From before"'
# On an Intel Mac release 0.2.0 serves only without a supervisor, and its own installer sets it up without one.
BACK="sr daemon restart"; [ "$ARCH" = arm64 ] || BACK="subrouter install-daemon"
does "sr update to release 0.2.0 changes nothing, and says how to go back" '! sr update $T/web/0.2.0/subrouter_0.2.0_darwin_'"$ARCH > \$T/back 2>&1; cat \$T/back; grep 'and then $BACK\$' \$T/back"
does "release 0.2.0 by the same line, and $BACK" "$(typed latest 0.2.0) && $BACK && sr version | grep ' 0.2.0 '"
[ "$ARCH" = arm64 ] || does "with the made-up provider again" 'python3 $T/plist.py && '"$AGAIN"
does "it answers again" "$UP"
does "each chat keeps its account there too" "$CHATS"' | tee /dev/stderr | diff $T/was -'
does "with the settings that it had" 'plutil -p $PLIST | grep "SUBROUTER_RESERVED_ACCOUNTS.*0.2"'
[ "$FAILS" = 0 ] && echo "NEW MAC PASSED" || { echo "NEW MAC FAILED: $FAILS"; exit 1; }
