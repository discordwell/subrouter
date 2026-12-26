"""sr update against the supervisors that run today, beside running requests: forth, the same again, broken builds, back, forth.
old.py <folder of build.sh> <mac|box> [rounds]
mac: the supervisor of 2026-11-22 with the flags of LAPTOP.md, the private address and the Claude socket.
box: that of today's boxes with the flags of deploy-box.sh, started from the program's own file, the private and the public address.
A made-up machine: its own home, ports and sockets, no launchctl, nothing under ~/.subrouter or ~/bin, and no way out: on a Mac in
sandbox-exec, on Linux in a network of its own (run it under `unshare -n`). It proves that before it starts."""
import collections, http.client, http.server, json, os, re, shutil, signal, socket, ssl, subprocess, sys, tempfile, threading, time
S, SHAPE, ROUNDS = os.path.abspath(sys.argv[1]), sys.argv[2], int(sys.argv[3]) if len(sys.argv) > 3 else 1
HERE, MAC = os.path.dirname(os.path.abspath(__file__)), sys.platform == 'darwin'
BOX = ['sandbox-exec', '-f', HERE+'/box.sb'] if MAC else []
def port():
    s = socket.socket(); s.bind(('127.0.0.1', 0)); p = s.getsockname()[1]; s.close(); return p
class Provider(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'
    def log_message(self, *a): pass
    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get('Content-Length') or 0))
        if b'LONGSTREAM' in raw:
            self.send_response(200); self.send_header('Content-Type', 'text/event-stream'); self.send_header('Transfer-Encoding', 'chunked'); self.end_headers()
            def put(s): b = s.encode(); self.wfile.write(b'%x\r\n%s\r\n' % (len(b), b)); self.wfile.flush()
            put('event: message_start\ndata: {"type":"message_start","message":{"usage":{"input_tokens":1,"output_tokens":1}}}\n\n'); i = 0
            while not ENOUGH.is_set(): put('event: content_block_delta\ndata: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x%d"}}\n\n' % i); i += 1; time.sleep(.5)
            put('event: message_stop\ndata: {"type":"message_stop"}\n\n'); self.wfile.write(b'0\r\n\r\n'); return
        body = b'{"type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1,"output_tokens":1}}'
        self.send_response(200); self.send_header('Content-Type', 'application/json'); self.send_header('Content-Length', str(len(body))); self.end_headers(); self.wfile.write(body)
    do_GET = do_POST
ENOUGH = threading.Event()
http.server.ThreadingHTTPServer.handle_error = lambda *a: None
def unix(path, url, method='GET', timeout=30):
    c = http.client.HTTPConnection('unix', timeout=timeout); s = socket.socket(socket.AF_UNIX); s.settimeout(timeout); s.connect(path); c.sock = s
    c.request(method, url); r = c.getresponse(); out = r.read().decode(); c.close(); return r.status, out
home = tempfile.mkdtemp(prefix='s14.', dir='/private/tmp' if MAC else '/tmp'); state = home+'/.subrouter'; os.makedirs(state+'/codex/accounts', 0o700); os.chmod(state, 0o700)
provider = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Provider); provider.daemon_threads = True; threading.Thread(target=provider.serve_forever, daemon=True).start()
up = 'http://127.0.0.1:%d' % provider.server_address[1]
os.makedirs(home+'/bin'); program, control, claude = home+'/bin/subrouter', state+'/supervisor.sock', state+'/claude.sock'; private, public = port(), port()
os.makedirs(home+'/path'); open(home+'/path/security', 'w').write('#!/bin/sh\necho The specified item could not be found in the keychain. >&2\nexit 44\n'); os.chmod(home+'/path/security', 0o755)
env = {'HOME': home, 'TMPDIR': home, 'PATH': home+'/path:/usr/bin:/bin:/usr/sbin:/sbin', 'RIG_STATE': state, 'HTTPS_PROXY': 'http://127.0.0.1:9', 'HTTP_PROXY': 'http://127.0.0.1:9', 'NO_PROXY': '127.0.0.1'}
def run(*a, **k): return subprocess.run([*BOX, *a], env=env, capture_output=True, text=True, timeout=300, **k)
print('home', home, 'private', private, 'public', public, 'supervisor', control)
for where in ('https://api.anthropic.com', 'https://chatgpt.com', 'https://1.1.1.1', 'http://127.0.0.1:31415/_subrouter/health'):
    c = subprocess.run([*BOX, 'curl', '--noproxy', '*', '-sS', '-m', '6', '-o', '/dev/null', where], capture_output=True, text=True)
    print('closed' if c.returncode else 'OPEN', where, c.stderr.strip()[:90]); assert c.returncode, 'this rig can reach '+where
