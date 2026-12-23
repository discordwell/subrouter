  provider claims week_reset_1 of a0, whose week was 100% used
the daemon has just read the account: false. He asks: a0 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 100% -> 0% (before: the daemon's read 1m ago); weekly reset still Tue Jan 4 18:30 UTC; 0 resets left
    From then on the usage page refuses: false. He asks again 1 times, and the resets are used 1 1. The last answer: a0 (local): not claimed: this account has no saved reset
  provider claims week_reset_1 of a1, whose week was 100% used
the daemon has just read the account: false. He asks: a1 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 100% -> 0% (before: the daemon's read 1m ago); weekly reset still Tue Jan 4 18:34 UTC; 0 resets left
    From then on the usage page refuses: true. He asks again 1 times, and the resets are used 1 1. The last answer: a1 (local): not claimed: this account has no saved reset (the daemon's read 4m ago) (waited 3m on Anthropic's rate limit)
the daemon has just read the account: true. He asks: a2 (local): not claimed: Anthropic answered already_used
  provider claims week_reset_1 of a2, whose week was 100% used
    From then on the usage page refuses: false. He asks again 1 times, and the resets are used 1 1. The last answer: a2 (local): week reset claimed — cleared seven_day, seven_day_overage_included; 7d 100% -> 0% used, 5h 0%, Fable 100% -> 0% (before: the daemon's read 1m ago); weekly reset still Tue Jan 4 18:41 UTC; 0 resets left
the daemon has just read the account: true. He asks: a3 (local): not claimed: Anthropic answered already_used
  provider messages as a3 (model claude-fable-5)
  provider messages as a3 (model claude-fable-5)
    From then on the usage page refuses: true. He asks again 3 times, and the resets are used 1 0. The last answer: a3 (local): not claimed: reset status read failed: 429 Too Many Requests: rate_limit_error: Too many usage requests (waited 3m on Anthropic's rate limit)
read profile: a0 a1 a2 a3
read usage: a0 a1 a2 a3
