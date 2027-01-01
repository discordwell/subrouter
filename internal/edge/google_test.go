//go:build edge

package edge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

func init() { scenarios = append(scenarios, googleStories...) }

// agySaid lays down what Google's program told a command on this machine last: more than any account here has, and one limit without a figure.
func (m *Machine) agySaid() {
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	must(os.WriteFile(filepath.Join(m.home, ".subrouter/agy-usage.json"), fmt.Appendf(nil,
		`{"read_at":%q,"asked_at":%[1]q,"limits":[{"id":"gemini-weekly","left_pct":70,"back_at":%q},{"id":"gemini-5h","back_at":%q},{"id":"3p-weekly","left_pct":90,"back_at":%[2]q},{"id":"3p-5h","left_pct":100,"back_at":%[3]q}]}`,
		at(0), at(90*time.Hour), at(4*time.Hour)), 0o600))
	must(os.WriteFile(filepath.Join(m.home, ".subrouter/google-accounts.json"), fmt.Appendf(nil, `{"here":%q}`, m.name), 0o600))
}

// named is whom a page of the daemon names, by its entries' fields id and pool.
func (m *Machine) named(path, list string) string {
	_, body := m.call("GET", path, nil)
	var page map[string]json.RawMessage
	must(json.Unmarshal(body, &page))
	var entries []struct {
		ID, Pool string
		Pools    []string
	}
	must(json.Unmarshal(page[list], &entries))
	var names []string
	for _, e := range entries {
		names = append(names, e.ID+" at "+strings.Join(append(e.Pools, strings.Fields(e.Pool)...), ", "))
	}
	slices.Sort(names)
	return strings.Join(names, "; ")
}

// itsAgy is Google's program as it was measured (1.6.7, ~/.gemini and a made-up login): who is signed in stands in a file of the folder
// that it is given, or in the Keychain, which has one login for all folders. ~/asked has what it was started for, and on whose login.
const itsAgy = `#!/bin/sh
folder=antigravity-cli
case "$1" in --app_data_dir=*)
  [ -e ~/no-option ] && { echo "flags provided but not defined: -app_data_dir" >&2; exit 2; }
  folder=${1#*=}; shift;;
esac
here=~/.gemini/$folder login=~/keychain
[ "$AGY_CLI_FORCE_FILE_TOKEN_STORAGE" = true ] && [ ! -e ~/no-variable ] && login=$here/antigravity-oauth-token
who=$(cat "$login" 2>/dev/null)
case "$1 $2" in
"login --status") [ "$who" ] || [ -e ~/api-key -a -e "$here/settings.json" ] && exit; echo "Error: not signed in; run 'agy login' to sign in" >&2; exit 1;;
"login ") [ -e ~/api-key ] && { echo "Using Gemini API key; Google OAuth login is not needed."; exit; }
  echo "Google's page opens in the browser."; mkdir -p "$here/log"
  [ -e ~/signs-in ] || { echo "Error: nobody signed in" >&2; exit 1; }
  cat ~/signs-in > "$login"; exit;;
esac
[ "$who" ] || { echo "Error: authentication required" >&2; exit 1; }
if [ "$1" = usage ]; then
  echo "asked what $who has left" >> ~/asked
  cat ~/"$who"; exit
fi
while [ $# -gt 0 ]; do case "$1" in
  --output-format) json=1;;
  --conversation) id=$2;;
  --continue) id=$(sed -n 's/.*": "\(.*\)".*/\1/p' "$here/cache/last_conversations.json");;
esac; shift; done
if [ "$id" ]; then [ -e "$here/conversations/$id.db" ] || { echo "error: conversation \"$id\" not found" >&2; exit 1; }
else id=$who-$(($(ls "$here/conversations" 2>/dev/null | wc -l) + 1)); fi
mkdir -p "$here/conversations" "$here/cache" "$here/brain/$id"
echo turn >> "$here/conversations/$id.db"
printf '{\n  "%s": "%s"\n}\n' "$PWD" "$id" > "$here/cache/last_conversations.json"
says="$who, turn $(($(wc -l < "$here/conversations/$id.db"))) of $id"
[ "$json" ] || { echo "$says, a chat"; [ -e ~/nests ] || exit 0; then=$(cat ~/nests); rm ~/nests; exec $then; }
cat > /dev/null
cp ~/picture.jpg "$here/brain/$id/"
[ -e ~/"$who-closed" ] && { echo '{"event":"result","result":{"conversation_id":"'$id'","status":"ERROR","error":"'"$(cat ~/"$who-closed")"'"}}'; exit 1; }
echo '{"event":"init","conversation_id":"'$id'","init":{"model":"gemini-4-neon"}}'
echo '{"event":"result","result":{"conversation_id":"'$id'","status":"SUCCESS","response":"'"$says"'"}}'
`

