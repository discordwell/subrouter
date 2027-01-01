#!/bin/sh
# Stands in for claude-route's shim, in a version that knows pool-only, and for
# the CLI behind it: it notes how it was called, replays a recorded stream, and
# ends or hangs as the test asks.
case "$1" in # Google's program is asked for its limits and its login too
usage)
	echo asked >> "$FAKE_LIMITS.asked"
	cat "$FAKE_LIMITS"
	exit
	;;
login)
	echo "Error: not signed in; run 'agy login' to sign in" >&2
	exit 1
	;;
esac
notes="$FAKE_CALLS.$$"
mkdir "$notes"
printf '%s\n' "$@" > "$notes/args"
env > "$notes/env"
pwd -P > "$notes/dir"
cat > "$notes/brief"
echo "$PPID" > "$notes/supervisor"
call="$FAKE_CALLS/$(($(ls "$FAKE_CALLS" | wc -l) + 1))"
mv "$notes" "$call" # whole, for a test that waits for it
cat "$FAKE_STREAM"
if [ -n "$FAKE_HANG" ]; then
	sleep 300 &
	echo $! > "$call/child"
	wait
fi
echo "$FAKE_STDERR" >&2
exit "${FAKE_EXIT:-0}"
