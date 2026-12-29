400, it asked for something wrong. Once: 400 invalid_request_error: The provider says no: invalid_request_error, at once. Asked: a 1, b 0. Then a a
    From everybody for two minutes: 400 invalid_request_error: The provider says no: invalid_request_error, at once. Asked: a 1, b 0. Then a a
404, there is no such model. Once: 404 not_found_error: The provider says no: not_found_error, at once. Asked: a 1, b 0. Then a a
    From everybody for two minutes: 404 not_found_error: The provider says no: not_found_error, at once. Asked: a 1, b 0. Then a a
413, it sent too much. Once: 413 request_too_large: The provider says no: request_too_large, at once. Asked: a 1, b 0. Then a a
    From everybody for two minutes: 413 request_too_large: The provider says no: request_too_large, at once. Asked: a 1, b 0. Then a a
401, though the login is good. Once: 200 hello from b, at once. Asked: a 1, b 1. Then b b
    From everybody for two minutes: 503 "subrouter: claude refused the login of account \"a\" (re-auth it with 'sr claude addr a') and of account \"b\" (re-auth it with 'sr claude addr b'), and no other account took this turn", at once. Asked: a 1, b 1. Then - a
402, billing. Once: 200 hello from b, at once. Asked: a 1, b 1. Then b b
    From everybody for two minutes: 503 "no non-exhausted claude accounts available", at once. Asked: a 1, b 1. Then - -
403, a permission. Once: 200 hello from b, at once. Asked: a 1, b 1. Then a a
    From everybody for two minutes: 403 permission_error: The provider says no: permission_error, at once. Asked: a 1, b 1. Then a a
403, a web page. Once: 200 hello from b, at once. Asked: a 1, b 1. Then a a
    From everybody for two minutes: 403 "<html><head><title>Just a moment...</title></head><body>Bad gateway</body></html>", at once. Asked: a 1, b 1. Then a a
408. Once: 200 hello from a, at once. Asked: a 2, b 0. Then a a
    From everybody for two minutes: 408 timeout_error: The provider says no: timeout_error, at once. Asked: a 2, b 0. Then a a
429 without a word of why. Once: 200 hello from a, at once. Asked: a 2, b 0. Then a a
    From everybody for two minutes: 429 rate_limit_error: Too many requests at once, after more than 1m. Asked: a over 3, b over 3. Then a a
429, wait for five seconds. Once: 200 hello from a, at once. Asked: a 2, b 0. Then a a
    From everybody for two minutes: 200 hello from a or b, after more than 1m. Asked: a over 3, b over 3. Then it stays there
429, wait for eight minutes. Once: 200 hello from b, at once. Asked: a 1, b 1. Then b b
    From everybody for two minutes: 429 rate_limit_error: Please try again in Ns., at once. Asked: a 1, b 1. Then - -
429, its week is used up. Once: 200 hello from b, at once. Asked: a 1, b 1. Then b b
    From everybody for two minutes: 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later., at once. Asked: a 1, b 1. Then - a
429, its five hours are used up. Once: 200 hello from b, at once. Asked: a 1, b 1. Then b b
    From everybody for two minutes: 429 rate_limit_error: This request would exceed your account's rate limit. Please try again later., at once. Asked: a 1, b 1. Then - a
500. Once: 200 hello from a, at once. Asked: a 2, b 0. Then a a
    From everybody for two minutes: 200 hello from a, after more than 1m. Asked: a over 3, b 0. Then a a
502, a web page. Once: 200 hello from a, at once. Asked: a 2, b 0. Then a a
    From everybody for two minutes: 200 hello from a, after more than 1m. Asked: a over 3, b 0. Then a a
503. Once: 200 hello from a, at once. Asked: a 2, b 0. Then a a
    From everybody for two minutes: 200 hello from a, after more than 1m. Asked: a over 3, b 0. Then a a
504. Once: 200 hello from a, at once. Asked: a 2, b 0. Then a a
    From everybody for two minutes: 200 hello from a, after more than 1m. Asked: a over 3, b 0. Then a a