// googler is a machine with Google's program, in which ann is signed in.
type googler struct{ *Proc }

func (s *Stage) googler(name string) googler {
	g := googler{s.daemon(name).(*Proc)}
	var picture bytes.Buffer
	must(jpeg.Encode(&picture, image.NewGray(image.Rect(0, 0, 8, 8)), nil))
	for name, text := range map[string]string{"bin/agy": itsAgy, "keychain": "ann", "picture.jpg": picture.String(), "work/brief.md": "hello",
		".gemini/antigravity-cli/settings.json": `{"colorScheme":"dark"}`} {
		must(os.MkdirAll(filepath.Dir(filepath.Join(g.home, name)), 0o700))
		must(os.WriteFile(filepath.Join(g.home, name), []byte(text), 0o700))
	}
	g.env = append(g.env, "PATH="+filepath.Join(g.home, "bin")+":/usr/bin:/bin")
	return g
}

func (g googler) puts(name, text string) {
	must(os.WriteFile(filepath.Join(g.home, name), []byte(text), 0o600))
}

// has is what somebody has left from now on, in percent: of five hours, which are full again in two, and of the week, which is in three
// days. Some minutes lie between their weeks, or the seconds of the test would say who stands first in a table.
func (g googler) has(who string, five, week float64) {
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	g.puts(who, fmt.Sprintf(`{"command":{"data":{"groups":[{"buckets":[{"id":"gemini-5h","remaining_fraction":%g,"reset_time":%q},{"id":"gemini-weekly","remaining_fraction":%g,"reset_time":%q}]}]}}}`,
		five/100, at(2*time.Hour), week/100, at(72*time.Hour+time.Duration(who[0]-'a')*5*time.Minute)))
}

