#!/usr/bin/env bash
# kit.sh <repository> <builds folder> <commit>...   builds each commit for a box, and three broken ones from the last. Prints NAME=commit lines.
set -euo pipefail
REPO=$1 OUT=$2; shift 2
SRC=$(mktemp -d)/src; git clone -q "$REPO" "$SRC"; cd "$SRC"; git config user.name proof; git config user.email proof@example.com
one() { # name
  local c; c=$(git rev-parse HEAD); mkdir -p "$OUT/$c"
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o "$OUT/$c/subrouter-linux-amd64" ./cmd/subrouter
  git archive HEAD ops | tar -x -C "$OUT/$c"; echo "$1=$c"
}
n=0; for c in "$@"; do git fetch -q origin "$c" 2>/dev/null || true; git checkout -q --detach "$c"; n=$((n + 1)); one "BUILD$n"; done
broken() { # name file old new: the last commit with one line more
  python3 - "$2" "$3" "$4" <<'P'
import sys; p, old, new = sys.argv[1:]; s = open(p).read(); assert s.count(old) == 1, (p, s.count(old)); open(p, "w").write(s.replace(old, new))
P
  gofmt -l "$2" >&2; git commit -qam "$1, for the proof"; one "$1"; git reset -q --hard HEAD~1
}
P=internal/proxy/proxy.go
broken NOTOKEN $P '		caller, authorized := s.proxyCaller(r)
' '		caller, authorized := s.proxyCaller(r)
		authorized = false
'
broken NOACCOUNT $P '		caller, authorized := s.proxyCaller(r)
' '		caller, authorized := s.proxyCaller(r)
		if r.Method == http.MethodPost {
			s.Logger.Warn("account selection failed", "reason", "account_selection", "error", "no account can be used")
			http.Error(w, "no non-exhausted accounts available", http.StatusServiceUnavailable)
			return
		}
'
broken NOSTART cmd/subrouter/main.go 'func serve(args []string) error {
' 'func serve(args []string) error {
	if len(args) >= 0 {
		return errors.New("this build does not start")
	}
'