529. Once: 200 hello from a, at once. Asked: a 2, b 0. Then a a
    From everybody for two minutes: 529 overloaded_error: Overloaded, at once. Asked: a 3, b 0. Then a a
529, wait for twenty seconds. Once: 200 hello from a, at once. Asked: a 2, b 0. Then a a
    From everybody for two minutes: 529 overloaded_error: Overloaded, after more than 1. Asked: a 3, b 0. Then a a
the connection closes. Once: 200 hello from a, at once. Asked: a 2, b 0. Then a a
    From everybody for two minutes: 200 hello from a, after more than 1m. Asked: a over 3, b 0. Then a a
the first word comes after two minutes. Once: 200 hello from a, after more than 1m. Asked: a 1, b 0. Then a a
200, and then an overload before the first word. Once: 200 hello from a, at once. Asked: a 2, b 0. Then a a
    From everybody for two minutes: 200 "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"The provider failed\"}}", at once. Asked: a 3, b 0. Then a a
200, and then a failure before the first word. Once: 200 "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"The provider failed\"}}", at once. Asked: a 1, b 0. Then a a
    From everybody for two minutes: 200 "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"The provider failed\"}}", at once. Asked: a 1, b 0. Then a a
200, and then a limit before the first word. Once: 200 "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"The provider failed\"}}", at once. Asked: a 1, b 0. Then a a
    From everybody for two minutes: 200 "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"The provider failed\"}}", at once. Asked: a 1, b 0. Then a a
200, and then a permission is missing. Once: 200 "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"permission_error\",\"message\":\"The provider failed\"}}", at once. Asked: a 1, b 0. Then a a
    From everybody for two minutes: 200 "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"permission_error\",\"message\":\"The provider failed\"}}", at once. Asked: a 1, b 0. Then a a
200, and an overload after the first words. Once: 200 hello from a, CUT, at once. Asked: a 1, b 0. Then a a
    From everybody for two minutes: 200 hello from a, CUT, at once. Asked: a 1, b 0. Then a a
200, and a failure after the first words. Once: 200 hello from a, CUT, at once. Asked: a 1, b 0. Then a a
    From everybody for two minutes: 200 hello from a, CUT, at once. Asked: a 1, b 0. Then a a
200, and the connection closes after the first words. Once: 200 hello from a, CUT, at once. Asked: a 1, b 0. Then a a
    From everybody for two minutes: 200 hello from a, CUT, at once. Asked: a 1, b 0. Then a a
read usage: a-all0 a-all1 a-all10 a-all11 a-all12 a-all13 a-all14 a-all15 a-all16 a-all17 a-all18 a-all19 a-all2 a-all21 a-all22 a-all23 a-all24 a-all25 a-all26 a-all27 a-all3 a-all4 a-all5 a-all6 a-all7 a-all8 a-all9 a-one0 a-one1 a-one10 a-one11 a-one12 a-one13 a-one14 a-one15 a-one16 a-one17 a-one18 a-one19 a-one2 a-one20 a-one21 a-one22 a-one23 a-one24 a-one25 a-one26 a-one27 a-one3 a-one4 a-one5 a-one6 a-one7 a-one8 a-one9 b-all0 b-all1 b-all10 b-all11 b-all12 b-all13 b-all14 b-all15 b-all16 b-all17 b-all18 b-all19 b-all2 b-all21 b-all22 b-all23 b-all24 b-all25 b-all26 b-all27 b-all3 b-all4 b-all5 b-all6 b-all7 b-all8 b-all9 b-one0 b-one1 b-one10 b-one11 b-one12 b-one13 b-one14 b-one15 b-one16 b-one17 b-one18 b-one19 b-one2 b-one20 b-one21 b-one22 b-one23 b-one24 b-one25 b-one26 b-one27 b-one3 b-one4 b-one5 b-one6 b-one7 b-one8 b-one9
