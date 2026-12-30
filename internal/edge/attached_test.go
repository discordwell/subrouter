//go:build edge

package edge

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func init() { scenarios = append(scenarios, attached...) }

// sr host: a machine that somebody reaches by ssh, whose agents use the pool of another one.
var attached = []Scenario{
	{"a-machine-that-ssh-reaches-uses-the-pool", onLinux, func(s *Stage) {
		p, port, public := s.daemon("laptop").(*Proc), freePort(), freePort()
		defer func() { portsLeft() <- port; portsLeft() <- public }()
		p.hold(liked("a1"), &Account{Name: "c1", Codex: true, Week: 40, WeekRolls: hours(90)})
		door := fmt.Sprintf("https://127.0.0.1:%d", public)
		p.setting("public_listen", strings.TrimPrefix(door, "https://"))
		p.restart()
		host := filepath.Join(p.home, "dev") // the home of somebody on a machine with nothing of ours
		must(os.MkdirAll(host, 0o700))
		p.has("ssh", "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift 2; done\ncd '"+host+"' && exec env -i HOME='"+host+"' PATH=/usr/bin:/bin sh -c \"$3\"\n")
		has := func() (files []string) {
			must(filepath.WalkDir(host, func(path string, entry os.DirEntry, err error) error {
				if must(err); entry.Type().IsRegular() {
					files = append(files, path)
				}
				return nil
			}))
			return files
		}
		sr := func(words ...string) {
			if out, code := p.runs(append([]string{"host"}, words...)...); code != 0 {
				panic(fmt.Sprintf("sr host %s: %s", strings.Join(words, " "), out))
			}
		}
		sr("attach", "dev", "--url", door, "--port", fmt.Sprint(port), "--version", filepath.Join(workFolder, "subrouter"))
		secret := strings.TrimSpace(string(must1(os.ReadFile(filepath.Join(host, ".local/share/subrouter-host/token")))))
		there := &Proc{w: p.w, doorURL: fmt.Sprintf("http://127.0.0.1:%d", port)}
		s.say("dev is attached, and agents there work")
		for _, model := range []string{opus, gpt} {
			c := there.chat("on-dev-"+model[:3], model)
			c.turn()
			c.turn()
		}
		logins := 0
		for _, file := range has() {
			for _, a := range s.accounts {
				if body := must1(os.ReadFile(file)); bytes.Contains(body, []byte(a.access)) || bytes.Contains(body, []byte(a.refresh)) {
					logins++
				}
			}
		}
		opens := func(path string) int {
			req := must1(http.NewRequest("GET", door+path, nil))
			req.Header.Set("Authorization", "Bearer "+secret)
			r := must1((&http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}).RoundTrip(req))
			r.Body.Close()
			return r.StatusCode
		}
		s.say("files there with a login: %d. Its token at the accounts of the pool: %d", logins, opens("/_subrouter/usage-status"))
		sr("detach", "dev")
		left, after := len(has()), opens("/_subrouter/usage-status")
		s.say("dev is detached. Files there: %d. Its token now: %d", left, after)
		if logins > 0 {
			s.judge.broke(loginsStayHere, "%d files on an attached machine hold a login", logins)
		}
		if left > 0 || after != 401 {
			s.judge.broke(noTokenNoService, "a machine that was detached has %d files, and its token is answered with %d", left, after)
		}
	}},
}
