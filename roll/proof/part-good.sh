WITH="ROLL_NOW='2026-12-26 05:10'" roll "in a forbidden hour" STOP to box $NEW
check "nothing was changed" is $OLD
box 'mkdir -p /var/lib/subrouter/auto-reset; cd /var/lib/subrouter/auto-reset; now=$(date -u +%Y-%m-%dT%H:%M:%SZ); echo "{\"account\":\"left hours ago\",\"started_at\":\"2026-12-20T07:00:00Z\",\"finished\":false}" > a.json
echo "{\"account\":\"willow\",\"started_at\":\"$now\",\"finished\":false}" > b.json; chown -R subrouter: .'
( wait_for 1500 root 'grep -q "a claim is running" /home/ubuntu/roll-kit/logs/*to-box-*'; sleep 12; box 'sed -i "s/\"finished\":false/\"finished\":true/" /var/lib/subrouter/auto-reset/b.json' ) &
WITH="ROLL_NOW='2026-12-25 09:00'" roll "the update, with a claim running at first" GO to box $NEW
check "it waited for the claim" grep -q "a claim is running (willow" /tmp/roll.txt
check "real turns of both providers were answered" eval '[ $(grep -c "a real turn of .*: answered" /tmp/roll.txt) = 2 ]'
check "the new build serves, byte for byte" exactly $NEW; seen 16
check "no agent was refused in all that time" eval '! root "cat /tmp/seen.json" | python3 -c "import json,sys; sys.exit(all(set(c) == {\"200\"} for c in json.load(sys.stdin).values()))"'
WITH=$FAST roll "the same again" GO to box $NEW
check "it brought nothing twice" eval '! grep -q "deploy-box.sh begins" /tmp/roll.txt'
box 'cd /var/lib/subrouter/auto-reset; echo "{\"account\":\"meadow\",\"started_at\":\"2026-12-25T08:50:00Z\",\"finished\":true,\"sent\":true,\"refused\":true,\"by_hand\":true}" > c.json; echo "{\"account\":\"willow\",\"started_at\":\"2026-12-25T08:51:00Z\",\"finished\":true,\"sent\":true,\"by_hand\":true}" > d.json; chown subrouter: c.json d.json'
WITH=$FAST roll "the way back" BACK back box
check "the old build serves, byte for byte" exactly $OLD
check "the claim by hand without an answer is named before anything changes" eval '[ "$(grep -n "without an answer on willow" /tmp/roll.txt | cut -d: -f1)" -lt "$(grep -n "deploy-box.sh begins" /tmp/roll.txt | cut -d: -f1)" ]'
check "and its record stays" box '[ -e /var/lib/subrouter/auto-reset/d.json ]'
check "the refused claim by hand holds nothing back" box '[ ! -e /var/lib/subrouter/auto-reset/c.json ] && ls /var/lib/subrouter/auto-reset/ | grep -q "c.json.refused-by-hand"'
WITH=$FAST roll "the way back again" BACK back box
age() { box 'python3 -c "import datetime,json; print(int((datetime.datetime.now(datetime.timezone.utc) - datetime.datetime.fromisoformat(json.load(open(\"/var/lib/subrouter/codex-usage-scores.json\"))[\"fetched_at\"][:19] + \"+00:00\")).total_seconds()))"'; }
echo "== the minutes in which the supervisor takes no new worker"; for _ in $(seq 120); do [ "$(age)" -gt 604 ] && break; sleep 5; done; echo "  the last reading of the Codex accounts is $(age) s old"
docker cp -q "$KIT/builds/$NEW/subrouter-linux-amd64" box:/tmp/n; docker exec -i -u ubuntu box bash -c 'sudo chown ubuntu /tmp/n; bash /tmp/deploy-box.sh $(sha256sum /tmp/n | cut -c1-64) - /tmp/n' > /tmp/raw.txt 2>&1; tail -2 /tmp/raw.txt | cut -c1-200 | sed 's/^/  | /'
check "deploy-box.sh by itself is refused then" grep -q "the supervisor did not take the new build" /tmp/raw.txt
WITH="$FAST ROLL_MEASURE=20" roll "roll.py in those minutes" GO to box $NEW
check "it waited, and the last line says how long" eval '[[ $LAST == *"It waited "*" for box'"'"'s own reading of its Codex accounts" ]]'
WITH=$FAST roll "and back" BACK back box
check "the kept state holds no login and no token" box '! grep -rlE "srk_|sk-ant|refresh_token|accessToken|admin-token" /var/lib/subrouter-before-*/state'
box 'ls -la /var/lib/subrouter-before-*/state | head -20'; seen 8
