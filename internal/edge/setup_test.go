//go:build edge

package edge

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// What somebody sees who has just installed the program and types sr setup.

func init() { scenarios = append(scenarios, newPeople...) }

// The made-up clients sign in with the login that lies ready for them, and send one turn where their settings say.
const (
	itsClaude = `#!/bin/sh
case "$*" in
"auth login --help") exit 0;;
"auth login --claudeai") echo "Opening the browser"; cp ~/ready/claude.json "$CLAUDE_CONFIG_DIR/.credentials.json"; exit;;
"auth status") echo '{"loggedIn":true,"email":"a1@example.com"}'; exit;;
esac
for word in "$@"; do [ "$last" = --settings ] && settings=$word; last=$word; done
of() { sed -n 's/.*"'$1'": "\([^"]*\)".*/\1/p' "$settings"; }
url=$(of ANTHROPIC_BASE_URL) token=$(of ANTHROPIC_AUTH_TOKEN)
session=11111111-2222-4333-8444-555555555555
while :; do
  code=$(curl -s -o /dev/null -w '%{http_code}' "$url/v1/messages?beta=true" -H "Authorization: Bearer $token" -H "X-Claude-Code-Session-Id: $session" -H 'Content-Type: application/json' \
    -d '{"model":"claude-haiku-4-5","max_tokens":9,"stream":true,"messages":[{"role":"user","content":"ready?"}]}')
  [ "$code" = 200 ] && break
  echo '{"type":"system","subtype":"api_retry","attempt":1,"error_status":'"$code"',"error":"server_error"}'; sleep 1
done
echo '{"type":"result","subtype":"success","result":"ready","session_id":"'$session'"}'
`
	itsCodex = `#!/bin/sh
case "$1 $2" in
"login status") exit 1;;
login*) cp ~/ready/codex.json "$CODEX_HOME/auth.json"; exit;;
esac
for word in "$@"; do case $word in openai_base_url=*) url=$(printf %s "${word#*=}" | tr -d '"');; esac; done
session=99999999-2222-4333-8444-555555555555
echo '{"type":"thread.started","thread_id":"'$session'"}'
code=$(curl -s -o /dev/null -w '%{http_code}' "$url/responses" -H "Authorization: Bearer its-own" -H "session-id: $session" -H "thread-id: $session" -H 'Content-Type: application/json' \
  -d '{"model":"gpt-5.6-sol","stream":true,"store":false,"instructions":"x","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"ready?"}]}]}')
[ "$code" = 200 ] || { echo '{"type":"turn.failed","error":{"message":"unexpected status '"$code"'"}}'; exit 1; }
echo '{"type":"item.completed","item":{"type":"agent_message","text":"ready"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`
)

// newcomer is a machine with both clients and no daemon, whose logins the browser gives as soon as somebody signs in.
func (s *Stage) newcomer(accounts ...*Account) *Proc {
	p := &Proc{w: s.World, name: "newcomer", port: freePort(), home: filepath.Join(s.dir, "newcomer")}
	must(os.RemoveAll(p.home)) // of the round before, with -count
	s.mu.Lock()
	s.add(accounts...)
	s.mu.Unlock()
	for name, text := range map[string]string{"bin/claude": itsClaude, "bin/codex": itsCodex, ".subrouter/config.json": fmt.Sprintf(`{"listen":"127.0.0.1:%d"}`, p.port),
		"ready/claude.json": string(accounts[0].file("max")), "ready/codex.json": string(must1(json.Marshal(accounts[1].codexAuth())))} {
		must(os.MkdirAll(filepath.Dir(filepath.Join(p.home, name)), 0o700))
		must(os.WriteFile(filepath.Join(p.home, name), []byte(text), 0o700))
	}
	must(os.Chmod(filepath.Join(p.home, ".subrouter/config.json"), 0o600))
	p.env = []string{"HOME=" + p.home, "TMPDIR=" + p.home, "PATH=" + filepath.Join(p.home, "bin") + ":/usr/bin:/bin", "TZ=UTC", "TERM=dumb", "NO_COLOR=1", "NO_PROXY=127.0.0.1",
		"HTTPS_PROXY=" + s.proxy, "SSL_CERT_FILE=" + s.ca, "GODEBUG=x509usefallbackroots=1", "EDGE_SECURITY=" + filepath.Join(os.Getenv("EDGE_WORK"), "security")}
	return p
}

// types runs a command at a real terminal, types each answer when its question stands there, and writes on the tape what the person saw.
func (p *Proc) types(command string, answers ...[2]string) {
	program := filepath.Join(os.Getenv("EDGE_WORK"), "subrouter")
	c := exec.Command("script", "-qec", program+" "+command, "/dev/null")
	if runtime.GOOS == "darwin" {
		c = exec.Command("script", append([]string{"-q", "/dev/null", program}, strings.Fields(command)...)...)
	}
	c.Env, c.Dir = p.env, p.home
	keys := must1(c.StdinPipe())
	out := must1(c.StdoutPipe())
	must(c.Start())
	late := time.AfterFunc(time.Minute, func() { _ = c.Process.Kill() })
	defer late.Stop()
	var seen strings.Builder
	for piece := make([]byte, 4096); ; {
		n, err := out.Read(piece)
		seen.Write(piece[:n])
		if len(answers) > 0 && strings.Contains(seen.String(), answers[0][0]) {
			_, _ = io.WriteString(keys, answers[0][1])
			answers = answers[1:]
		}
		if err != nil {
			break
		}
	}
	_ = c.Wait()
	said := strings.NewReplacer("\r", "", p.home, "~", os.Getenv("EDGE_WORK"), "", fmt.Sprint(p.port), "PORT", "^C", "").Replace(seen.String())
	said = regexp.MustCompile(`(?m)[ \t]+$`).ReplaceAllString(said, "")
	p.w.tape.line("$ sr %s\n    %s", command, strings.ReplaceAll(strings.TrimSpace(said), "\n", "\n    "))
}

var newPeople = []Scenario{
	{"somebody-new-types-sr-setup", real, func(s *Stage) {
		p := s.newcomer(&Account{Name: "a1", Week: 10, WeekRolls: hours(100)}, &Account{Name: "c1", Codex: true, Week: 10, WeekRolls: hours(100)})
		enter, end := [2]string{"Enter to start", "\n"}, [2]string{"until you end it", "\x03"}
		p.types("setup --no-background", enter, end)
		p.types("setup --no-background", enter, end)
		s.set("a1", func(a *Account) { a.Five, a.FiveRolls = 100, hours(3) })
		p.types("setup claude --no-background", enter)
	}},
}
