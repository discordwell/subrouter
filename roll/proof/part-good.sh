WITH="ROLL_NOW='2026-12-26 05:10'" roll "in a forbidden hour" STOP to box $NEW
check "nothing was changed" is $OLD
box 'mkdir -p /var/lib/subrouter/auto-reset; cd /var/lib/subrouter/auto-reset; now=$(date -u +%Y-%m-%dT%H:%M:%SZ); echo "{\"account\":\"left hours ago\",\"started_at\":\"2026-12-20T07:00:00Z\",\"finished\":false}" > a.json
echo "{\"account\":\"willow\",\"started_at\":\"$now\",\"finished\":false}" > b.json; chown -R subrouter: .; systemd-run -q --on-active=170 sh -c "echo {\\\"account\\\":\\\"willow\\\",\\\"started_at\\\":\\\"$now\\\",\\\"finished\\\":true} > /var/lib/subrouter/auto-reset/b.json"'
WITH="ROLL_NOW='2026-12-25 09:00'" roll "the update, with a claim running at first" GO to box $NEW
check "it waited for the claim" grep -q "a claim is running (willow" /tmp/roll.txt
check "real turns of both providers were answered" eval '[ $(grep -c "a real turn of .*: answered" /tmp/roll.txt) = 2 ]'
check "the new build serves, byte for byte" exactly $NEW; seen 16
check "no agent was refused in all that time" eval '! root "cat /tmp/seen.json" | python3 -c "import json,sys; sys.exit(all(set(c) == {\"200\"} for c in json.load(sys.stdin).values()))"'
WITH=$FAST roll "the same again" GO to box $NEW
check "it brought nothing twice" eval '! grep -q "deploy-box.sh begins" /tmp/roll.txt'
box 'cd /var/lib/subrouter/auto-reset; echo "{\"account\":\"meadow\",\"started_at\":\"2026-12-25T08:50:00Z\",\"finished\":true,\"sent\":true,\"refused\":true,\"by_hand\":true}" > c.json; chown subrouter: c.json'
WITH=$FAST roll "the way back" BACK back box
check "the old build serves, byte for byte" exactly $OLD
check "the refused claim by hand holds nothing back" box '[ ! -e /var/lib/subrouter/auto-reset/c.json ] && ls /var/lib/subrouter/auto-reset/ | grep -q "c.json.refused-by-hand"'
WITH=$FAST roll "the way back again" BACK back box
check "the kept state holds no login and no token" box '! grep -rlE "srk_|sk-ant|refresh_token|accessToken|admin-token" /var/lib/subrouter-before-*/state'
box 'ls -la /var/lib/subrouter-before-*/state | head -20'; seen 8
