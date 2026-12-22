  provider renews c1
  provider renews c2
  provider opens a socket as c1
socket x1 opens
  provider socket turn as c1
socket turn x1 -> 200 hello from c1
  provider socket turn as c1
socket turn x1 -> 500 "{\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"error\":{\"code\":\"server_is_overloaded\",\"message\":\"Selected model is at capacity. Please try a different model.\"}}}"
  provider socket turn as c1
socket turn x1 -> 500 "{\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"error\":{\"code\":\"server_is_overloaded\",\"message\":\"Selected model is at capacity. Please try a different model.\"}}}"
read usage: c1 c2
