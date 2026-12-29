#!/usr/bin/env python3
"""What rehearse-box-handover.sh runs inside its container.

  upstream            the provider: answers, streams, or says nothing, as each turn asks. An answer's id says whose login paid, and
                      /tmp/asked has a line for each request
  names               a name server on this machine that knows no name, and writes each that it is asked for to /tmp/names
  account <store> [<name>]  write one Codex account that is good for a month
  load <out> <stop>   ask both listeners on new connections until <stop> exists
  hold <out> <stop>   open one silent and one streaming turn on each listener.
                      Once <stop> exists the streams end, and a silent turn
                      nobody has cut is given up
"""
import base64, http.client, json, os, socket, socketserver, ssl, sys, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

TOKEN = "Bearer " + (open("/tmp/turns-token").read().strip() if os.path.exists("/tmp/turns-token") else "")
DOORS = {"31415": False, "31416": True}
TLS = ssl.create_default_context()
TLS.check_hostname, TLS.verify_mode = False, ssl.CERT_NONE


class Upstream(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0)).decode("utf-8", "replace")
        payer = "by-" + (self.headers.get("ChatGPT-Account-ID") or self.headers.get("Authorization") or "nobody").replace("-", "_").split("_")[-1]
        with open("/tmp/asked", "a") as asked:
            asked.write("%s %s %s\n" % (self.command, self.path.split("?")[0], payer))
        if "turn-stuck" in body:
            while self.connection.recv(1):  # until the daemon hangs up
                pass
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Connection", "close")
        self.end_headers()
        if "turn-stream" in body:
            stop, n = body.split("until:")[1].split('"')[0], 0
            while not os.path.exists(stop):
                n += 1
                self.event({"type": "response.output_text.delta", "delta": str(n)})
                time.sleep(0.5)
        if "/messages" in self.path:
            self.event({"type": "message_start", "message": {"id": payer, "type": "message", "role": "assistant", "model": "claude", "content": [], "usage": {"input_tokens": 1, "output_tokens": 1}}})
            self.event({"type": "message_delta", "delta": {"stop_reason": "end_turn"}, "usage": {"output_tokens": 1}})
            self.event({"type": "message_stop"})
        else:
            self.event({"type": "response.completed", "response": {"id": payer, "status": "completed"}})
        self.close_connection = True

    def event(self, data):
        self.wfile.write(("event: %s\ndata: %s\n\n" % (data["type"], json.dumps(data))).encode())
        self.wfile.flush()

    def log_message(self, *_):
        pass


class Names(socketserver.BaseRequestHandler):
    def handle(self):
        query, sock = self.request
        at, name = 12, []
        while query[at]:
            name.append(query[at + 1:at + 1 + query[at]].decode("ascii", "replace"))
            at += 1 + query[at]
        with open("/tmp/names", "a") as asked:
            asked.write(".".join(name) + "\n")
        sock.sendto(query[:2] + b"\x81\x83" + query[4:6] + bytes(6) + query[12:at + 5], self.client_address)


def connect(port, timeout):
    if DOORS[port]:
        return http.client.HTTPSConnection("127.0.0.1", int(port), timeout=timeout, context=TLS)
    return http.client.HTTPConnection("127.0.0.1", int(port), timeout=timeout)


def turn(port, text, session, timeout):
    conn = connect(port, timeout)
    conn.request("POST", "/v1/responses", json.dumps({"model": "gpt-test", "stream": True, "input": text}), {
        "Content-Type": "application/json", "Authorization": TOKEN,
        "X-Subrouter-Agent": "codex", "X-Subrouter-Session": session})
    return conn, conn.getresponse()


