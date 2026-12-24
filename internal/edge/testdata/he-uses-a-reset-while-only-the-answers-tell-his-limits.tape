  provider messages as a (model claude-fable-5-2)
turn s claude-fable-5-2 -> 200 hello from a (x-subrouter-account a; x-subrouter-pool local)
  provider claims week_reset of a, whose week was 60% used
$ sr claude reset a --yes
    a (local): week reset claimed — cleared seven_day, seven_day_overage_included; weekly reset still Wed Jan 5 04:30 UTC; 0 resets left; note: as of the daemon's read 1m ago it was not at a limit this reset clears (exhausted: none)
used 1
read profile: a
read usage: a