shutil.copy(S+'/good', program)
conf = {'listen': '127.0.0.1:%d' % private}; conf.update({'claude_socket': claude} if SHAPE == 'mac' else {'public_listen': '127.0.0.1:%d' % public})
open(state+'/config.json', 'w').write(json.dumps(conf)); os.chmod(state+'/config.json', 0o600)
l = run(S+'/logins', '-test.run', 'TestLogins'); assert l.returncode == 0, l.stdout+l.stderr
token = run(program, 'token', 'mint', 'rig', '--role', 'membership').stdout.strip()
worker = ['--claude-upstream', up, '--codex-upstream', up+'/backend-api/codex', '--fetch-usage=false', '--sr-switch-interval', '10m']
if SHAPE == 'mac':
    env['SUBROUTER_CLAUDE_SOCKET'] = claude; shutil.copy(S+'/mac', home+'/bin/subrouter-supervisor'); open(state+'/worker-config.json', 'w').write(json.dumps({'args': ['serve', *worker], 'env': {}}))
    argv = [home+'/bin/subrouter-supervisor', 'supervise', '--addr', conf['listen'], '--control-socket', control, '--worker-bin', program, '--worker-stop-grace', '2m', '--drain-timeout', '90s', '--ready-timeout', '20s', '--worker-config', state+'/worker-config.json', '--', *worker]
    doors = ['private', 'claude']
else:
    argv = [home+'/bin/sup', 'supervise', '--addr', conf['listen'], '--control-socket', control, '--worker-bin', program, '--ready-timeout', '20s', '--drain-timeout', '7m', '--worker-stop-grace', '2m', '--', '--public-addr', conf['public_listen'], *worker]
    shutil.copy(S+'/box', home+'/bin/sup'); doors = ['private', 'public']
log = open(home+'/log', 'ab'); proc = subprocess.Popen([*BOX, *argv], env=env, stdout=log, stderr=log)
def status(): return json.loads(unix(control, '/_subrouter/supervisor-status')[1])
def said(): return open(home+'/log', errors='replace').read()
for _ in range(600):
    try: status(); break
    except (OSError, ValueError): time.sleep(.1); assert proc.poll() is None, said()[-3000:]
print('the supervisor says of itself', status().get('version'))
def conn(door):
    if door == 'claude': c = http.client.HTTPConnection('api.anthropic.com', timeout=150); s = socket.socket(socket.AF_UNIX); s.settimeout(150); s.connect(claude); c.sock = s; return c
    if door == 'public': return http.client.HTTPSConnection('127.0.0.1', public, timeout=150, context=ssl._create_unverified_context())
    return http.client.HTTPConnection('127.0.0.1', private, timeout=150)
def turn(c, door, who, text):
    h = {'Content-Type': 'application/json', 'anthropic-version': '2023-06-01', 'Authorization': 'Bearer '+(token if door == 'public' else 'subrouter'), 'X-Claude-Code-Session-Id': '%08x-2222-3333-4444-555555555555' % (sum(map(ord, who))*7919)}
    c.request('POST', '/v1/messages', json.dumps({'model': 'claude-opus-4-6', 'max_tokens': 1, 'messages': [{'role': 'user', 'content': text}]}), h)
got, lock, stop, PAD = collections.Counter(), threading.Lock(), threading.Event(), 'a'*65536
def load(door, n):
    "an agent that keeps its connection, as Claude Code does, and connects anew when it is told to"
    c = None
    while not stop.is_set():
        try:
            c = c or conn(door); turn(c, door, '%s-%d' % (door, n), PAD); r = c.getresponse(); r.read(); word = r.status
            if r.getheader('Connection', '').lower() == 'close': c.close(); c = None
        except Exception as e: word = type(e).__name__+' '+str(e)[:60]; c = None
        with lock: got[door, word] += 1
        time.sleep(.02)