// later has every figure that sr wrote down be an hour old.
func (g googler) later() {
	files := must1(filepath.Glob(filepath.Join(g.home, ".subrouter/agy-usage*.json")))
	for _, file := range files {
		var usage map[string]any
		must(json.Unmarshal(must1(os.ReadFile(file)), &usage))
		usage["read_at"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		must(os.WriteFile(file, must1(json.Marshal(usage)), 0o600))
	}
}

var (
	ofAClock = regexp.MustCompile(`(?:(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun) )?(?:(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) +\d+ )?\d\d:\d\d(?: UTC)?`)
	aWhile   = regexp.MustCompile(`\b(?:\d+d(?:\d+h)?|\d+h\d+m)\b`)
	ofAJob   = regexp.MustCompile(`gemini-[0-9a-f]{6}\b`)
	gaps     = regexp.MustCompile(` {2,}|─+|-{3,}`)
)

// runs is what a command prints, what it says beside that, and its exit status.
func (g googler) runs(args ...string) (out, beside string, code int) {
	c := exec.Command(filepath.Join(workFolder, "subrouter"), args...)
	var first, second strings.Builder
	c.Env, c.Dir, c.Stdout, c.Stderr = g.env, filepath.Join(g.home, "work"), &first, &second
	_ = c.Run()
	return first.String(), second.String(), c.ProcessState.ExitCode()
}

// does puts on the tape what a person sees, and then whom Google's program was asked about for that.
func (g googler) does(args ...string) {
	out, beside, code := g.runs(args...)
	g.w.tape.line("$ sr %s   [exit %d]", strings.Join(args, " "), code)
	g.saw(beside + "\n" + out)
	g.asked()
}

// saw leaves out times and IDs, and the width of a table that goes by them.
func (g googler) saw(said string) {
	said = ofAJob.ReplaceAllString(said, "JOB")
	said = aWhile.ReplaceAllString(ofAClock.ReplaceAllString(said, "TIME"), "…")
	said = gaps.ReplaceAllStringFunc(strings.ReplaceAll(said, g.home, "~"), func(gap string) string { return map[bool]string{true: "  ", false: "--"}[gap[0] == ' '] })
	for _, line := range strings.Split(said, "\n") {
		if line = strings.TrimRight(line, " "); line != "" {
			g.w.tape.line("    %s", line)
		}
	}
}

// job is sr agent, whose answer is a page of JSON.
func (g googler) job(args ...string) (id string) {
	out, beside, code := g.runs(append([]string{"agent"}, args...)...)
	var r struct {
		ID, Status, Answer, Error, Fix string
		Accounts                       []string
	}
	must(json.Unmarshal([]byte(out), &r))
	g.w.tape.line("$ sr agent %s   [exit %d]", ofAJob.ReplaceAllString(strings.Join(args, " "), "JOB"), code)
	g.saw(fmt.Sprintf("%s on %q: %s", r.Status, r.Accounts, strings.Join(strings.Fields(r.Answer+r.Error), " ")))
	if r.Fix != "" {
		g.saw("What mends it: " + r.Fix)
	}
	g.saw(beside)
	g.asked()
	return r.ID
}

func (g googler) asked() {
	file := filepath.Join(g.home, "asked")
	if body, err := os.ReadFile(file); err == nil {
		lines := strings.Split(strings.TrimSpace(string(body)), "\n")
		// Several are asked at once.
		counts := map[string]int{}
		for _, line := range lines {
			counts[line]++
		}
		for _, who := range []string{"ann", "ben", "cat"} {
			if line := "asked what " + who + " has left"; counts[line] > 0 {
				g.w.tape.line("  Google is %s: %d", line, counts[line])
			}
		}
		must(os.Remove(file))
	}
}

func (g googler) folder(name string) string {
	var all []string
	entries, err := os.ReadDir(filepath.Join(g.home, ".gemini", name))
	if err != nil {
		return "not there"
	}
	for _, e := range entries {
		what := e.Name()
		if to, err := os.Readlink(filepath.Join(g.home, ".gemini", name, e.Name())); err == nil {
			what += " -> " + to
		}
		all = append(all, what)
	}
	return strings.Join(all, ", ")
}

// signsIn has somebody added without a word on the tape.
func (g googler) signsIn(who, account string) {
	g.puts("signs-in", who)
	if _, said, code := g.runs("google", "add", account, "--yes"); code != 0 {
		panic(said)
	}
	must(os.Remove(filepath.Join(g.home, "signs-in")))
	_ = os.Remove(filepath.Join(g.home, "asked"))
}

// page is what the daemon's page has of Google's accounts.
func (g googler) page() {
	_, body := g.call("GET", "/_subrouter/pool.json", nil)
	var page struct {
		Google []struct {
			Label, Error string
			Windows      []struct {
				Name        string
				UsedPercent float64
			}
		}
	}
	must(json.Unmarshal(body, &page))
	g.w.tape.line("the daemon's page: %+v", page.Google)
	g.asked()
}

var googleStories = []Scenario{
	{"the-login-of-googles-program-takes-no-turn", virtual, func(s *Stage) {
		// It stands among the accounts, with more left than any of them, here and at the box.
		mac, box := s.macAndBox([]*Account{{Name: "m1", Week: 90, WeekRolls: hours(90)}}, []*Account{{Name: "b1", Codex: true, Week: 90, WeekRolls: hours(90)}})
		mac.agySaid()
		box.agySaid()
		time.Sleep(10 * time.Minute)
		mac.chat("s1", opus).turn()
		mac.chat("x1", gpt).turn()
		for _, m := range []*Machine{mac, box} {
			for _, page := range [][2]string{{"/_subrouter/pool.json", "rows"}, {"/_subrouter/budget.json", "accounts"}} {
				s.say("%s has in %s: %s", m.name, page[0], m.named(page[0], page[1]))
			}
		}
		s.set("m1", func(a *Account) { a.Week = 100 })
		s.set("b1", func(a *Account) { a.Week = 100 })
		mac.settle()
		box.settle()
		s.say("every account is used up, and Google's is not")
		mac.chat("s2", opus).turn()
		mac.chat("x2", gpt).turn()
		for _, command := range [][]string{{"status"}, {"status", "agy"}, {"plot"}, {"reset"}} {
			s.say("$ sr %s\n%s", strings.Join(command, " "), regexp.MustCompile(` +\n`).ReplaceAllString(mac.says(command...), "\n"))
		}
	}},
	{"a-second-google-account-is-added", onLinux, func(s *Stage) {
		g := s.googler("mac")
		g.has("ann", 50, 60)
		g.has("ben", 90, 80)
		g.does("gemini")
		g.does("google", "add", "work")
		g.does("google", "add", "../work")
		g.types("google add work", [2]string{"[y/N]", "\n"})
		s.say("  the folder: %s", g.folder("antigravity-cli-work"))
		g.types("google add work", [2]string{"[y/N]", "y\n"})
		s.say("  nobody signed in. The folder: %s", g.folder("antigravity-cli-work"))
		g.does("status")
		s.say("with an API key in its settings Google's program needs nobody to sign in")
		g.puts("api-key", "")
		g.does("google", "add", "work")
		must(os.Remove(filepath.Join(g.home, "api-key")))
		g.puts("signs-in", "ben")
		g.types("add google work")
		s.say("  the folder: %s", g.folder("antigravity-cli-work"))
		g.asked()
		g.does("status")
		g.page()
		g.does("google", "remove", "agy")
		g.does("google", "remove", "work")
		s.say("  the folder: %s", g.folder("antigravity-cli-work"))
		g.does("status")
	}},
	{"google-accounts-take-turns", onLinux, func(s *Stage) {
		g := s.googler("mac")
		g.has("ann", 90, 10)
		g.has("ben", 90, 80)
		g.signsIn("ben", "work")
		run := []string{"gemini", "-m", "gemini-4-neon", "-e", "low", "-f", "brief.md"}
		first := g.job(run...)
		g.does("image", "a hover tank")
		s.say("the other has its five hours used up")
		g.has("ben", 0, 79)
		g.later()
		second := g.job(run...)
		g.does("image", "a tank", "-o", "tank.jpg")
		g.does("gemini")
		s.say("a conversation goes on where it lies")
		g.job("resume", second, "-f", "brief.md")
		g.job("resume", first, "-f", "brief.md")
		g.does("gemini", "--conversation", "ben-1")
		g.does("gemini", "--continue")
		program := filepath.Join(workFolder, "subrouter")
		s.say("an agent in a chat of work starts Google's program on its own login")
		g.puts("nests", program+" agy")
		g.does("gemini", "--conversation", "ben-1")
		s.say("a look at the accounts while a chat is open")
		g.puts("nests", program+" status")
		g.does("gemini", "--conversation", "ben-1")
		s.say("now ann has used up her week")
		g.has("ann", 90, 0)
		g.later()
		g.job(run...)
		g.job(run...)
		g.does("gemini")
		g.does("image", "a tank", "-o", "tank.jpg")
		g.does("status")
	}},
	{"google-closes-an-account", onLinux, func(s *Stage) {
		g := s.googler("mac")
		g.has("ann", 90, 20)
		g.has("ben", 90, 50)
		g.has("cat", 90, 80)
		g.signsIn("ben", "work")
		g.signsIn("cat", "home")
		words := "TOS_VIOLATION: Gemini has been disabled in this account for violation of Terms of Service"
		g.puts("cat-closed", words)
		run := []string{"gemini", "-m", "gemini-4-neon", "-e", "low", "-f", "brief.md"}
		closed := g.job(run...)
		s.say("the one beside agy's own that is left has more to lose than that, and stands still")
		g.job(run...)
		g.job("resume", closed, "-f", "brief.md")
		g.does("status")
		s.say("to remove the closed one has nobody go on")
		g.does("google", "remove", "home")
		g.job(run...)
		g.does("google", "resume")
		g.job(run...)
		s.say("now agy's own is closed")
		g.has("ann", 90, 95)
		g.puts("ann-closed", words)
		g.later()
		g.job(run...)
		g.job(run...)
		g.does("gemini")
		must(os.Remove(filepath.Join(g.home, "ann-closed")))
		g.puts("signs-in", "ann")
		g.does("google", "add", "agy")
		g.job(run...)
		g.does("google", "resume")
	}},
	{"an-agy-that-mixes-its-accounts", onLinux, func(s *Stage) {
		for _, lost := range []string{"no-option", "no-variable"} {
			g := s.googler("mac with " + lost)
			g.has("ann", 90, 20)
			g.has("ben", 90, 80)
			g.signsIn("ben", "work")
			run := []string{"gemini", "-m", "gemini-4-neon", "-e", "low", "-f", "brief.md"}
			before := g.job(run...)
			s.say("a new version of agy has %s for it", strings.Replace(lost, "-", " ", 1))
			g.puts(lost, "")
			g.puts("signs-in", "cat")
			g.does("google", "add", "home", "--yes")
			g.later()
			g.job(run...)
			g.does("gemini")
			g.does("image", "a tank", "-o", "tank.jpg")
			g.job("resume", before, "-f", "brief.md")
		}
	}},
}