def load(out, stop):
    lock, results = threading.Lock(), {}

    def client(port, kind, n):
        while not os.path.exists(stop):
            began, tries = time.time(), 0
            while True:
                tries += 1
                try:
                    if kind == "turn":
                        conn, response = turn(port, "turn-quick", "load-%s-%d" % (port, n), 900)
                    else:
                        conn = connect(port, 900)
                        conn.request("GET", "/_subrouter/health")
                        response = conn.getresponse()
                    body = response.read()
                    conn.close()
                    error = "" if response.status == 200 and body else "HTTP %d" % response.status
                except (OSError, http.client.HTTPException) as e:
                    error = type(e).__name__
                with lock:
                    r = results.setdefault(port, {"answered": 0, "errors": {}, "longest_wait_ms": 0})
                    if error:
                        r["errors"].setdefault(error, []).append(time.strftime("%H:%M:%S", time.gmtime()))
                    else:
                        waited = round((time.time() - began) * 1000)
                        r["answered"] += 1
                        if waited > r["longest_wait_ms"]:
                            r["longest_wait_ms"], r["longest_began"] = waited, time.strftime("%H:%M:%S", time.gmtime(began))
                if not error or os.path.exists(stop):
                    break
                time.sleep(0.02)
            time.sleep(0.02)

    threads = [threading.Thread(target=client, args=(port, kind, n)) for port in DOORS for n, kind in enumerate(["health", "health", "health", "turn"])]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    with open(out, "w") as f:
        json.dump(results, f)


def hold(out, stop):
    results, threads = {}, []

    def client(port, kind):
        began, seen = time.time(), 0
        r = results[port + " " + kind] = {}
        try:
            _, response = turn(port, "turn-%s until:%s" % (kind, stop), "%s-%s" % (kind, port), 1200)
            r["status"], r["reason"] = response.status, response.getheader("X-Subrouter-Reason")
            body = b""
            while chunk := response.read1(65536):
                body += chunk
                seen += chunk.count(b"output_text.delta\n")
            r["complete"] = b"response.completed" in body
        except (OSError, http.client.HTTPException) as e:
            r["error"] = type(e).__name__
        r["parts"], r["seconds"] = seen, round(time.time() - began, 1)

    for port in DOORS:
        for kind in ("stuck", "stream"):
            threads.append(threading.Thread(target=client, args=(port, kind), daemon=True))
    for t in threads:
        t.start()
    while not os.path.exists(stop):
        time.sleep(0.2)
    for t in threads:
        t.join(10 if t is threads[1] or t is threads[3] else 1)
    with open(out, "w") as f:
        json.dump(results, f)


def account(store, name="worker"):
    def jwt(claims):
        part = lambda v: base64.urlsafe_b64encode(json.dumps(v).encode()).rstrip(b"=").decode()
        return "%s.%s.sig" % (part({"alg": "none"}), part(claims))
    email, exp = name + "@example.com", int(time.time()) + 30 * 86400
    auth = {"chatgpt_user_id": "user:" + email, "chatgpt_account_id": "acct_" + name}
    os.makedirs(store, exist_ok=True)
    with open(os.path.join(store, email + ".json"), "w") as f:
        json.dump({"email": email, "oauthCredentialOrigin": "isolated-server-login", "addedAt": "2026-01-01T00:00:00Z",
                   "auth": {"auth_mode": "chatgpt", "tokens": {
                       "access_token": jwt({"exp": exp, "https://api.openai.com/auth": auth, "https://api.openai.com/profile": {"email": email}}),
                       "id_token": jwt({"exp": exp, "email": email, "https://api.openai.com/auth": auth}),
                       "refresh_token": "made-up-" + name, "account_id": "acct_" + name}}}, f)


if __name__ == "__main__":
    verb, args = sys.argv[1], sys.argv[2:]
    if verb == "upstream":
        ThreadingHTTPServer(("127.0.0.1", 9000), Upstream).serve_forever()
    if verb == "names":
        socketserver.ThreadingUDPServer(("127.0.0.1", 53), Names).serve_forever()
    {"account": account, "load": load, "hold": hold}[verb](*args)
