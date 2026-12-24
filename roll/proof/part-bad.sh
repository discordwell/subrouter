WITH=$FAST roll "a build that knows no client: 401 to every turn, and not a word in the log" STOP to box $NOTOKEN
check "it is said to refuse clients" eval '[[ $LAST == *refused* && $LAST == *"roll.py back box"* ]]'; seen 5
WITH=$FAST roll "back from it" BACK back box
check "the old build serves, byte for byte" exactly $OLD
WITH=$FAST roll "a build without an account: its own 503 to every turn" STOP to box $NOACCOUNT
check "it is said to refuse clients" eval '[[ $LAST == *refused* ]]'; seen 5
WITH=$FAST roll "back from it" BACK back box
check "the old build serves, byte for byte" exactly $OLD
WITH=$FAST roll "a build that does not start" STOP to box $NOSTART
check "the old build is said to serve" eval '[[ $LAST == *"The old build ${OLD:0:12} serves as before"* ]]'
check "and it does, byte for byte" exactly $OLD; seen 5
WITH=$FAST roll "back, when nothing changed" BACK back box
