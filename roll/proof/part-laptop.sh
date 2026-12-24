# The laptop's own turn. launchd is not here: a stand-in for deploy-laptop.sh swaps the program and restarts the unit, and says what the real one says.
me 'cat > stand-in.sh <<"D"
#!/bin/bash
echo "== 2. back up the running binary =="; cp -p "$1" /tmp/new && sudo install -m 755 /tmp/new /usr/local/bin/subrouter.next && sudo mv /usr/local/bin/subrouter.next /usr/local/bin/subrouter && sudo systemctl restart daemon
for _ in $(seq 60); do curl -fs -m 2 http://127.0.0.1:31415/_subrouter/ready >/dev/null && { echo "DEPLOY OK  (a stand-in)"; exit 0; }; sleep 1; done; echo "DEPLOY FAILED: a stand-in that saw nothing come up"; exit 1
D
for b in roll-kit/builds/*; do cp $b/subrouter-linux-amd64 $b/subrouter; cp stand-in.sh $b/ops/deploy/macos/deploy-laptop.sh; done'
root "systemd-run -q --unit=own-agents python3 /world.py load http://127.0.0.1:31415 subrouter /tmp/own.json /tmp/own.stop"; sleep 20
here() { local r; r=$(me 'curl -s -m 5 http://127.0.0.1:31415/_subrouter/health' | python3 -c 'import json,sys; print(json.load(sys.stdin)["build"]["commit"])'); [ "${1:0:12}" = "$r" ] || { echo "       the laptop runs $r"; return 1; }; }
me 'echo "\$0 = q(sr claude addr somebody); sleep 100" > sign-in.pl'; root 'systemd-run -q --unit=sign-in -p User=ubuntu perl /home/ubuntu/sign-in.pl; sleep 1; ps -Awwo pid=,args= | grep "[s]r claude addr" || echo "  no sign-in is open: the check below says nothing"'
WITH=$FAST roll "the laptop" GO to laptop $NEW
check "it waited for the open sign-in" grep -q "waiting for: .*claude addr somebody" /tmp/roll.txt
check "the new build serves" here $NEW
WITH=$FAST roll "the laptop back" BACK back laptop
check "the old build serves" here $OLD
check "it was the kept copy" me '[ "$(ls -d .subrouter-before-*/subrouter | wc -l)" = 1 ] && cmp .subrouter-before-*/subrouter /usr/local/bin/subrouter'
WITH=$FAST roll "the laptop to a build that refuses every turn" STOP to laptop $NOTOKEN
check "it is said to refuse clients" eval '[[ $LAST == *refused* ]]'
WITH=$FAST roll "back from it" BACK back laptop
check "the old build serves" here $OLD
