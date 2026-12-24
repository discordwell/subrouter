sever() { root "iptables -I OUTPUT -p tcp --dport 22 -j DROP; iptables -I INPUT -p tcp --sport 22 -j DROP"; }
mend() { root "iptables -D OUTPUT -p tcp --dport 22 -j DROP; iptables -D INPUT -p tcp --sport 22 -j DROP"; }
( wait_for 200 root 'grep -q "uploading" /home/ubuntu/roll-kit/logs/*to-box*' && { sever; root 'pkill -x ssh'; sleep 25; mend; }
  wait_for 600 box 'ls -d /home/ubuntu/roll/run-*/started' && { sever; sleep 50; mend; } ) & breaker=$!
WITH=$FAST roll "ssh breaks in the upload, and again half way through the deploy" GO to box $NEW
wait $breaker; check "it met both breaks" eval '[ $(grep -c "no connection to box\|the upload broke off" /tmp/roll.txt) -ge 2 ]'
check "deploy-box.sh ran once" box '[ $(ls -d /home/ubuntu/roll/run-* | wc -l) = 1 ] && [ $(ls /home/ubuntu/.subrouter/transitions/deploy-box-*.log | wc -l) = 2 ]'
check "the new build serves, byte for byte" exactly $NEW; seen
WITH=$FAST roll "back" BACK back box
runs_before=$(box 'ls -d /home/ubuntu/roll/run-* | wc -l')
( wait_for 600 box "[ \$(ls -d /home/ubuntu/roll/run-*/started | wc -l) -gt $runs_before ]" && sever ) & breaker=$!
WITH="$FAST ROLL_PATIENCE=60" roll "ssh breaks half way and does not come back" STOP to box $NEW
wait $breaker; mend; check "it says that the deploy goes on by itself" eval '[[ $LAST == *"goes on there by itself"* ]]'
wait_for 200 exactly $NEW; check "and it did" exactly $NEW
WITH=$FAST roll "the look, once the box answers again" GO look box
WITH=$FAST roll "back" BACK back box
echo "== the agents fall silent"; root 'touch /tmp/stop.pause'; sleep 5
WITH=$FAST roll "an update that nobody uses" STOP to box $NEW
check "no traffic is not called good" eval '[[ $LAST == *"no client asked anything"* ]]'; root 'rm /tmp/stop.pause'
WITH=$FAST roll "the look, once they ask again" GO look box
echo "== admin commands from the internet"
WITH=$FAST roll "who could open the door" DONE door list box
check "one admin token, by name" eval '[[ $LAST == *": laptop-admin" ]]'
WITH=$FAST roll "the proof before the door is open" STOP door check box
WITH=$FAST roll "the setting" DONE door on box
WITH=$FAST roll "the worker that takes it up" BACK back box
WITH=$FAST roll "the proof without the laptop's side" STOP door check box
WITH=$FAST roll "the laptop's side" DONE door laptop box
WITH=$FAST roll "the proof" DONE door check box
check "no token in any output" me '! grep -rE "srk_[0-9a-f]{8}" roll-kit/logs'
WITH=$FAST roll "the setting off again" DONE door off box
check "the env file is as it was" box 'cmp /etc/default/subrouter $(ls /etc/default/subrouter.bak-* | head -1)'
