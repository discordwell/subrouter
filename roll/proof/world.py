"""The made-up world of the proof.  provider: both providers, on this machine's port 443, under their own names (/etc/hosts and a
made-up authority say so).  account FOLDER: writes the Codex account that a box begins with.  import ADDRESS: gives it two Claude ones.  load URL TOKEN OUT STOP: agents that ask at that
address until STOP exists, and note what each answer was."""
import base64, collections, hashlib, http.client, http.server, json, os, ssl, struct, sys, threading, time, uuid

DAY = 86400
sse = lambda *events: "".join("event: %s\ndata: %s\n\n" % (e["type"], json.dumps(e)) for e in events).encode()
ITEM = {"type": "message", "id": "m1", "role": "assistant", "status": "completed", "content": [{"type": "output_text", "text": "ready", "annotations": []}]}
CODEX = [{"type": "response.created", "response": {"id": "r1", "object": "response", "status": "in_progress", "output": []}}, {"type": "response.output_item.done", "output_index": 0, "item": ITEM},
         {"type": "response.completed", "response": {"id": "r1", "object": "response", "status": "completed", "output": [ITEM], "usage": {"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}}]
clock = lambda t: time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(t))


def claude(model):
    return [{"type": "message_start", "message": {"id": "msg_1", "type": "message", "role": "assistant", "model": model, "content": [], "stop_reason": None, "stop_sequence": None, "usage": {"input_tokens": 1, "output_tokens": 1}}},
            {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}}, {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": "ready"}}, {"type": "content_block_stop", "index": 0},
            {"type": "message_delta", "delta": {"stop_reason": "end_turn", "stop_sequence": None}, "usage": {"output_tokens": 1}}, {"type": "message_stop"}]


class Provider(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *a):
        pass

    def answer(self, status, body, kind="application/json", headers=()):
        body = body if isinstance(body, bytes) else json.dumps(body).encode()
        self.send_response(status)
        for k, v in (("Content-Type", kind), ("Content-Length", str(len(body))), *headers):
            self.send_header(k, v)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def go(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        path, now = self.path.split("?")[0], time.time()
        try:
            model = json.loads(body).get("model", "")
        except ValueError:
            model = ""
        if self.headers.get("Upgrade", "").lower() == "websocket":
            return self.socket()
        meter = lambda used, days: {"utilization": used, "resets_at": clock(now + days * DAY)}
        window = lambda used, size: {"used_percent": used, "limit_window_seconds": size, "reset_after_seconds": size // 2, "reset_at": int(now) + size // 2}
        if path.endswith("/v1/messages"):
            limits = [("Anthropic-Ratelimit-Unified-Status", "allowed")] + [("Anthropic-Ratelimit-Unified-%s-%s" % (w, k), v) for w, d in (("5h", .1), ("7d", 4)) for k, v in (("Status", "allowed"), ("Utilization", "0.20"), ("Reset", str(int(now + d * DAY))))]
            return self.answer(200, sse(*claude(model)), "text/event-stream", limits)
        if path.endswith("/codex/responses"):
            return self.answer(200, sse(*CODEX), "text/event-stream")
        pages = {"/v1/messages/count_tokens": {"input_tokens": 10}, "/api/hello": {}, "/v1/models": {"data": []}, "/backend-api/codex/models": {"models": []},
                 "/api/oauth/usage": {"five_hour": meter(10, .1), "seven_day": meter(20, 4), "seven_day_oauth_apps": meter(5, 4), "cedar_ember": {"eligible": True, "at_limit": False, "exhausted": [], "grants": []}},
                 "/api/oauth/profile": {"account": {"uuid": "acct-1", "email_address": "worker@example.com"}, "organization": {"uuid": "org-1"}},
                 "/backend-api/wham/usage": {"plan_type": "pro", "rate_limit": {"allowed": True, "limit_reached": False, "primary_window": window(10, 18000), "secondary_window": window(20, 604800)}, "rate_limit_reset_credits": {"available_count": 0}},
                 "/backend-api/wham/rate-limit-reset-credits": {"credits": []}, "/api/claude_code/policy_limits": {"restrictions": {}},
                 "/oauth/token": {"access_token": codex_token(), "id_token": codex_token(), "refresh_token": "made-up-2"}, "/v1/oauth/token": {"access_token": "sk-ant-oat01-made-up-new", "refresh_token": "sk-ant-ort01-made-up-new", "expires_in": 28800}}
        self.answer(200, pages[path]) if path in pages else self.answer(404, {"error": "not found"})

    do_GET = do_POST = do_HEAD = go

    def socket(self):
        key = base64.b64encode(hashlib.sha1((self.headers["Sec-WebSocket-Key"] + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()).decode()
        self.wfile.write(("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n" % key).encode())
        self.wfile.flush()
        self.close_connection, message = True, b""

        def send(kind, data):
            n = len(data)
            self.wfile.write(bytes([0x80 | kind]) + (bytes([n]) if n < 126 else bytes([126]) + struct.pack(">H", n)) + data)
            self.wfile.flush()
        while head := self.rfile.read(2):
            kind, n = head[0] & 15, head[1] & 127
            n = struct.unpack(">H", self.rfile.read(2))[0] if n == 126 else struct.unpack(">Q", self.rfile.read(8))[0] if n == 127 else n
            mask, data = self.rfile.read(4) if head[1] >> 7 else b"\0" * 4, self.rfile.read(n)
            data = bytes(b ^ mask[i % 4] for i, b in enumerate(data))
            if kind == 8:
                return
            if kind == 9:
                send(10, data)
                continue
            message += data
            if head[0] >> 7:
                quiet, message = json.loads(message or b"{}").get("generate") is False, b""
                for e in CODEX:
                    if not (quiet and e["type"] == "response.output_item.done"):
                        send(1, json.dumps(e).encode())


def provider():
    s = http.server.ThreadingHTTPServer(("127.0.0.1", 443), Provider)
    c = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    c.load_cert_chain("/etc/made-up/cert.pem", "/etc/made-up/key.pem")
    s.socket = c.wrap_socket(s.socket, server_side=True, do_handshake_on_connect=False)
    s.serve_forever()


def codex_token():
    part = lambda v: base64.urlsafe_b64encode(json.dumps(v).encode()).rstrip(b"=").decode()
    auth = {"chatgpt_user_id": "user-1", "chatgpt_account_id": "ws-1", "chatgpt_plan_type": "pro"}
    return "%s.%s.sig" % (part({"alg": "none"}), part({"exp": int(time.time()) + 30 * DAY, "email": "coder@example.com", "https://api.openai.com/auth": auth, "https://api.openai.com/profile": {"email": "coder@example.com"}}))


def account(folder):
    os.makedirs(folder, exist_ok=True)
    with open(folder + "/coder@example.com.json", "w") as f:
        json.dump({"email": "coder@example.com", "addedAt": clock(time.time()), "oauthCredentialOrigin": "isolated-server-login",
                   "auth": {"auth_mode": "chatgpt", "last_refresh": clock(time.time()), "tokens": {"access_token": codex_token(), "id_token": codex_token(), "refresh_token": "made-up", "account_id": "ws-1"}}}, f)


def imports(address):
    for name in ("willow", "meadow"):
        a = {"provider": "claude", "claude": {"name": name, "credential": {"accessToken": "sk-ant-oat01-made-up-" + name, "refreshToken": "sk-ant-ort01-made-up-" + name, "subscriptionType": "max", "rateLimitTier": "default_claude_max_20x",
             "scopes": ["user:inference", "user:profile"], "expiresAt": int(time.time() + 30 * DAY) * 1000}}}
        c = http.client.HTTPConnection(address, timeout=60)
        c.request("POST", "/_subrouter/account-import", json.dumps(a), {"Authorization": "Bearer admin-token", "Content-Type": "application/json"})
        r = c.getresponse()
        print(name, r.status, r.read()[:200].decode().split())
        if r.status >= 300:
            sys.exit(1)


def load(url, token, out, stop):
    scheme, address = url.split("://")
    seen, lock, loose = collections.defaultdict(collections.Counter), threading.Lock(), ssl._create_unverified_context()

    def agent(kind):
        chat, turn = str(uuid.uuid4()), 0
        while not os.path.exists(stop):
            if os.path.exists(stop + ".pause"):
                time.sleep(1)
                continue
            turn, headers = turn + 1, {"Authorization": "Bearer " + token, "Content-Type": "application/json", "X-Subrouter-Agent": kind}
            if kind == "claude":
                path, body = "/v1/messages", {"model": "claude-haiku-4-5", "max_tokens": 9, "stream": True, "metadata": {"user_id": json.dumps({"session_id": chat})}, "messages": [{"role": "user", "content": "turn %d" % turn}]}
                headers.update({"anthropic-version": "2023-06-01", "X-Claude-Code-Session-Id": chat, "User-Agent": "claude-cli/2.1.357 (external, cli)"})
            else:
                path, body = "/v1/responses", {"model": "gpt-test", "stream": True, "input": "turn %d" % turn}
                headers["X-Subrouter-Session"] = chat
            try:
                c = http.client.HTTPSConnection(address, timeout=100, context=loose) if scheme == "https" else http.client.HTTPConnection(address, timeout=100)
                c.request("POST", path, json.dumps(body), headers)
                r = c.getresponse()
                got = "%d%s" % (r.status, "" if b"ready" in r.read() or r.status != 200 else " without an answer")
                c.close()
            except (OSError, http.client.HTTPException) as e:
                got = type(e).__name__
            with lock:
                seen[time.strftime("%H:%M", time.gmtime())][got] += 1
                with open(out + ".next", "w") as f:
                    json.dump(seen, f)
                os.replace(out + ".next", out)
            time.sleep(0.5 if got == "200" else 1)

    for kind in ["claude"] * 4 + ["codex"] * 2:
        threading.Thread(target=agent, args=(kind,)).start()


{"provider": provider, "account": account, "import": imports, "load": load}[sys.argv[1]](*sys.argv[2:])
