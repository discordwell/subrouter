  provider renews x1
  provider messages as m1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as b1 (model claude-fable-5-2)
turn s2 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider responses as x1 (model gpt-5.6-codex)
turn s3 gpt-5.6-codex -> 200 hello from x1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider messages as m1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider messages as b1 (model claude-fable-5-2)
turn s2 claude-fable-5-2 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer box; x-subrouter-pool remote)
  provider responses as x1 (model gpt-5.6-codex)
turn s3 gpt-5.6-codex -> 200 hello from x1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider opens a socket as x1
socket s3 opens
  provider socket turn as x1
socket turn s3 -> 200 hello from x1
  provider messages as m1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider responses as x1 (model gpt-5.6-codex)
turn s3 gpt-5.6-codex -> 200 hello from x1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
  provider messages as m1 (model claude-opus-5-6)
turn s1 claude-opus-5-6 -> 200 hello from m1 (x-subrouter-account m1; x-subrouter-pool local)
  provider responses as x1 (model gpt-5.6-codex)
turn s3 gpt-5.6-codex -> 200 hello from x1 (x-subrouter-account codex-owner-HASH; x-subrouter-pool local)
mac says of x1 in 24h: 5 requests (gpt-5.6-codex 5), map[cache_read:0 cache_write_1h:0 cache_write_5m:0 cache_write_unsplit:0 output:25 reasoning_output:0 uncached_input:50] tokens, $0.0000
mac says of x1 in 7d: 5 requests (gpt-5.6-codex 5), map[cache_read:0 cache_write_1h:0 cache_write_5m:0 cache_write_unsplit:0 output:25 reasoning_output:0 uncached_input:50] tokens, $0.0000
mac says of  in 24h: 4 requests (claude-opus-5-6 4), map[cache_read:36000 cache_write_1h:800 cache_write_5m:400 cache_write_unsplit:0 output:20 reasoning_output:0 uncached_input:40] tokens, $0.0200
mac says of  in 7d: 4 requests (claude-opus-5-6 4), map[cache_read:36000 cache_write_1h:800 cache_write_5m:400 cache_write_unsplit:0 output:20 reasoning_output:0 uncached_input:40] tokens, $0.0200
box says of  in 24h: 2 requests (claude-fable-5-2 2), map[cache_read:18000 cache_write_1h:400 cache_write_5m:200 cache_write_unsplit:0 output:10 reasoning_output:0 uncached_input:20] tokens, $0.0100
box says of  in 7d: 2 requests (claude-fable-5-2 2), map[cache_read:18000 cache_write_1h:400 cache_write_5m:200 cache_write_unsplit:0 output:10 reasoning_output:0 uncached_input:20] tokens, $0.0100
$ sr status b1
    Server: box (https://198.51.100.2:8443)
    Takes new chats   yes: loses 40% of a week in 139h, when its week rolls
    Pace              spends 0.0% of a week an hour, needs 0.3% until DAY TIME: 40% of a week is lost
    
    Claude · Max 20x ($200) · % left         
    Account  Week  Fable    5h  Rolls  Status
    ───────  ────  ─────  ────  ─────  ──────
    b1        40%   100%  100%  5d19h  active
    
    Tokens, and what they would cost at API list prices
                            last 24h         last 7d
      read from the cache      18.0K  $0.00    18.0K  $0.00
      written to the cache       600  $0.01      600  $0.01
        for an hour              400             400
        for five minutes         200             200
      other input                 20  $0.00       20  $0.00
      output                      10  $0.00       10  $0.00
      all                      18.6K  $0.01    18.6K  $0.01
      turns                        2               2
    
    Cache rebuilds: none
    
    How far its meters rose, in points of 100 (~ where under 90% of the time was read)
                    last 24h  last 7d
      the week          0.0~     0.0~
      Fable's week      0.0~     0.0~
read usage: b1 m1 x1
