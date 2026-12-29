#!/usr/bin/env bash
# Tests for the setup tools in ops/bin: subrouter-unbrick and subrouter-quickstart.
#
#   bash ops/deploy/tests/setup-tools-test.sh              all cases, in parallel
#   bash ops/deploy/tests/setup-tools-test.sh <substring>  matching cases, in order
#   bash ops/deploy/tests/setup-tools-test.sh '=<case>'    exactly that case (quote it in zsh)
#
# Each tool runs under `env -i` with HOME in the case's own directory, and every
# command that could act on this machine (launchctl, make, go, claude, security,
# sudo, open) is a stub on PATH. Before a tool runs, the harness checks that each
# of those names resolves to its stub, and aborts the run otherwise.
#
# On macOS every tool also runs inside sandbox-exec, which denies writes outside
# the case directories, all IP traffic (the live daemon on 127.0.0.1:31415
# included), exec of the real launchctl, security, sudo and open, and reads of
# the real ~/.subrouter, ~/.claude, ~/.codex and keychains. Without it a Mac
# runs no case (PATCHES §76). On Linux only the stubs and the fake HOME fence a
# case.
set -uo pipefail
# The macOS default. A stricter umask would hide a mode a tool forgets to set.
umask 022

HERE=$(cd "$(dirname "$0")" && pwd -P)
OPS=$(cd "$HERE/../.." && pwd -P)
ROOT=$(cd "$OPS/.." && pwd -P)
FILTER="${1:-}"

PY3=$(command -v python3) || { echo "python3 is required" >&2; exit 2; }
USER_HOME=$(eval echo "~$(id -un)")

# With no case filter, fan the cases out: each runs as its own copy of this
# script ("=name" is an exact match), SETUP_TOOLS_JOBS at a time, and the
# reports are printed in file order.
if [ -z "$FILTER" ] && [ "${SETUP_TOOLS_JOBS:-6}" -gt 1 ]; then
  SELF="$HERE/$(basename "$0")"
  # Never `cd "$(mktemp -d)"` in one step: a failed mktemp makes that `cd ""`,
  # which stays put, and the rm -rf below would then remove the working dir.
  RUN=$(mktemp -d "${TMPDIR:-/tmp}/setup-tools-run.XXXXXX") && [ -d "$RUN" ] || { echo "mktemp failed" >&2; exit 2; }
  sed -n 's/^if begin \([A-Za-z0-9_-]*\); then$/\1/p' "$SELF" > "$RUN/cases"
  [ -s "$RUN/cases" ] || { echo "no cases found in $SELF" >&2; exit 1; }
  xargs -P "${SETUP_TOOLS_JOBS:-6}" -I{} sh -c 'bash "$1" "=$2" > "$3/$2.out" 2>&1; echo $? > "$3/$2.rc"' \
    sh "$SELF" {} "$RUN" < "$RUN/cases"
  total=0; failed=0; failing=""
  while IFS= read -r c; do
    total=$((total + 1))
    grep -E '^  (ok|FAIL|---|\|)|^ABORT' "$RUN/$c.out"
    if [ "$(cat "$RUN/$c.rc" 2>/dev/null)" != 0 ]; then
      failed=$((failed + 1)); failing="$failing $c"
      grep -qE '^  (ok|FAIL)|^ABORT' "$RUN/$c.out" || { echo "  FAIL $c: no verdict"; tail -5 "$RUN/$c.out" | sed 's/^/  | /'; }
    fi
  done < "$RUN/cases"
  rm -rf "$RUN"
  echo
  echo "setup tool tests: $total cases, $((total - failed)) passed, $failed failed"
  [ "$failed" -eq 0 ] || { echo "failing cases:$failing"; exit 1; }
  exit 0
fi

T0=$(mktemp -d "${TMPDIR:-/tmp}/setup-tools.XXXXXX") && [ -d "$T0" ] || { echo "mktemp failed" >&2; exit 2; }
T=$(cd "$T0" && pwd -P) && [ -d "$T" ] && [ "$T" != / ] || { echo "cannot resolve $T0" >&2; exit 2; }
# chmod first: the unreadable-key cases leave mode-000 files behind if they stop
# early, and rm -rf cannot always remove those.
[ -n "${KEEP:-}" ] && echo "keeping $T" || trap 'chmod -R u+rwx "$T" 2>/dev/null; rm -rf "$T"' EXIT
PASS=0; FAILED=0; FAIL_LIST=""; CASE=""; C=""; RC=0
# A run that outlived its stubs once reached the real launchctl with the live
# job's label (PATCHES §76). So every tool gets this label (run_sandboxed), the
# quickstart a closed port for its daemon (run_qs), and finish fails a case
# whose stubs were handed the live ones.
TEST_LABEL="test.subrouter.setuptools.$$"
LIVE_NAMES='ai\.manaflow\.subrouter|:31415([^0-9]|$)'