streams = {}
def stream(door):
    try: c = conn(door); turn(c, door, 'stream-'+door, 'LONGSTREAM'); r = c.getresponse(); streams[door] = 'whole' if b'message_stop' in r.read() else 'broken'
    except Exception as e: streams[door] = repr(e)[:120]
threads = [threading.Thread(target=load, args=(d, n), daemon=True) for d in doors for n in range(2)]+[threading.Thread(target=stream, args=(d,), daemon=True) for d in doors]
for t in threads: t.start()
time.sleep(1)
def files():
    out = {}
    for f in sorted(os.listdir(home+'/bin')):
        if f.startswith('subrouter') and f != 'subrouter-supervisor': m = re.search(r' (v\S+) ', run(home+'/bin/'+f, 'version').stdout); out[f] = m and m[1]
    return out
def pid(): return status()['active_worker']['pid']
bad = []
def step(name, args, good, words, want):
    before, t = pid(), time.time(); p = run(program, *args); took = time.time()-t; text = (p.stdout+p.stderr).strip().replace(home, 'HOME'); now = files()
    ok = (p.returncode == 0) == good and re.search(words, text) and now == want and (good and 'already' not in text or name in ('fewer', 'noflag')) == (pid() != before)
    print('%s %-22s %.1fs %s | %s' % ('ok ' if ok else 'BAD', name, took, text, now)); sys.stdout.flush()
    if not ok: bad.append(name)
one, two = 'v9.9.1', 'v9.9.2'
at = {'subrouter': one}
for r in range(ROUNDS):
    for kind, words in (('dead', 'exited before readiness'), ('fewer', 'it has 0 accounts, and the one before had 4'), ('noflag', 'could not be the supervisor of this machine'), *((('hangs', 'readiness timed out'),) if r == 0 else ())):
        step(kind, ['update', S+'/'+kind], False, 'nothing changed, '+at['subrouter']+' still serves: .*'+words, at)
    was = at['subrouter']; new = two if was == one else one
    at = {'subrouter': new, 'subrouter.previous': was}
    step('forth', ['update', S+'/'+('good2' if new == two else 'good')], True, new+' serves now, with 4 accounts. Before: '+was, at)
    step('the same again', ['update', S+'/'+('good2' if new == two else 'good')], True, new+' serves already', at)
    at = {'subrouter': was, 'subrouter.previous': new}
    step('back', ['update', 'previous'], True, was+' serves now', at)
    at = {'subrouter': new, 'subrouter.previous': was}
    step('and forth', ['update', 'previous'], True, new+' serves now', at)
    # a shell that is killed: the old build is found again by the next update
    p = subprocess.Popen([*BOX, program, 'update', S+'/slow'], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    while not subprocess.run(['cmp', '-s', S+'/slow', program]).returncode == 0 and not os.path.exists(program+'.back') and p.poll() is None: time.sleep(.01)
    time.sleep(1); subprocess.run(['pkill', '-9', '-f', program+' update']); p.wait(); time.sleep(8)
    print('    killed in the middle:', files())
    at = {'subrouter': was, 'subrouter.previous': 'v9.9.7'}
    step('after a killed update', ['update', S+'/'+('good2' if was == two else 'good')], True, was+' serves now', at)
time.sleep(1); stop.set(); [t.join(10) for t in threads[:-len(doors)]]; ENOUGH.set(); [t.join(60) for t in threads[-len(doors):]]
failed = {k: v for k, v in got.items() if k[1] != 200}
print('requests', sum(got.values()), dict(got)); print('failed', failed); print('streams through all of it', streams)
text = said(); print('errors in the log', collections.Counter(re.sub(r'[0-9a-f-]{8,}|\d+', '#', x[x.find('ERROR'):][:150]) for x in text.splitlines() if ' ERROR ' in x).most_common(8))
t = time.time(); (proc.send_signal(signal.SIGTERM), proc.wait(150)); print('stopped after %.1f s with %s' % (time.time()-t, proc.returncode))
left = subprocess.run(['pgrep', '-f', home], capture_output=True, text=True).stdout.split(); print('left over', left)
if failed or bad or set(streams.values()) != {'whole'} or left:
    print('RESULT', SHAPE, 'BAD', bad, failed, streams, left); print(text[-6000:]); sys.exit(1)
print('RESULT', SHAPE, 'ok,', sum(got.values()), 'requests, 0 failed,', len(doors), 'streams whole'); shutil.rmtree(home, ignore_errors=True)
