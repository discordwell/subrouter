  provider messages as b1 (model claude-opus-5-6)
turn p1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-pool local)
$ sr claude move b1 two
    warning: could not repair Subrouter server "two" from Tailscale node node-of-two: run Tailscale status --json: fork/exec /Applications/Tailscale.app/Contents/MacOS/Tailscale: file does not exist
    note: two's private URL is out of reach (could not verify Tailscale for plaintext tenant routing); answered via public admin (https://198.51.100.3:8443)
    Moved "b1" to two. two is now its only owner.
  provider messages as b1 (model claude-opus-5-6)
turn p1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer two; x-subrouter-pool remote)
turn p-nobody claude-opus-5-6 -> 503 "requested account \"nobody\" not found here or on any peer" (x-subrouter-reason account_not_found)
it takes less than two minutes: true
the box with b1 restarts, and is back in 40 seconds
  provider messages as b1 (model claude-opus-5-6)
turn p-b1 claude-opus-5-6 -> 200 hello from b1 (x-subrouter-account b1; x-subrouter-peer two; x-subrouter-pool remote)
it takes less than two minutes: true
read usage: b1 b2 c1