SANDBOX=""
if [ "$(uname -s)" = Darwin ] && [ "${SR_LOCAL_CI_SANDBOX:-}" != 1 ]; then # sr-local-ci has one around this, and none goes inside another
  command -v sandbox-exec >/dev/null 2>&1 || { echo "refusing to run the setup tool cases on macOS without sandbox-exec, which keeps them from launchctl" >&2; exit 2; }
  case "$USER_HOME" in
    /*) ;;
    *) echo "cannot resolve this user's home (got '$USER_HOME'), so the sandbox would fence nothing" >&2; exit 2 ;;
  esac
  SANDBOX="(version 1)(allow default)
(deny file-write* (require-not (require-any (subpath \"$T\") (subpath \"/private/tmp\") (subpath \"/private/var/folders\") (literal \"/dev/null\") (literal \"/dev/tty\") (literal \"/dev/dtracehelper\") (subpath \"/dev/fd\"))))
(deny process-exec (literal \"/usr/bin/sudo\") (literal \"/bin/launchctl\") (literal \"/usr/bin/security\") (literal \"/usr/bin/open\"))
(deny file-read* (subpath \"$USER_HOME/.subrouter\") (subpath \"$USER_HOME/.codex\") (subpath \"$USER_HOME/.claude\") (subpath \"$USER_HOME/Library/Keychains\") (subpath \"$USER_HOME/.config/subrouter\"))
(deny network-outbound (remote ip))"
fi

# --- stubs --------------------------------------------------------------------
stub() { # name body
  printf '#!/bin/bash\n%s\n' "$2" > "$C/bin/$1"
  chmod 755 "$C/bin/$1"
}

# Abort the whole run unless every command that could act on this machine
# resolves to its stub under the PATH the tools get.
SHADOWED="launchctl make go claude security sudo open"
assert_shadowed() { # PATH
  local name got
  for name in $SHADOWED; do
    got=$(PATH="$1" type -P "$name" 2>/dev/null)
    if [ "$got" != "$C/bin/$name" ]; then
      echo "ABORT $CASE: '$name' resolves to '${got:-nothing}', not its stub; refusing to run" >&2
      exit 99
    fi
  done
}

make_common_stubs() {
  local name
  # Every stub records that it ran, and acts on nothing.
  for name in $SHADOWED; do stub "$name" "echo \"$name \$*\" >> \"\$FAKE_LOG\"; exit 1"; done
  # launchctl answers as launchd does in a GUI terminal with no such job loaded.
  stub launchctl 'echo "launchctl $*" >> "$FAKE_LOG"; case "$1" in managername) echo Aqua; exit 0 ;; print) exit 113 ;; esac; exit 1'
}

any_exists() { local f; for f in "$@"; do [ -e "$f" ] && return 0; done; return 1; }

mode_of() { "$PY3" -c 'import os, sys; print(oct(os.stat(sys.argv[1]).st_mode & 0o777))' "$1"; }

# A LaunchAgent at the path the tools read, from a JSON dict of its keys.
write_plist() { # json
  mkdir -p "$H/Library/LaunchAgents"
  "$PY3" - "$H/Library/LaunchAgents/$TEST_LABEL.plist" "$1" "$TEST_LABEL" <<'PY'
import json, plistlib, sys
body = {"Label": sys.argv[3]}
body.update(json.loads(sys.argv[2]))
with open(sys.argv[1], "wb") as f:
    plistlib.dump(body, f)
PY
}

# --- assertions ---------------------------------------------------------------
ok() { PASS=$((PASS + 1)); }
bad() {
  FAILED=$((FAILED + 1)); FAIL_LIST="$FAIL_LIST $CASE"
  echo "  FAIL $CASE: $1"
}
expect_rc() { [ "$RC" = "$1" ] && ok || bad "exit $RC, want $1"; }
expect_out() { grep -Fq -- "$1" "$C/out" && ok || bad "output lacks: $1"; }
expect_no_out() { grep -Fq -- "$1" "$C/out" && bad "output has: $1" || ok; }
# A whole line of output, for a command printed for a person to copy.
expect_line() { grep -Fxq -- "$1" "$C/out" && ok || bad "output lacks the line: $1"; }
expect_log() { grep -Eq -- "$1" "$C/log" && ok || bad "log lacks /$1/"; }
expect_no_log() { grep -Eq -- "$1" "$C/log" && bad "log has /$1/" || ok; }
expect_file() { [ -f "$1" ] && ok || bad "no file at $1"; }
expect_no_file() { [ -e "$1" ] && bad "$1 exists" || ok; }
expect_mode() { local got; got=$(mode_of "$1" 2>/dev/null); [ "$got" = "$2" ] && ok || bad "$1 has mode '$got', want $2"; }

begin() { # case name; returns 1 when filtered out
  CASE="$1"
  case "$FILTER" in
    "") ;;
    =*) [ "$CASE" = "${FILTER#=}" ] || return 1 ;;
    *) [ "${CASE#*"$FILTER"}" != "$CASE" ] || return 1 ;;
  esac
  C="$T/$CASE"
  H="$C/home"
  mkdir -p "$C/bin" "$C/tmp" "$H"
  : > "$C/log"
  make_common_stubs
  return 0
}

finish() {
  if grep -Eq -- "$LIVE_NAMES" "$C/log" 2>/dev/null; then
    bad "a stub was handed the live job's label or port: $(grep -Em1 -- "$LIVE_NAMES" "$C/log")"
  fi
  if [ -n "$FAIL_LIST" ] && [ "${FAIL_LIST##* }" = "$CASE" ]; then
    echo "  --- $CASE output (tail) ---"; tail -25 "$C/out" | sed 's/^/  | /'
    echo "  --- $CASE log (tail) ---"; tail -15 "$C/log" | sed 's/^/  | /'
  else
    echo "  ok   $CASE"
  fi
}

run_sandboxed() { # env-assignments... -- command...
  local envs=(SUBROUTER_LABEL="$TEST_LABEL") e
  while [ $# -gt 0 ] && [ "$1" != -- ]; do envs+=("$1"); shift; done
  shift
  for e in "${envs[@]}"; do case "$e" in PATH=*) assert_shadowed "${e#PATH=}" ;; esac; done
  if [ -n "$SANDBOX" ]; then
    env -i "${envs[@]}" sandbox-exec -p "$SANDBOX" "$@" > "$C/out" 2>&1
  else
    env -i "${envs[@]}" "$@" > "$C/out" 2>&1
  fi
  RC=$?
}

# The PATH, HOME and logs every tool runs with, then any extra assignments.
run_tool() { # tool [env-assignments...] [-- args...]
  local tool="$1" envs=() args=()
  shift
  while [ $# -gt 0 ] && [ "$1" != -- ]; do envs+=("$1"); shift; done
  [ $# -gt 0 ] && { shift; args=("$@"); }
  run_sandboxed PATH="$C/bin:/usr/bin:/bin:/usr/sbin:/sbin" HOME="$H" TMPDIR="$C/tmp" FAKE_LOG="$C/log" \
    ${envs[@]+"${envs[@]}"} -- "$PY3" "$tool" ${args[@]+"${args[@]}"}
}

echo "== the harness"

# What finish prints for a case named probe whose stubs logged this line.
finish_on() { # stub log line
  (C="$C/probe"; CASE=probe; FAIL_LIST=""; mkdir -p "$C"; : > "$C/out"; printf '%s\n' "$1" > "$C/log"; finish)
}

if begin harness-fails-a-stub-handed-the-live-job; then
  for line in "launchctl bootout gui/501/ai.manaflow.subrouter" \
    "claude -p | settings-file=none env=none base=http://127.0.0.1:31415 token=daemon"; do
    case "$(finish_on "$line")" in
      *"FAIL probe: a stub was handed the live job's label or port: $line"*) ok ;;
      *) bad "finish passed a case whose stub logged: $line" ;;
    esac
  done
  # Calibration: the label and port the tools get here pass.
  for line in "launchctl bootout gui/501/$TEST_LABEL" \
    "claude -p | settings-file=none env=none base=http://127.0.0.1:1 token=daemon"; do
    [ "$(finish_on "$line")" = "  ok   probe" ] && ok || bad "finish failed a case whose stub logged: $line"
  done
  finish
fi

# --- subrouter-unbrick --------------------------------------------------------
# A client pointed at a daemon that no longer answers has no login to fall
# back on; unbrick takes it off, from the paths the Go writers use.
UNBRICK="$OPS/bin/subrouter-unbrick"
run_unbrick() { run_tool "$UNBRICK" "$@"; }
claude_env() { # settings.json -> its env keys, sorted, one line
  "$PY3" -c 'import json, sys; print(" ".join(sorted((json.load(open(sys.argv[1])).get("env") or {}))))' "$1"
}
routed_settings() { # path
  mkdir -p "$(dirname "$1")"
  printf '{"env": {"ANTHROPIC_BASE_URL": "http://127.0.0.1:31415", "ANTHROPIC_AUTH_TOKEN": "local-proxy-token-value", "AWS_PROFILE": "me"}, "model": "opus"}\n' > "$1"
}
routed_codex() { # path
  mkdir -p "$(dirname "$1")"
  cat > "$1" <<'TOML'
model = "gpt-5"
openai_base_url = "http://127.0.0.1:31415/v1"
chatgpt_base_url = "http://127.0.0.1:31415/backend-api"
experimental_realtime_ws_base_url = "ws://127.0.0.1:31415/v1"
experimental_realtime_webrtc_call_base_url = "http://127.0.0.1:31415/v1"
TOML
}
active_codex_keys() { grep -cE '^[a-z_]*base_url *=' "$1"; }

echo "== subrouter-unbrick"

if begin unbrick-removes-only-the-anthropic-keys; then
  routed_settings "$H/.claude/settings.json"
  run_unbrick
  expect_rc 0; expect_out "removed ['ANTHROPIC_BASE_URL', 'ANTHROPIC_AUTH_TOKEN']"
  [ "$(claude_env "$H/.claude/settings.json")" = AWS_PROFILE ] && ok || bad "env is '$(claude_env "$H/.claude/settings.json")', want only AWS_PROFILE"
  "$PY3" -c 'import json, sys; sys.exit(json.load(open(sys.argv[1])).get("model") != "opus")' "$H/.claude/settings.json" \
    && ok || bad "a setting outside env was lost"
  any_exists "$H/.claude/settings.json.subrouter-bak-"* && ok || bad "no backup was taken"
  finish
fi

if begin unbrick-disables-every-codex-routing-key; then
  # The four keys cmd/subrouter/codex_config.go writes, and nothing else.
  routed_codex "$H/.codex/config.toml"
  run_unbrick
  expect_rc 0; expect_out "disabled 4 line(s)"
  [ "$(active_codex_keys "$H/.codex/config.toml")" = 0 ] && ok || bad "a base URL is still active"
  grep -qx 'model = "gpt-5"' "$H/.codex/config.toml" && ok || bad "an unrelated key was touched"
  grep -qx '# disabled-by-unbrick experimental_realtime_webrtc_call_base_url = "http://127.0.0.1:31415/v1"' "$H/.codex/config.toml" \
    && ok || bad "the webrtc key was not commented out in place"
  finish
fi

if begin unbrick-follows-claude-config-dir-and-codex-home; then
  # The directories the clients and `sr setup` read, not ~/.claude and ~/.codex.
  routed_settings "$C/claude/settings.json"; routed_codex "$C/codex/config.toml"
  routed_settings "$H/.claude/settings.json"; cp "$H/.claude/settings.json" "$C/home-before.json"
  run_unbrick CLAUDE_CONFIG_DIR="$C/claude" CODEX_HOME="$C/codex"
  expect_rc 0
  [ "$(claude_env "$C/claude/settings.json")" = AWS_PROFILE ] && ok || bad "CLAUDE_CONFIG_DIR's settings.json still routes"
  [ "$(active_codex_keys "$C/codex/config.toml")" = 0 ] && ok || bad "CODEX_HOME's config.toml still routes"
  cmp -s "$H/.claude/settings.json" "$C/home-before.json" && ok || bad "~/.claude/settings.json was changed"
  finish
fi

if begin unbrick-reports-shell-exports-and-edits-none; then
  # With settings.json clean, an exported base URL routes Claude Code. It is
  # named, never edited.
  printf 'alias ll="ls -l"\nexport ANTHROPIC_BASE_URL=http://127.0.0.1:31415\n' > "$H/.zshrc"
  cp "$H/.zshrc" "$C/zshrc-before"
  run_unbrick
  expect_rc 0
  expect_out "~/.zshrc:2: export ANTHROPIC_BASE_URL=http://127.0.0.1:31415"
  expect_out "those shell exports ARE the problem"
  cmp -s "$H/.zshrc" "$C/zshrc-before" && ok || bad "~/.zshrc was edited"
  finish
fi

if begin unbrick-leaves-a-settings-json-it-cannot-read; then
  # A settings.json it cannot rewrite is left for a person, and the rest of the
  # repair still runs: Codex and the shell are checked too.
  mkdir -p "$H/.claude"
  for body in '[]' '{"env": "x"}' '{"env": ["ANTHROPIC_BASE_URL"]}'; do
    printf '%s\n' "$body" > "$H/.claude/settings.json"; cp "$H/.claude/settings.json" "$C/before.json"
    routed_codex "$H/.codex/config.toml"
    run_unbrick
    expect_rc 0; expect_out "is not a JSON object with an object \"env\"; fix it by hand"; expect_no_out "Traceback"
    [ "$(active_codex_keys "$H/.codex/config.toml")" = 0 ] && ok || bad "config.toml was not repaired after '$body'"
    expect_out "shell:   clean"
    cmp -s "$H/.claude/settings.json" "$C/before.json" && ok || bad "settings.json '$body' was changed"
  done
  finish
fi

if begin unbrick-leaves-a-gateway-that-is-not-subrouters; then
  # It took out any address, a company's gateway too, and called that "back on its own login".
  mkdir -p "$H/.claude" "$H/.codex" "$H/.subrouter"
  printf '{"env": {"ANTHROPIC_BASE_URL": "https://gateway.example.com", "ANTHROPIC_AUTH_TOKEN": "theirs"}}\n' > "$H/.claude/settings.json"
  printf 'openai_base_url = "https://gateway.example.com/v1"\nchatgpt_base_url = "http://127.0.0.1:31415/backend-api"\n' > "$H/.codex/config.toml"
  cp "$H/.claude/settings.json" "$C/settings-before"
  run_unbrick
  expect_rc 0; expect_out "goes to https://gateway.example.com, which is not subrouter's; left alone"; expect_out "disabled 1 line(s)"
  cmp -s "$H/.claude/settings.json" "$C/settings-before" && ok || bad "the gateway was taken out of settings.json"
  grep -qx 'openai_base_url = "https://gateway.example.com/v1"' "$H/.codex/config.toml" && ok || bad "the gateway was taken out of config.toml"
  # A box is subrouter's, wherever it is.
  printf '{"boxes": {"box": {"address": "https://203.0.113.10:31416"}}}\n' > "$H/.subrouter/config.json"
  sed -i.old 's/gateway.example.com/203.0.113.10:31416/' "$H/.claude/settings.json"; rm "$H/.claude/settings.json.old"
  run_unbrick
  expect_rc 0; [ -z "$(claude_env "$H/.claude/settings.json")" ] && ok || bad "a box's address was left"
  finish
fi

if begin unbrick-reads-an-address-as-a-person-writes-it; then
  # Without its http:// the daemon's own address counted as a stranger's, and stayed. One that is none ended in a traceback
  # before Codex was looked at.
  mkdir -p "$H/.claude" "$H/.codex"
  printf '{"env": {"ANTHROPIC_BASE_URL": "localhost:31415"}}\n' > "$H/.claude/settings.json"
  printf 'openai_base_url = "127.0.0.1:31415/v1"\nchatgpt_base_url = "gateway.example.com:31415"\n' > "$H/.codex/config.toml"
  run_unbrick
  expect_rc 0; [ -z "$(claude_env "$H/.claude/settings.json")" ] && ok || bad "localhost:31415 was left in settings.json"
  expect_out "disabled 1 line(s)"; expect_out "goes to gateway.example.com:31415, which is not subrouter's; left alone"
  printf '{"env": {"ANTHROPIC_BASE_URL": "http://[::1"}}\n' > "$H/.claude/settings.json"; routed_codex "$H/.codex/config.toml"
  run_unbrick
  expect_rc 0; expect_no_out "Traceback"; expect_out "goes to http://[::1, which is not subrouter's; left alone"
  [ "$(active_codex_keys "$H/.codex/config.toml")" = 0 ] && ok || bad "config.toml was not repaired after an address that is none"
  finish
fi

if begin unbrick-check-touches-nothing; then
  routed_settings "$H/.claude/settings.json"; routed_codex "$H/.codex/config.toml"
  cp "$H/.claude/settings.json" "$C/settings-before"; cp "$H/.codex/config.toml" "$C/codex-before"
  run_unbrick -- --check
  expect_rc 0; expect_out "would remove"; expect_out "would disable 4 line(s)"; expect_out "--check: nothing was modified."
  cmp -s "$H/.claude/settings.json" "$C/settings-before" && ok || bad "settings.json changed under --check"
  cmp -s "$H/.codex/config.toml" "$C/codex-before" && ok || bad "config.toml changed under --check"
  any_exists "$H/.claude/settings.json.subrouter-bak-"* "$H/.codex/config.toml.subrouter-bak-"* && bad "--check took a backup" || ok
  finish
fi

if begin unbrick-restore-puts-back-the-newest-backup; then
  routed_settings "$H/.claude/settings.json"; routed_codex "$H/.codex/config.toml"
  cp "$H/.claude/settings.json" "$C/settings-before"; cp "$H/.codex/config.toml" "$C/codex-before"
  printf '{"env": {"OLDER": "1"}}\n' > "$H/.claude/settings.json.subrouter-bak-20200101-000000"
  run_unbrick
  run_unbrick -- --restore
  expect_rc 0
  cmp -s "$H/.claude/settings.json" "$C/settings-before" && ok || bad "settings.json is not the newest backup"
  cmp -s "$H/.codex/config.toml" "$C/codex-before" && ok || bad "config.toml is not the newest backup"
  finish
fi

# --- subrouter-quickstart -----------------------------------------------------
# The laptop bootstrap. The driver loads the script as a module and replaces
# its probes of this machine: daemon_alive (FAKE_DAEMON_UP=1 is a daemon
# that answers, FAKE_DAEMON_FILE one that answers once that file exists), the accounts
# route (FAKE_ACCOUNTS is its JSON body), and claude_turn
# (FAKE_TURN=ok|fail|timeout; unset, the real probe runs the fake `claude`
# that stub_claude describes). FAKE_QS_CALL runs one phase alone:
# configure_peer (phase 3's peer step, as it runs after setup), cutover (phase
# 6) or install (phase 3). FAKE_QS_BIN stands in for phase 2's build,
# FAKE_QS_STUB="<phase> ..." makes those phases print their name and return,
# FAKE_CWD is the directory the script runs from, and FAKE_TIMEOUT_CAP=N cuts
# every timeout the script gives a command to N seconds. Waits do not sleep.
# SUBROUTER_LOCAL_BASE_URL points every other request at a closed port, so the
# daemon on this machine never answers for a case.
QUICKSTART="$OPS/bin/subrouter-quickstart"
SETTINGS_REL=".claude/settings.json"
MODGO=$(sed -n 's/^go //p' "$ROOT/go.mod" | head -1)
PEER_URL="https://box.example.com:31416"
# `claude -p` against a fake daemon on 127.0.0.1:1. A turn takes the process
# env, then settings.json's env, then a --settings file's, each over the one
# before, as Claude Code 2.1.330 does. A turn whose base URL is not the daemon
# is answered elsewhere: the marker, and no line in the daemon's log. One that
# reaches it needs FAKE_DAEMON_TOKEN (the local proxy token by default) and is
# served as FAKE_SERVE says: local (a proxy request line), rotated (that line
# in LOG.1 only), peer (a remote-pool line, no account), error (the line, then
# an upstream error and no marker) or elsewhere (it never reaches the daemon).
# Each call appends what it was given to FAKE_LOG.
stub_claude() {
  { printf '#!%s\n' "$PY3"; cat <<'PY'; } > "$C/bin/claude"
import json, os, stat, sys, time
argv = sys.argv[1:]
flag = argv[argv.index("--settings") + 1] if "--settings" in argv else None
env = dict(os.environ)
user = os.path.join(os.environ.get("CLAUDE_CONFIG_DIR") or os.path.expanduser("~/.claude"), "settings.json")
for path in (user, flag):
    if path and os.path.isfile(path):
        env.update(json.load(open(path)).get("env") or {})
base = str(env.get("ANTHROPIC_BASE_URL") or "").rstrip("/")
token = env.get("ANTHROPIC_AUTH_TOKEN") or ""
want = os.environ.get("FAKE_DAEMON_TOKEN", "local-proxy-token-value")
with open(os.environ["FAKE_LOG"], "a") as log:
    log.write("claude %s | settings-file=%s env=%s base=%s token=%s\n" % (
        " ".join(argv),
        oct(stat.S_IMODE(os.stat(flag).st_mode)) if flag and os.path.isfile(flag) else "none",
        ",".join(sorted(k for k in os.environ if k.startswith("ANTHROPIC_"))) or "none",
        base or "unset",
        "daemon" if token == want else "other" if token else "unset"))
serve = os.environ.get("FAKE_SERVE", "local")
if base != "http://127.0.0.1:1" or serve == "elsewhere":
    print("subrouter-ok")
    sys.exit(0)
if token != want:
    print('API Error: 401 {"error": "invalid local proxy token"}', file=sys.stderr)
    sys.exit(1)
now = time.strftime("%Y/%m/%d %H:%M:%S")
if serve == "peer":
    line = f"{now} INFO serving from remote pool remote=box agent=claude status=200 target_account=acct-2 served_account=acct-2\n"
else:
    line = f"{now} INFO proxy request agent=claude session=s1 account=acct-1 method=POST path=/v1/messages\n"
daemon_log = os.path.expanduser("~/Library/Logs/subrouter.err.log") + (".1" if serve == "rotated" else "")
os.makedirs(os.path.dirname(daemon_log), exist_ok=True)
with open(daemon_log, "a") as out:
    out.write(line)
if serve == "error":
    print("API Error: 529 Overloaded", file=sys.stderr)
    sys.exit(1)
print("subrouter-ok")
PY
  chmod 755 "$C/bin/claude"
}
qs_setup() {
  mkdir -p "$H/Library/LaunchAgents"
  # The real go is not on the harness PATH. This one answers as Go 1.21+ does:
  # inside a module, and unless GOTOOLCHAIN=local, `go version` reports the
  # toolchain go.mod names (it would fetch it); anywhere else, the local one
  # (FAKE_LOCAL_GO). `go version -m` reads `# vcs.*=` lines from a fake binary.
  # FAKE_GO_HANG=1 is a fetch that stalls.
  stub go '
case "$1" in
  version)
    if [ "${2:-}" = -m ]; then sed -n "s/^# \(vcs\.[a-z]*=.*\)/	build	\1/p" "$3"; exit 0; fi
    if [ -f go.mod ] && [ -n "${FAKE_GO_HANG:-}" ]; then exec /bin/sleep 30; fi
    if [ -f go.mod ] && [ "${GOTOOLCHAIN:-auto}" != local ]; then v="go$(sed -n "s/^go //p" go.mod)"; else v="${FAKE_LOCAL_GO:-go1.26.0}"; fi
    if [ -f go.mod ] && [ -n "${FAKE_GO_FETCH_FAILS:-}" ]; then echo "go: download $v for darwin/arm64: toolchain not available" >&2; exit 1; fi
    echo "go version $v darwin/arm64" ;;
  env) echo "${GOTOOLCHAIN:-auto}" ;;
  *) exit 2 ;;
esac'
  echo "peer-proxy-token" > "$C/peer-token"
  stub_claude
  cat > "$C/qs-driver.py" <<'PY'
import importlib.machinery, importlib.util, json, os, sys
sys.dont_write_bytecode = True  # no __pycache__ beside the script in the checkout
loader = importlib.machinery.SourceFileLoader("quickstart", sys.argv[1])
qs = importlib.util.module_from_spec(importlib.util.spec_from_loader("quickstart", loader))
loader.exec_module(qs)
# Phase 1 refuses anything but macOS. Every command a case can reach is a stub,
# so each case runs as on macOS, on any OS. FAKE_PLATFORM names another.
sys.platform = os.environ.get("FAKE_PLATFORM", "darwin")
qs.daemon_alive = lambda: os.environ.get("FAKE_DAEMON_UP") == "1" or os.path.exists(os.environ.get("FAKE_DAEMON_FILE", "/nonexistent"))
if os.environ.get("FAKE_ACCOUNTS"):
    real_get_json = qs.get_json
    def get_json(path, token=None, timeout=5):
        if path == "/_subrouter/accounts":
            return json.loads(os.environ["FAKE_ACCOUNTS"])
        return real_get_json(path, token, timeout)
    qs.get_json = get_json
qs.time.sleep = lambda seconds: None
if os.environ.get("FAKE_TURN") == "timeout":
    def timed_out(settings_env=None):
        raise qs.subprocess.TimeoutExpired(["claude", "-p", "fake"], 180)
    qs.claude_turn = timed_out
elif os.environ.get("FAKE_TURN"):
    served = os.environ["FAKE_TURN"] == "ok"
    qs.claude_turn = lambda settings_env=None: (served, "" if served else "fake: no turn served", "local:fake" if served else None)
if os.environ.get("FAKE_QS_BIN"):
    qs.BIN = os.environ["FAKE_QS_BIN"]
for name in os.environ.get("FAKE_QS_STUB", "").split():
    setattr(qs, name, lambda *a, _name=name, **k: print(f"  (stubbed {_name})"))
if os.environ.get("FAKE_CWD"):
    os.chdir(os.environ["FAKE_CWD"])
if os.environ.get("FAKE_TIMEOUT_CAP"):
    cap, real_run = float(os.environ["FAKE_TIMEOUT_CAP"]), qs.run
    qs.run = lambda argv, **kw: real_run(argv, **(dict(kw, timeout=min(kw["timeout"], cap)) if "timeout" in kw else kw))
sys.argv = sys.argv[1:]
call = os.environ.get("FAKE_QS_CALL")
if call:
    try:
        if call == "configure_peer":
            qs.configure_peer({"url": "https://box.example.com:31416", "token_file": "/peer-token", "fingerprint": "ab12"}, False)
        elif call == "cutover":
            qs.cutover(False)
        elif call == "install":
            qs.install(False, None)
    except qs.Stop as stop:
        print(f"STOPPED: {stop}")
        sys.exit(stop.code)
    sys.exit(0)
sys.exit(qs.main(sys.argv[1:]))
PY
}
run_qs() { # extra env assignments... [-- script args]; --check --peer ... unless `--` is given
  local envs=() args=(--check --peer "$PEER_URL" --peer-fingerprint ab12 --peer-token-file "$C/peer-token")
  while [ $# -gt 0 ] && [ "$1" != -- ]; do envs+=("$1"); shift; done
  if [ $# -gt 0 ]; then shift; args=("$@"); fi
  run_tool "$C/qs-driver.py" SUBROUTER_LOCAL_BASE_URL=http://127.0.0.1:1 ${envs[@]+"${envs[@]}"} \
    -- "$QUICKSTART" ${args[@]+"${args[@]}"}
}
# A whole run from phase 4, with one local account and the real probes.
run_qs_turns() { run_qs FAKE_QS_STUB="preflight build install" FAKE_ACCOUNTS='[{"id": "acct-1"}]' "$@"; }
# What the Nth `claude` call was given, as the fake records it.
claude_call() { grep '^claude ' "$C/log" | sed -n "${1}p"; }
qs_token() { # [a box]
  mkdir -p "$H/.subrouter"
  printf '{"token": "local-proxy-token-value", "boxes": [%s]}\n' "${1:-}" > "$H/.subrouter/config.json"
}
# settings.json's env.ANTHROPIC_BASE_URL, "unset", or "absent" for no file.
qs_base_url() { # [settings.json]
  "$PY3" -c 'import json, os, sys
p = sys.argv[1]
print(((json.load(open(p)).get("env") or {}).get("ANTHROPIC_BASE_URL") or "unset") if os.path.exists(p) else "absent")' "${1:-$H/$SETTINGS_REL}"
}
expect_base_url() { # want [settings.json]
  local got; got=$(qs_base_url "${2:-}")
  [ "$got" = "$1" ] && ok || bad "settings.json ANTHROPIC_BASE_URL is '$got', want '$1'"
}
# settings.json's env.CLAUDE_CODE_PROMPT_CACHE_TTL, or "unset".
expect_ttl() { # want why
  local got
  got=$("$PY3" -c 'import json, sys; print((json.load(open(sys.argv[1])).get("env") or {}).get("CLAUDE_CODE_PROMPT_CACHE_TTL", "unset"))' "$H/$SETTINGS_REL")
  [ "$got" = "$1" ] && ok || bad "$2: CLAUDE_CODE_PROMPT_CACHE_TTL is '$got', want '$1'"
}
fake_binary() { # path [extra lines]
  mkdir -p "$(dirname "$1")"
  printf '#!/bin/bash\n# fake subrouter\n%s\n' "${2:-}" > "$1"; chmod 755 "$1"
}

echo "== subrouter-quickstart"

if begin quickstart-refuses-off-macos; then
  # launchd is the daemon's supervisor here, so phase 1 stops anywhere else,
  # before the build, and names the Linux box's deploy.
  qs_setup; run_qs FAKE_PLATFORM=linux --
  expect_rc 1; expect_out "this script is macOS-only (launchd); for a Linux box see ops/deploy/lightsail/"
  expect_no_out "== 2/6"; expect_no_log "^make"; expect_no_log "launchctl"
  finish
fi

if begin quickstart-peer-needs-a-token-file; then
  # The token comes from a file only: argv is readable through ps.
  qs_setup; run_qs -- --check --peer "$PEER_URL" --peer-fingerprint ab12
  expect_rc 2; expect_out "--peer needs --peer-token-file"; expect_no_out "== 1/6"
  : > "$C/empty-token"
  run_qs -- --check --peer "$PEER_URL" --peer-fingerprint ab12 --peer-token-file "$C/empty-token"
  expect_rc 2; expect_out "$C/empty-token is empty"; expect_no_out "== 1/6"
  finish
fi

if begin quickstart-peer-https-needs-a-fingerprint; then
  # An unpinned client fails CA validation against the box's self-signed
  # listener. Refused at the command line, before phase 3's setup installs a
  # daemon that its peer step would then refuse to peer.
  qs_setup
  run_qs -- --check --peer "$PEER_URL" --peer-token-file "$C/peer-token"
  expect_rc 2; expect_out "an https peer is self-signed"; expect_no_out "== 1/6"
  # A plain-http tailnet peer needs no pin.
  run_qs -- --check --peer http://100.64.0.1:31415 --peer-token-file "$C/peer-token"
  expect_rc 0; expect_out "box add box --address http://100.64.0.1:31415 --token-file $C/peer-token"; expect_no_out "--pin"
  finish
fi

if begin quickstart-peer-check-says-the-command; then
  qs_setup; run_qs
  expect_rc 0
  expect_out "box add box --address $PEER_URL --token-file $C/peer-token --pin ab12"
  expect_out "--check: nothing was modified"
  finish
fi

if begin quickstart-a-box-is-a-pool; then
  # A box that takes turns, which the daemon knows already, is a pool as --peer
  # is. One for commands alone is none. The settings are those of the daemon: of
  # the state dir that its plist names, or its worker's config over that, never
  # this shell's.
  box='{"name": "box", "address": "https://box.example.com:31416", "token": "srk_peer"}'
  qs_setup; qs_token "$box"
  run_qs_turns FAKE_ACCOUNTS='[]' FAKE_SERVE=peer --
  expect_rc 0; expect_out "pool:    0 local accounts, which is fine: the peer is the pool"; expect_out "served:  a full turn -- peer"
  mkdir -p "$H/plists" "$H/workers"; mv "$H/.subrouter/config.json" "$H/plists/"; : > "$C/log"
  run_qs_turns FAKE_ACCOUNTS='[]' FAKE_SERVE=peer SUBROUTER_STATE_DIR="$H/plists" --
  expect_rc 3; expect_out "the pool is empty"; expect_no_log "^claude "
  write_plist "{\"EnvironmentVariables\": {\"HOME\": \"$H\", \"SUBROUTER_STATE_DIR\": \"$H/plists\"}}"
  run_qs_turns FAKE_ACCOUNTS='[]' FAKE_SERVE=peer --
  expect_rc 0; expect_out "the peer is the pool"
  mv "$H/plists/config.json" "$H/workers/"
  printf '{"args": ["serve"], "env": {"SUBROUTER_STATE_DIR": "%s"}}\n' "$H/workers" > "$C/worker-config.json"
  write_plist "{\"ProgramArguments\": [\"$H/bin/subrouter-supervisor\", \"supervise\", \"--worker-config\", \"$C/worker-config.json\", \"--\", \"serve\"], \"EnvironmentVariables\": {\"HOME\": \"$H\", \"SUBROUTER_STATE_DIR\": \"$H/plists\"}}"
  run_qs_turns FAKE_ACCOUNTS='[]' FAKE_SERVE=peer --
  expect_rc 0; expect_out "the peer is the pool"
  rm "$H/Library/LaunchAgents/"*; qs_token "$(printf %s "$box" | sed 's/"token"/"admin_token"/')"
  run_qs_turns FAKE_ACCOUNTS='[]' FAKE_SERVE=peer --
  expect_rc 3; expect_out "the pool is empty"
  finish
fi

if begin quickstart-peer-step-adds-the-box; then
  # It is one `sr box add` that names the token's file, and no
  # restart. What the command refuses with is what the run stops with.
  qs_setup; write_plist "{\"EnvironmentVariables\": {\"HOME\": \"$H\"}}"
  fake_binary "$C/new" 'echo "$*" >> "$FAKE_LOG"; [ -z "${FAKE_BOX_REFUSED:-}" ] || { echo "sr: the pin is not one" >&2; exit 1; }; echo "Added box"'
  run_qs FAKE_QS_CALL=configure_peer FAKE_QS_BIN="$C/new"
  expect_rc 0; expect_out "peer:    Added box"; expect_no_log "launchctl"
  expect_log "^box add box --address https://box.example.com:31416 --token-file /peer-token --pin ab12$"
  run_qs FAKE_QS_CALL=configure_peer FAKE_QS_BIN="$C/new" FAKE_BOX_REFUSED=1
  expect_rc 1; expect_out "sr: the pin is not one"
  finish
fi

if begin quickstart-preflight-refuses-shell-exports; then
  # An exported base URL or token routes everything that shell starts and
  # outlives a rollback, so phase 1 names the line and stops.
  qs_setup
  printf 'alias ll="ls -l"\nexport ANTHROPIC_AUTH_TOKEN=whatever\n' > "$H/.zprofile"
  run_qs -- --check
  expect_rc 1; expect_out "~/.zprofile:2: export ANTHROPIC_AUTH_TOKEN=whatever"
  expect_out "delete those export lines first"; expect_no_out "== 2/6"
  finish
fi

if begin quickstart-preflight-refuses-a-broken-settings-json; then
  # Phase 6 rewrites settings.json, so one that is not a JSON object with an
  # object env stops the run in phase 1, before anything is built or installed.
  qs_setup; mkdir -p "$H/.claude"
  for body in '{"env": {"A": 1},}' '[]' '{"env": "x"}'; do
    printf '%s\n' "$body" > "$H/$SETTINGS_REL"
    run_qs -- --check
    expect_rc 1; expect_out "$H/$SETTINGS_REL is not"; expect_no_out "== 2/6"; expect_no_out "Traceback"
  done
  # Phase 6 reads it again and stops the same way, having written nothing.
  qs_token; cp "$H/$SETTINGS_REL" "$C/before.json"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 1; expect_out "$H/$SETTINGS_REL is not"; expect_no_out "Traceback"
  cmp -s "$H/$SETTINGS_REL" "$C/before.json" && ok || bad "settings.json changed"
  any_exists "$H/$SETTINGS_REL.subrouter-bak-"* && bad "a backup was taken" || ok
  finish
fi

if begin quickstart-go-version-read-in-the-module; then
  # Run from a directory without a go.mod, a local Go 1.22 is what `go version`
  # reports, though the build, run in the checkout, fetches what go.mod names.
  qs_setup; run_qs FAKE_CWD="$C" FAKE_LOCAL_GO=go1.22.5 -- --check
  expect_rc 0; expect_out "go:      go version go$MODGO darwin/arm64"
  finish
fi

if begin quickstart-go-local-toolchain-below-go-mod; then
  # GOTOOLCHAIN=local never fetches, so a Go below go.mod cannot build it.
  qs_setup; run_qs FAKE_CWD="$C" FAKE_LOCAL_GO=go1.25.3 GOTOOLCHAIN=local -- --check
  expect_rc 1; expect_out "needs Go $MODGO"; expect_out "go1.25.3"; expect_out "GOTOOLCHAIN=local"
  expect_no_out "== 2/6"
  finish
fi

if begin quickstart-go-failed-fetch-stops; then
  # A fetch that fails prints only its error, and that names the wanted version:
  # it is not a toolchain that is new enough.
  qs_setup; run_qs FAKE_CWD="$C" FAKE_LOCAL_GO=go1.22.5 FAKE_GO_FETCH_FAILS=1 -- --check
  expect_rc 1; expect_out "needs Go $MODGO"; expect_out "toolchain not available"; expect_no_out "== 2/6"
  finish
fi

if begin quickstart-go-stalled-fetch-is-bounded; then
  # --check runs phase 1 too, and `go version` there can be fetching the
  # toolchain go.mod names: a stalled fetch stops the run, it does not hang it.
  qs_setup
  started=$SECONDS
  run_qs FAKE_CWD="$C" FAKE_LOCAL_GO=go1.22.5 FAKE_GO_HANG=1 FAKE_TIMEOUT_CAP=1 -- --check
  took=$((SECONDS - started))
  expect_rc 1; expect_out "timed out"; expect_no_out "== 2/6"
  [ "$took" -lt 20 ] && ok || bad "phase 1 took ${took}s: \`go version\` ran with no time limit"
  finish
fi

if begin quickstart-install-confirms-setup; then
  # setup applies nothing without a person at a terminal unless --yes approves
  # it, and exits 0 either way (cmd/subrouter/sr_setup.go). This fake answers
  # the same way, and its daemon answers only after an applied setup.
  qs_setup
  fake_binary "$C/build/subrouter" 'echo "subrouter $*" >> "$FAKE_LOG"
case " $* " in *" --plan "*) echo "  + Run Subrouter in the background"; exit 0 ;; esac
case " $* " in *" --yes "*) : > "$FAKE_DAEMON_FILE"; echo "daemon healthy"; exit 0 ;; esac
echo "noninteractive terminal: re-run with --yes to apply"; exit 0'
  run_qs FAKE_QS_CALL=install FAKE_QS_BIN="$C/build/subrouter" FAKE_DAEMON_FILE="$C/daemon-up"
  expect_rc 0; expect_out "daemon:  healthy on http://127.0.0.1:1, no client config written"
  # The plan it shows is the change set it applies: no client config either.
  expect_log "^subrouter setup --plan --storage local --no-config$"
  expect_log "^subrouter setup --storage local --no-config --yes$"
  finish
fi

if begin quickstart-upgrade-names-the-stale-daemon; then
  # A daemon already answers, so phase 3 installs nothing: it must say the build
  # phase 2 made is not the one serving, and name the command that installs it.
  qs_setup
  fake_binary "$H/bin/subrouter" "# old build"; fake_binary "$C/build/subrouter" "# new build"
  write_plist "{\"ProgramArguments\": [\"$H/bin/subrouter\", \"serve\"]}"
  run_qs FAKE_QS_CALL=install FAKE_DAEMON_UP=1 FAKE_QS_BIN="$C/build/subrouter"
  expect_rc 0
  expect_out "the daemon runs $H/bin/subrouter, which is not the build phase 2 made"
  expect_line "       $OPS/deploy/macos/deploy-laptop.sh $C/build/subrouter"
  expect_no_log "^subrouter setup"
  finish
fi

if begin quickstart-upgrade-reads-the-supervised-worker; then
  # Under the supervisor the job's program is the supervisor; the build that
  # serves, and that deploy-laptop.sh replaces, is --worker-bin.
  qs_setup
  fake_binary "$H/bin/subrouter-supervisor" "# old build"; fake_binary "$C/build/subrouter" "# new build"
  cp "$C/build/subrouter" "$H/bin/subrouter"
  write_plist "{\"ProgramArguments\": [\"$H/bin/subrouter-supervisor\", \"supervise\", \"--worker-bin\", \"$H/bin/subrouter\", \"--\", \"serve\"]}"
  run_qs FAKE_QS_CALL=install FAKE_DAEMON_UP=1 FAKE_QS_BIN="$C/build/subrouter"
  expect_rc 0; expect_out "already answering"; expect_no_out "deploy-laptop.sh"
  fake_binary "$H/bin/subrouter" "# older worker"
  run_qs FAKE_QS_CALL=install FAKE_DAEMON_UP=1 FAKE_QS_BIN="$C/build/subrouter"
  expect_rc 0; expect_out "the daemon runs $H/bin/subrouter, which is not the build phase 2 made"
  finish
fi

if begin quickstart-upgrade-same-build-is-quiet; then
  # Calibration: the build that is running is not reported as stale.
  qs_setup
  fake_binary "$C/build/subrouter" "# one build"; mkdir -p "$H/bin"; cp "$C/build/subrouter" "$H/bin/subrouter"
  write_plist "{\"ProgramArguments\": [\"$H/bin/subrouter\", \"serve\"]}"
  run_qs FAKE_QS_CALL=install FAKE_DAEMON_UP=1 FAKE_QS_BIN="$C/build/subrouter"
  expect_rc 0; expect_out "already answering"; expect_no_out "deploy-laptop.sh"
  finish
fi

if begin quickstart-upgrade-same-commit-is-quiet; then
  # deploy-laptop.sh re-signs what it installs, so the bytes can differ for one
  # clean commit; that is the same build. A modified tree is not.
  qs_setup
  fake_binary "$H/bin/subrouter" "# vcs.revision=abc123
# vcs.modified=false
# signed by deploy-laptop.sh"
  fake_binary "$C/build/subrouter" "# vcs.revision=abc123
# vcs.modified=false"
  write_plist "{\"ProgramArguments\": [\"$H/bin/subrouter\", \"serve\"]}"
  run_qs FAKE_QS_CALL=install FAKE_DAEMON_UP=1 FAKE_QS_BIN="$C/build/subrouter"
  expect_rc 0; expect_no_out "deploy-laptop.sh"
  fake_binary "$C/build/subrouter" "# vcs.revision=abc123
# vcs.modified=true"
  run_qs FAKE_QS_CALL=install FAKE_DAEMON_UP=1 FAKE_QS_BIN="$C/build/subrouter"
  expect_rc 0; expect_out "deploy/macos/deploy-laptop.sh $C/build/subrouter"
  finish
fi

# settings.json as this run found it, and no backup: phase 6 wrote nothing.
qs_settings_untouched() {
  cmp -s "$H/$SETTINGS_REL" "$C/before.json" && ok || bad "settings.json changed"
  any_exists "$H/$SETTINGS_REL.subrouter-bak-"* && bad "a backup was taken" || ok
}
qs_settings_of_my_own() {
  mkdir -p "$H/.claude"
  printf '{"env": {"AWS_PROFILE": "me"}}\n' > "$H/$SETTINGS_REL"; cp "$H/$SETTINGS_REL" "$C/before.json"
}

if begin quickstart-accounts-empty-pool-needs-a-human; then
  # Never point a client at an empty pool (PATCHES §3). With no account and no
  # peer, phase 4 stops at the step only a person can do, before any probe.
  qs_setup; qs_token; qs_settings_of_my_own
  run_qs_turns FAKE_ACCOUNTS='[]' --
  expect_rc 3; expect_out "the pool is empty, and this is the step that needs a human"
  expect_out "claude addr <name>"; expect_no_out "== 5/6"; expect_no_log "^claude "
  qs_settings_untouched
  # A daemon that does not answer the route has no accounts to offer either.
  run_qs_turns FAKE_ACCOUNTS= --
  expect_rc 3; expect_out "the pool is empty"; expect_no_log "^claude "
  # With --peer the pool is at the other end, so the run goes on.
  run_qs_turns FAKE_ACCOUNTS='[]' FAKE_SERVE=peer -- --peer "$PEER_URL" --peer-fingerprint ab12 --peer-token-file "$C/peer-token"
  expect_rc 0; expect_out "pool:    0 local accounts, which is fine: the peer is the pool"; expect_out "served:  a full turn -- peer"
  run_qs_turns FAKE_ACCOUNTS='[{"id": "a"}, {"id": "b"}]' --
  expect_rc 0; expect_out "pool:    2 local account(s)"
  finish
fi

if begin quickstart-prove-shows-the-token-of-config-json; then
  # The daemon asks this machine's programs for `token` in config.json, which
  # setup writes on a new machine. Without one it asks for none, and Claude
  # Code still wants something there. A file that cannot be read stops phase 5
  # before any probe.
  qs_setup
  run_qs_turns FAKE_DAEMON_TOKEN=subrouter --
  expect_rc 0; expect_out "served:  a full turn -- local:acct-1"
  mkdir -p "$H/.subrouter"; echo '{"token":' > "$H/.subrouter/config.json"; : > "$C/log"
  run_qs_turns --
  expect_rc 1; expect_out "$H/.subrouter/config.json cannot be read"; expect_no_log "^claude "
  qs_token
  run_qs_turns --
  expect_rc 0; expect_out "served:  a full turn -- local:acct-1"
  finish
fi

if begin quickstart-prove-needs-a-fresh-log-line; then
  # A reply alone proves nothing: Claude Code answers on its own login too. The
  # proof is a line the daemon logged for this turn, and a machine that served
  # before has old lines of both shapes. Without a fresh one the run stops
  # before phase 6 writes anything.
  qs_setup; qs_token; qs_settings_of_my_own
  run_qs_turns FAKE_SERVE=elsewhere --
  expect_rc 1; expect_out "nothing fresh in the log -- it did NOT go through the daemon"; expect_no_out "== 6/6"
  mkdir -p "$H/Library/Logs"
  for old in "proxy request agent=claude session=s0 account=acct-old" "serving from remote pool remote=box agent=claude"; do
    printf '2020/01/01 00:00:00 INFO %s\n' "$old" > "$H/Library/Logs/subrouter.err.log"
    run_qs_turns FAKE_SERVE=elsewhere --
    expect_rc 1; expect_out "nothing fresh in the log"; expect_no_out "== 6/6"
  done
  qs_settings_untouched
  run_qs_turns --
  expect_rc 0; expect_out "served:  a full turn -- local:acct-1"
  expect_out "proved:  a fresh process read settings.json and was served -- local:acct-1"
  finish
fi

if begin quickstart-prove-names-a-quiet-log-level; then
  # Above Info the daemon logs no turn (PATCHES §39), so no proof can be had:
  # the stop names the setting, not a turn that went elsewhere. The fake
  # answers and logs nothing, as such a daemon does.
  qs_setup; qs_token; qs_settings_of_my_own
  for level in warn error; do
    printf '{"token": "local-proxy-token-value", "log_level": "%s"}\n' "$level" > "$H/.subrouter/config.json"
    run_qs_turns FAKE_SERVE=elsewhere --
    expect_rc 1; expect_out "the daemon runs with log_level $level"; expect_out "sr config set log_level info"; expect_no_out "== 6/6"
  done
  qs_settings_untouched
  # Calibration: at Info or below a turn with no line went elsewhere, whatever
  # the old variable says, which nobody reads any more.
  write_plist "{\"EnvironmentVariables\": {\"HOME\": \"$H\", \"SUBROUTER_LOG_LEVEL\": \"warn\"}}"
  for level in info debug; do
    printf '{"token": "local-proxy-token-value", "log_level": "%s"}\n' "$level" > "$H/.subrouter/config.json"
    run_qs_turns FAKE_SERVE=elsewhere --
    expect_rc 1; expect_out "nothing fresh in the log -- it did NOT go through the daemon"; expect_no_out "log_level"
  done
  finish
fi

if begin quickstart-prove-reads-the-rotated-log; then
  # The daemon rotates its log past a cap (PATCHES §39), so the line for a turn
  # can be in LOG.1 alone, at the end of a long file.
  qs_setup; qs_token; mkdir -p "$H/Library/Logs"
  "$PY3" -c 'import sys; open(sys.argv[1], "w").write("2020/01/01 00:00:00 INFO proxy request agent=claude session=s0 account=acct-old\n" * 25000)' \
    "$H/Library/Logs/subrouter.err.log.1"
  run_qs_turns FAKE_SERVE=rotated --
  expect_rc 0; expect_out "served:  a full turn -- local:acct-1"; expect_out "was served -- local:acct-1"
  finish
fi

if begin quickstart-prove-accepts-a-peer-turn; then
  # A turn the daemon hands to its peer logs "serving from remote pool" and no
  # account. That proves the stack too, which is the --peer setup.
  qs_setup; qs_token
  run_qs_turns FAKE_SERVE=peer --
  expect_rc 0; expect_out "served:  a full turn -- peer:acct-2 on box"; expect_out "was served -- peer:acct-2 on box"
  finish
fi

if begin quickstart-prove-needs-the-marker; then
  # The daemon took the turn, and the reply never came (an upstream error):
  # that is no proof. The run stops, names the error, and writes nothing.
  qs_setup; qs_token; qs_settings_of_my_own
  run_qs_turns FAKE_SERVE=error --
  expect_rc 1; expect_out "the daemon did not serve a turn, so the cutover is NOT safe: API Error: 529 Overloaded"
  expect_no_out "== 6/6"
  qs_settings_untouched
  finish
fi

if begin quickstart-prove-goes-through-the-daemon-with-its-token; then
  # A settings.json env beats the environment (PATCHES §29.9.1), so phase 5
  # cannot hand its probe the daemon through the environment: here settings.json
  # routes straight at the box, from a shell that exports a third base URL. The
  # probe still reaches the daemon with its token, the token is never in argv,
  # and nothing is left in TMPDIR.
  qs_setup; qs_token; mkdir -p "$H/.claude"
  printf '{"env": {"ANTHROPIC_BASE_URL": "http://100.64.0.1:31415", "ANTHROPIC_AUTH_TOKEN": "box-token"}}\n' > "$H/$SETTINGS_REL"
  run_qs_turns ANTHROPIC_BASE_URL=http://203.0.113.7:31415 ANTHROPIC_AUTH_TOKEN=shell-token --
  expect_rc 0; expect_out "served:  a full turn -- local:acct-1"
  case "$(claude_call 1)" in
    *"| settings-file=0o600 env=none base=http://127.0.0.1:1 token=daemon") ok ;;
    *) bad "phase 5's probe was given: $(claude_call 1)" ;;
  esac
  grep '^claude ' "$C/log" | grep -q local-proxy-token-value && bad "the token was in claude's argv" || ok
  [ -z "$(ls -A "$C/tmp")" ] && ok || bad "left in TMPDIR: $(ls -A "$C/tmp" | tr '\n' ' ')"
  # Calibration: a daemon that wants another token serves the probe no turn.
  run_qs_turns FAKE_DAEMON_TOKEN=another-token --
  expect_rc 1; expect_out "API Error: 401"
  finish
fi

if begin quickstart-reproof-reads-only-settings-json; then
  # Phase 6 proves the file a fresh `claude` reads. A session already on the
  # daemon exports both routing keys, and the re-proof must not inherit them.
  qs_setup; qs_token
  run_qs_turns ANTHROPIC_BASE_URL=http://127.0.0.1:1 ANTHROPIC_AUTH_TOKEN=local-proxy-token-value --
  expect_rc 0; expect_out "proved:"
  case "$(claude_call 2)" in
    *"| settings-file=none env=none base=http://127.0.0.1:1 token=daemon") ok ;;
    *) bad "phase 6's probe was given: $(claude_call 2)" ;;
  esac
  finish
fi

if begin quickstart-cutover-writes-the-daemon-and-its-token; then
  # Phase 6 points Claude Code at the daemon with the token the daemon enforces
  # (PATCHES §4), keeps every other setting, and asks for the 1-hour cache.
  qs_setup; qs_token; mkdir -p "$H/.claude"
  printf '{"env": {"AWS_PROFILE": "me"}, "model": "opus"}\n' > "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_base_url "http://127.0.0.1:1"
  "$PY3" -c 'import json, sys
d = json.load(open(sys.argv[1]))
e = d["env"]
sys.exit(not (e.get("ANTHROPIC_AUTH_TOKEN") == "local-proxy-token-value" and e.get("AWS_PROFILE") == "me"
              and e.get("CLAUDE_CODE_PROMPT_CACHE_TTL") == "1h" and d.get("model") == "opus"))' "$H/$SETTINGS_REL" \
    && ok || bad "settings.json lacks the token, the 1h cache, or a setting it had"
  any_exists "$H/$SETTINGS_REL.subrouter-bak-"* && ok || bad "no backup of the old settings.json"
  finish
fi

if begin quickstart-local-base-url-in-the-go-form; then
  # The Go CLI's SUBROUTER_LOCAL_BASE_URL carries /v1 (localFallbackBaseURL),
  # and setup writes Claude's base URL without it (codexProxyRootURL), since
  # Claude Code adds /v1 itself. The quickstart takes the same root.
  qs_setup; qs_token
  for url in http://127.0.0.1:1/v1 http://127.0.0.1:1/v1/ http://127.0.0.1:1/backend-api; do
    rm -f "$H/$SETTINGS_REL"
    run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok SUBROUTER_LOCAL_BASE_URL="$url"
    expect_rc 0; expect_base_url "http://127.0.0.1:1"
  done
  finish
fi

if begin quickstart-cutover-keeps-the-token-private; then
  # settings.json now holds the local proxy token, which keeps other local users
  # from spending the pool through 127.0.0.1. It is written 0600 however it was
  # found, as the Go writer does.
  qs_setup; qs_token
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_mode "$H/$SETTINGS_REL" 0o600
  for mode in 600 644; do
    printf '{"env": {"AWS_PROFILE": "me"}}\n' > "$H/$SETTINGS_REL"; chmod "$mode" "$H/$SETTINGS_REL"
    run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
    expect_rc 0; expect_mode "$H/$SETTINGS_REL" 0o600
  done
  finish
fi

if begin quickstart-cutover-respects-a-chosen-cache-ttl; then
  # The 1-hour cache is asked for only when no TTL is chosen yet. Env beats the
  # promptCacheTtl setting, and the user's own export is a choice too, except
  # inside Claude Code, which exports one itself (PATCHES §21).
  qs_setup; qs_token; mkdir -p "$H/.claude"
  printf '{"promptCacheTtl": "5m"}\n' > "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_ttl unset "promptCacheTtl in the file"
  printf '{"env": {"CLAUDE_CODE_PROMPT_CACHE_TTL": ""}}\n' > "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_ttl "" "an empty TTL key in the file"
  printf '{}\n' > "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok CLAUDE_CODE_PROMPT_CACHE_TTL=5m
  expect_rc 0; expect_ttl unset "an exported 5m"
  printf '{}\n' > "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok FORCE_PROMPT_CACHING_5M=
  expect_rc 0; expect_ttl unset "an exported FORCE_PROMPT_CACHING_5M"
  printf '{}\n' > "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok CLAUDE_CODE_PROMPT_CACHE_TTL=1h
  expect_rc 0; expect_ttl 1h "an exported 1h"
  printf '{}\n' > "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok CLAUDECODE=1 CLAUDE_CODE_PROMPT_CACHE_TTL=5m
  expect_rc 0; expect_ttl 1h "an export inside Claude Code"
  finish
fi

if begin quickstart-cutover-follows-claude-config-dir; then
  # The file a fresh `claude` reads, which the re-proof's process reads too.
  qs_setup; qs_token
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok CLAUDE_CONFIG_DIR="$C/claude"
  expect_rc 0; expect_base_url "http://127.0.0.1:1" "$C/claude/settings.json"
  expect_base_url absent
  finish
fi

if begin quickstart-cutover-revert-removes-a-file-it-created; then
  # A Mac with no settings.json: a failed re-proof must leave none, and say so.
  qs_setup; qs_token
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=fail
  expect_rc 1; expect_base_url absent
  expect_out "there was no settings.json before this run"
  finish
fi

if begin quickstart-cutover-revert-ignores-older-backups; then
  # Not the newest backup on disk: this run's starting state, which was no file.
  qs_setup; qs_token; mkdir -p "$H/.claude"
  printf '{"env": {"ANTHROPIC_BASE_URL": "http://100.64.0.1:31415"}}\n' > "$H/$SETTINGS_REL.subrouter-bak-20200101-000000"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=fail
  expect_rc 1; expect_base_url absent
  finish
fi

if begin quickstart-cutover-revert-restores-the-file-byte-for-byte; then
  # Its mode too: 0600 is what the cutover writes, so a 0644 file shows it is put back.
  qs_setup; qs_token; mkdir -p "$H/.claude"
  for mode in 600 644; do
    printf '{\n  "env": {"AWS_PROFILE": "me"},\n  "model": "opus"\n}\n' > "$H/$SETTINGS_REL"
    chmod "$mode" "$H/$SETTINGS_REL"; cp -p "$H/$SETTINGS_REL" "$C/before.json"
    run_qs FAKE_QS_CALL=cutover FAKE_TURN=fail
    expect_rc 1
    cmp -s "$H/$SETTINGS_REL" "$C/before.json" && ok || bad "settings.json differs from what the run found"
    expect_mode "$H/$SETTINGS_REL" "0o$mode"
    expect_out "put back exactly as this run found it"
  done
  finish
fi

if begin quickstart-cutover-linked-settings-json; then
  # A dotfile manager can make settings.json a link into a repo. The cutover
  # writes a file of its own in the link's place, so the token stays out of
  # the repo, and a failed re-proof puts the link back.
  qs_setup; qs_token; mkdir -p "$H/.claude" "$C/dotfiles"
  printf '{"env": {"AWS_PROFILE": "me"}}\n' > "$C/dotfiles/settings.json"; cp "$C/dotfiles/settings.json" "$C/before.json"
  ln -s "$C/dotfiles/settings.json" "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=fail
  expect_rc 1; expect_out "put back exactly as this run found it"
  [ "$(readlink "$H/$SETTINGS_REL")" = "$C/dotfiles/settings.json" ] && ok || bad "settings.json is not the link this run found"
  cmp -s "$C/dotfiles/settings.json" "$C/before.json" && ok || bad "the link's target changed"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_base_url "http://127.0.0.1:1"; expect_out "a file of its own"
  cmp -s "$C/dotfiles/settings.json" "$C/before.json" && ok || bad "the token was written into the link's target"
  # A link whose target is not there yet is put back too.
  rm "$H/$SETTINGS_REL"; ln -s "$C/dotfiles/missing.json" "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=fail
  expect_rc 1; expect_out "put back exactly as this run found it"; expect_no_out "Traceback"
  [ "$(readlink "$H/$SETTINGS_REL")" = "$C/dotfiles/missing.json" ] && ok || bad "the dangling link was not put back"
  finish
fi

if begin quickstart-cutover-revert-on-a-timed-out-reproof; then
  # A re-proof that times out is a failed one: settings.json goes back too. The
  # whole run, so main()'s own handling of the timeout is what is tested.
  qs_setup; qs_token
  run_qs FAKE_QS_STUB="preflight build install accounts prove" FAKE_TURN=timeout --
  expect_rc 1; expect_base_url absent
  expect_out "timed out"; expect_out "there was no settings.json before this run"
  mkdir -p "$H/.claude"; printf '{"env": {"AWS_PROFILE": "me"}}\n' > "$H/$SETTINGS_REL"
  cp -p "$H/$SETTINGS_REL" "$C/before.json"
  run_qs FAKE_QS_STUB="preflight build install accounts prove" FAKE_TURN=timeout --
  expect_rc 1
  cmp -s "$H/$SETTINGS_REL" "$C/before.json" && ok || bad "settings.json differs from what the run found"
  expect_out "put back exactly as this run found it"
  finish
fi

if begin quickstart-rollback-after-fresh-mac-cutover; then
  # A cutover on a Mac with no settings.json, then --rollback: Claude Code goes
  # back to its own login, not "Nothing restored".
  qs_setup; qs_token
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_base_url "http://127.0.0.1:1"
  run_qs -- --rollback
  expect_rc 0; expect_base_url unset; expect_no_out "Nothing restored"
  finish
fi

if begin quickstart-rollback-leaves-codex-alone; then
  # The quickstart never writes config.toml, and its newest backup can be the
  # routed copy unbrick took: --rollback puts back settings.json only.
  qs_setup; qs_token; mkdir -p "$H/.claude" "$H/.codex"
  printf '{"env": {"AWS_PROFILE": "me"}}\n' > "$H/$SETTINGS_REL"
  printf 'model = "gpt-5"\n' > "$H/.codex/config.toml"; cp "$H/.codex/config.toml" "$C/codex-before"
  printf 'openai_base_url = "http://127.0.0.1:31415/v1"\n' > "$H/.codex/config.toml.subrouter-bak-20200101-000000"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0
  run_qs -- --rollback
  expect_rc 0; expect_base_url unset
  cmp -s "$H/.codex/config.toml" "$C/codex-before" && ok || bad "--rollback changed config.toml"
  finish
fi

if begin quickstart-rollback-skips-backups-on-the-daemon; then
  # unbrick backs up the routed settings.json before it takes the keys out, so
  # the newest backup can point at a daemon that is down. --rollback leaves a
  # settings.json that is off the daemon alone, and otherwise restores the
  # newest backup that is off it.
  qs_setup; qs_token; mkdir -p "$H/.claude"
  printf '{"env": {"AWS_PROFILE": "me"}}\n' > "$H/$SETTINGS_REL"; cp "$H/$SETTINGS_REL" "$C/pre-install.json"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_base_url "http://127.0.0.1:1"
  # The cutover was a day earlier, so unbrick's backup is the newer one.
  mv "$H/$SETTINGS_REL.subrouter-bak-"* "$H/$SETTINGS_REL.subrouter-bak-20200101-000000"
  run_unbrick
  expect_rc 0; expect_base_url unset
  printf '{"env": {"AWS_PROFILE": "me"}, "model": "sonnet"}\n' > "$H/$SETTINGS_REL"; cp "$H/$SETTINGS_REL" "$C/edited.json"
  run_qs -- --rollback
  expect_rc 0; expect_base_url unset; expect_out "does not point at"
  cmp -s "$H/$SETTINGS_REL" "$C/edited.json" && ok || bad "--rollback overwrote a settings.json that was off the daemon"
  # The daemon came back and unbrick --restore put the routed file back.
  run_unbrick -- --restore
  expect_rc 0; expect_base_url "http://127.0.0.1:1"
  run_qs -- --rollback
  expect_rc 0; expect_base_url unset
  cmp -s "$H/$SETTINGS_REL" "$C/pre-install.json" && ok || bad "--rollback did not restore the pre-install backup"
  finish
fi

if begin quickstart-rollback-puts-a-link-back; then
  # A cutover over a linked settings.json backs up the link itself, so
  # --rollback and unbrick --restore put the dotfile manager's link back, not
  # a copy of what it pointed at.
  qs_setup; qs_token; mkdir -p "$H/.claude" "$C/dotfiles"
  printf '{"env": {"AWS_PROFILE": "me"}}\n' > "$C/dotfiles/settings.json"; cp "$C/dotfiles/settings.json" "$C/before.json"
  ln -s "$C/dotfiles/settings.json" "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_base_url "http://127.0.0.1:1"; expect_out "--rollback puts the link back"
  run_qs -- --rollback
  expect_rc 0; expect_out "the link to $C/dotfiles/settings.json is back"
  [ "$(readlink "$H/$SETTINGS_REL")" = "$C/dotfiles/settings.json" ] && ok || bad "--rollback did not put the link back"
  cmp -s "$C/dotfiles/settings.json" "$C/before.json" && ok || bad "the link's target changed"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0
  run_unbrick -- --restore
  expect_rc 0
  [ "$(readlink "$H/$SETTINGS_REL")" = "$C/dotfiles/settings.json" ] && ok || bad "unbrick --restore did not put the link back"
  # A link whose target is gone goes back as that link, with no traceback.
  rm "$H/$SETTINGS_REL"; ln -s "$C/dotfiles/missing.json" "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0
  run_qs -- --rollback
  expect_rc 0; expect_no_out "Traceback"
  [ "$(readlink "$H/$SETTINGS_REL")" = "$C/dotfiles/missing.json" ] && ok || bad "--rollback did not put the dangling link back"
  finish
fi

if begin quickstart-rerun-over-a-routed-link; then
  # A link whose target already points at the daemon gets no backup, since
  # --rollback skips one that does. The cutover still makes settings.json a
  # file, so the run names the command that puts the link back, and that
  # command does.
  qs_setup; qs_token; mkdir -p "$H/.claude" "$C/dotfiles"
  printf '{"env": {"ANTHROPIC_BASE_URL": "http://127.0.0.1:1", "ANTHROPIC_AUTH_TOKEN": "t"}}\n' > "$C/dotfiles/settings.json"
  ln -s "$C/dotfiles/settings.json" "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_out "already pointed here"; expect_no_out "--rollback puts the link back"
  back=$(sed -n 's/.*to put the link back: //p' "$C/out")
  [ "$back" = "ln -sf $C/dotfiles/settings.json $H/$SETTINGS_REL" ] && ok || bad "the command to put the link back is '$back'"
  (cd "$C" && PATH=/usr/bin:/bin eval "$back") && [ "$(readlink "$H/$SETTINGS_REL")" = "$C/dotfiles/settings.json" ] \
    && ok || bad "the printed command did not put the link back"
  finish
fi

if begin quickstart-rollback-without-a-backup-off-the-daemon; then
  # No backup would take it off the daemon: change nothing, and name the tool that does.
  qs_setup; mkdir -p "$H/.claude"
  printf '{"env": {"ANTHROPIC_BASE_URL": "http://127.0.0.1:1", "ANTHROPIC_AUTH_TOKEN": "t"}}\n' > "$H/$SETTINGS_REL"
  cp "$H/$SETTINGS_REL" "$C/before.json"
  run_qs -- --rollback
  expect_rc 1; expect_out "subrouter-unbrick"
  cp "$C/before.json" "$H/$SETTINGS_REL.subrouter-bak-20200101-000000"
  run_qs -- --rollback
  expect_rc 1; expect_out "subrouter-unbrick"
  cmp -s "$H/$SETTINGS_REL" "$C/before.json" && ok || bad "settings.json changed"
  finish
fi

if begin quickstart-rerun-keeps-the-pre-install-backup; then
  # A second full run finds settings.json already cut over. Backing that up
  # would make it the newest backup, and --rollback would restore the cutover.
  qs_setup; qs_token; mkdir -p "$H/.claude"
  printf '{"env": {"AWS_PROFILE": "me"}}\n' > "$H/$SETTINGS_REL"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_base_url "http://127.0.0.1:1"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_out "already pointed here"
  run_qs -- --rollback
  expect_rc 0; expect_base_url unset
  "$PY3" -c 'import json, sys; sys.exit(0 if json.load(open(sys.argv[1]))["env"].get("AWS_PROFILE") == "me" else 1)' \
    "$H/$SETTINGS_REL" && ok || bad "--rollback did not bring back the pre-install settings.json"
  finish
fi

if begin quickstart-rerun-names-a-cut-over-backup; then
  # An older quickstart could leave a cut-over copy as the newest backup, which
  # --rollback skips: a re-run names the backup --rollback restores, or says
  # that only subrouter-unbrick takes it off.
  qs_setup; qs_token; mkdir -p "$H/.claude"
  printf '{"env": {"ANTHROPIC_BASE_URL": "http://127.0.0.1:1"}}\n' > "$H/$SETTINGS_REL"
  cp "$H/$SETTINGS_REL" "$H/$SETTINGS_REL.subrouter-bak-20260901-000000"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_out "already pointed here"
  expect_out "no backup is off the daemon"; expect_out "subrouter-unbrick"
  printf '{}\n' > "$H/$SETTINGS_REL.subrouter-bak-20200101-000000"
  run_qs FAKE_QS_CALL=cutover FAKE_TURN=ok
  expect_rc 0; expect_out "--rollback restores settings.json.subrouter-bak-20200101-000000"
  finish
fi

if begin quickstart-done-says-where-sr-is; then
  # setup puts sr in ~/bin, which macOS does not put on PATH.
  qs_setup; fake_binary "$H/bin/subrouter"; ln -s subrouter "$H/bin/sr"
  run_qs FAKE_QS_STUB="preflight build install accounts prove cutover" --
  expect_rc 0; expect_out "Done."
  expect_out "\`sr\` is $H/bin/sr, and ~/bin is not on your PATH"
  finish
fi

if begin quickstart-done-sr-on-path; then
  # Calibration: an sr on PATH that is the installed one gets no PATH advice.
  qs_setup; fake_binary "$H/bin/subrouter"; ln -s subrouter "$H/bin/sr"; ln -s "$H/bin/sr" "$C/bin/sr"
  run_qs FAKE_QS_STUB="preflight build install accounts prove cutover" --
  expect_rc 0; expect_out "\`sr\` is $H/bin/sr, on your PATH"; expect_no_out "not on your PATH"
  finish
fi

echo
echo "setup tool tests: $PASS assertions passed, $FAILED failed"
[ "$FAILED" -eq 0 ] || { echo "failing:$FAIL_LIST"; exit 1; }
