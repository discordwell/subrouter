package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
)

const pin = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func put(t *testing.T, dir, text string) {
	t.Helper()
	if err := os.WriteFile(PathIn(dir), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// What is wrong is named, and the default counts: nothing in the file stops the daemon but a file that is none, and a token that
// is none, since without it the machine would be open.
func TestWhatIsWrongInTheFileIsNamedAndTheDefaultCounts(t *testing.T) {
	is := func(change func(*Settings)) Settings {
		s := Default()
		change(&s)
		return s
	}
	box := Box{Name: "one", Address: "https://203.0.113.5:31416", Pin: pin}
	const good = `{"name":"one","address":"https://203.0.113.5:31416","pin":"` + pin + `"}`
	for _, c := range []struct {
		name, file string
		want       Settings
		problem    string // of the one problem, "" for none
		broken     string // the file as a whole
	}{
		{name: "an empty object", file: `{}`, want: Default()},
		{name: "a key that no setting has", file: `{"lisen":"127.0.0.1:1","turns_per_account":3}`, want: is(func(s *Settings) { s.TurnsPerAccount = 3 }), problem: "lisen is no setting"},
		{name: "a key of an account", file: `{"accounts":{"a":{"kep":1,"keep":0.2}}}`, want: is(func(s *Settings) { s.Accounts = map[string]Account{"a": {Keep: 0.2}} }), problem: "accounts.a.kep"},
		{name: "a value of another kind", file: `{"public_admin":"yes"}`, want: Default(), problem: "public_admin is not true or false"},
		{name: "null", file: `{"public_admin":null}`, want: Default(), problem: "public_admin"},
		{name: "an address that is none", file: `{"listen":"everywhere"}`, want: Default(), problem: "listen"},
		{name: "a public address that is none", file: `{"public_listen":"0.0.0.0"}`, want: Default(), problem: "public_listen"},
		{name: "a time", file: `{"last_day":"36h"}`, want: is(func(s *Settings) { s.LastDay.Duration = 36 * time.Hour })},
		{name: "a time without a unit", file: `{"last_day":36}`, want: Default(), problem: "last_day is not a time such as"},
		{name: "a number past its bounds", file: `{"claim_under":1}`, want: Default(), problem: "claim_under is 1, and goes from"},
		{name: "turns under one", file: `{"turns_per_account":-1}`, want: Default(), problem: "turns_per_account"},
		{name: "memory without a unit that exists", file: `{"memory":"8GB"}`, want: Default(), problem: "memory"},
		{name: "memory that no daemon runs in", file: `{"memory":"8MiB"}`, want: Default(), problem: "memory"},
		{name: "memory as a number", file: `{"memory":2621440000}`, want: is(func(s *Settings) { s.Memory = 2500 << 20 })},
		{name: "a version that is none", file: `{"claude_code_version":"new"}`, want: Default(), problem: "claude_code_version"},
		{name: "a level that is none", file: `{"log_level":"loud"}`, want: Default(), problem: "log_level"},
		{name: "a socket without a full path", file: `{"claude_socket":"claude.sock"}`, want: Default(), problem: "claude_socket"},
		{name: "a whole account kept back", file: `{"accounts":{"a":{"keep":1}}}`, want: is(func(s *Settings) { s.Accounts = map[string]Account{} }), problem: "accounts.a.keep"},
		{name: "access for nobody", file: `{"tailscale_access":{"users":[]}}`, want: is(func(s *Settings) { s.TailscaleAccess.Users = []string{} })},
		{name: "access by a word", file: `{"tailscale_access":"everybody"}`, want: Default(), problem: "tailscale_access"},
		{name: "one bad box beside a good one", file: `{"boxes":[{"name":"two","address":"203.0.113.6"},` + good + `]}`, want: is(func(s *Settings) { s.Boxes = []Box{box} }), problem: "boxes.two.address"},
		{name: "a pin that is none", file: `{"boxes":[{"name":"one","address":"https://203.0.113.5:31416","pin":"abc"}]}`, want: Default(), problem: "boxes.one.pin"},
		{name: "a pin behind the address", file: `{"boxes":[{"name":"one","address":"https://203.0.113.5:31416#` + pin + `"}]}`, want: Default(), problem: "boxes.one.address has more in it"},
		{name: "a box twice", file: `{"boxes":[` + good + `,` + strings.Replace(good, "one", "ONE", 1) + `]}`, want: is(func(s *Settings) { s.Boxes = []Box{box} }), problem: "boxes.ONE.name"},
		{name: "a box near at no Tailscale address", file: `{"boxes":[` + strings.Replace(good, `"pin"`, `"near":"192.168.1.2","pin"`, 1) + `]}`, want: is(func(s *Settings) { s.Boxes = []Box{box} }), problem: "boxes.one.near"},
		{name: "a token in the clear", file: `{"boxes":[{"name":"one","address":"http://203.0.113.5:31415","token":"t"}]}`, want: Default(), problem: "boxes.one.address is plain http"},
		{name: "a token in the clear to a name", file: `{"boxes":[{"name":"one","address":"http://box.example.com:31415","token":"t"}]}`, want: Default(), problem: "boxes.one.address is plain http"},
		{name: "plain http over Tailscale and to this machine", file: `{"boxes":[{"name":"one","address":"http://100.64.0.7:31415"},{"name":"two","address":"http://[::1]:31415"}]}`,
			want: is(func(s *Settings) {
				s.Boxes = []Box{{Name: "one", Address: "http://100.64.0.7:31415"}, {Name: "two", Address: "http://[::1]:31415"}}
			})},
		{name: "a pin that nothing shows", file: `{"boxes":[{"name":"one","address":"http://100.64.0.7:31415","pin":"` + pin + `"}]}`, want: Default(), problem: "boxes.one.pin is of a certificate"},
		{name: "a box whose token is none", file: `{"boxes":[` + strings.Replace(good, `"pin"`, `"token":"two words","pin"`, 1) + `]}`, want: Default(), problem: "boxes.one.token"},

		{name: "a token that is none", file: `{"token":17}`, broken: "token is no token"},
		{name: "an empty token", file: `{"token":""}`, broken: "token is no token"},
		{name: "a token of two lines", file: `{"token":"a\nb"}`, broken: "token is no token"},
		{name: "torn", file: `{"listen":"127.0`, broken: "no JSON"},
		{name: "a list", file: `[]`, broken: "no JSON object"},
		{name: "nothing", file: ``, broken: "no JSON"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			put(t, dir, c.file)
			got, problems, err := Read(dir)
			if c.broken != "" {
				if err == nil || !strings.Contains(err.Error(), c.broken) {
					t.Fatalf("error %v, want one that says %q", err, c.broken)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("counts:\n%+v\nwant:\n%+v", got, c.want)
			}
			if c.problem == "" && len(problems) > 0 || c.problem != "" && (len(problems) != 1 || !strings.Contains(problems[0], c.problem)) {
				t.Errorf("problems %q, want one about %q", problems, c.problem)
			}
		})
	}
}

// A file that cannot be used costs nothing while there is a good copy of it, and without one there is no daemon.
func TestTheLastGoodCopyCountsWhileTheFileCannotBeUsed(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, `{"turns_per_account":12}`)
	if err := KeepGood(dir); err != nil {
		t.Fatal(err)
	}
	spoils := map[string]func() error{
		"torn": func() error { return os.WriteFile(PathIn(dir), []byte(`{"turns_per_account":`), 0o600) },
		"open to others": func() error {
			return errorsOf(os.WriteFile(PathIn(dir), []byte(`{"turns_per_account":3}`), 0o600), os.Chmod(PathIn(dir), 0o644))
		},
		"gone":              func() error { return nil },
		"a folder":          func() error { return os.Mkdir(PathIn(dir), 0o700) },
		"a link to nowhere": func() error { return os.Symlink("nowhere", PathIn(dir)) },
		"with a token of 17": func() error {
			return os.WriteFile(PathIn(dir), []byte(`{"token":17}`), 0o600)
		},
	}
	for name, spoil := range spoils {
		if err := errorsOf(os.RemoveAll(PathIn(dir)), spoil()); err != nil {
			t.Fatal(err)
		}
		settings, _, broken, err := Load(dir)
		if err != nil || broken == nil || settings.TurnsPerAccount != 12 {
			t.Errorf("%s: turns %d, broken %v, error %v; want 12 of the copy, and why", name, settings.TurnsPerAccount, broken, err)
		}
		if !Exists(dir) {
			t.Errorf("%s: the machine counts as one without the file, and would go back to the places from before", name)
		}
		if KeepGood(dir) == nil {
			t.Errorf("%s: kept as a good copy", name)
		}
	}
	if err := os.Remove(filepath.Join(dir, lastGoodName)); err != nil {
		t.Fatal(err)
	}
	delete(spoils, "gone") // with no copy either, nobody has set anything there
	for name, spoil := range spoils {
		if err := errorsOf(os.RemoveAll(PathIn(dir)), spoil()); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := Load(dir); err == nil {
			t.Errorf("%s, and no copy: the daemon starts on the defaults", name)
		}
	}
}

// What a process runs with stays while the file cannot be used, and what it took last is what the next one starts on. Until
// 2026-12-23 the copy was made when a worker started, so a box that was removed since came back on the day when the file broke.
func TestWhatRunsStaysWhenTheFileBreaks(t *testing.T) {
	const one = `{"name":"one","address":"https://203.0.113.5:31416","pin":"` + pin + `","token":"srk_one"}`
	const two = `{"name":"two","address":"https://203.0.113.6:31416","token":"srk_two"}`
	names := func(s Settings) (names []string) {
		for _, box := range s.Boxes {
			names = append(names, box.Name)
		}
		return names
	}
	dir := t.TempDir()
	runs := func(when string, wantBroken bool, want ...string) []string {
		t.Helper()
		settings, problems, broken, err := Now(dir)
		if err != nil || (broken != nil) != wantBroken || !slices.Equal(names(settings), want) {
			t.Fatalf("%s: runs with %v, broken %v, error %v; want %v", when, names(settings), broken, err, want)
		}
		return problems
	}
	put(t, dir, `{"boxes":[`+one+`,`+two+`]}`)
	runs("at the start", false, "one", "two")
	put(t, dir, `{"boxes":[`+one+`]}`)
	runs("a box less", false, "one")
	put(t, dir, `{"boxes":[`)
	runs("torn", true, "one")
	runs("torn, asked again", true, "one")
	if err := os.Remove(PathIn(dir)); err != nil {
		t.Fatal(err)
	}
	runs("gone", true, "one")
	if err := os.Remove(filepath.Join(dir, lastGoodName)); err != nil {
		t.Fatal(err)
	}
	runs("gone, and its copy too", true, "one")
	put(t, dir, `{"boxes":[`+one+`]}`)
	runs("back", false, "one")
	put(t, dir, `{"boxes":[`)
	forget(dir)
	runs("torn, in a new process", true, "one")
	put(t, dir, `{"boxes":[`+one+`,`+two+`]}`)
	runs("whole again", false, "one", "two")

	// A slip in one box costs that box nothing while the process runs: it goes on as it was, and the slip is named.
	put(t, dir, `{"turns_per_account":9,"boxes":[`+strings.Replace(one, pin, "abc", 1)+`,`+two+`]}`)
	if problems := runs("a slip in a pin", false, "two", "one"); len(problems) != 1 || !strings.Contains(problems[0], "boxes.one.pin") || !strings.Contains(problems[0], "as it was") {
		t.Errorf("the slip is named as %q", problems)
	}
	if settings, _, _, _ := Now(dir); settings.TurnsPerAccount != 9 || settings.Boxes[1].Pin != pin {
		t.Errorf("beside the slip %+v counts", settings)
	}
	put(t, dir, `{"boxes":[`+two+`]}`)
	runs("the box removed", false, "two")

	// A box is gone whatever is wrong with another whose name begins with its own.
	put(t, dir, `{"boxes":[`+one+`,`+two+`]}`)
	runs("both again", false, "one", "two")
	put(t, dir, `{"boxes":[{"name":"one.b","address":"https://203.0.113.7:31416","pin":"abc"},`+two+`]}`)
	runs("one removed, and a slip in one.b", false, "two")

	// Nobody types an empty token by mistake: whoever blanks it wants nothing sent there.
	put(t, dir, `{"boxes":[`+one+`,`+two+`]}`)
	runs("both once more", false, "one", "two")
	put(t, dir, `{"boxes":[`+strings.Replace(one, "srk_one", "", 1)+`,`+two+`]}`)
	if problems := runs("a blank token", false, "two"); len(problems) != 1 || !strings.Contains(problems[0], "boxes.one.token is empty") || strings.Contains(problems[0], "as it was") {
		t.Errorf("the blank token is named as %q", problems)
	}
}

// A value that nobody can use leaves the one that counted before, in the daemon that runs and in the one that a deploy starts after it,
// and is named with what counts. So a slip in a number never sets it back to a default that the person left long ago.
// Who may administer is the exception: a slip there lets nobody in.
func TestAWrongValueLeavesTheLastGoodOne(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, `{"last_day":"36h","log_level":"warn","public_admin":true,"accounts":{"a":{"keep":0.2}}}`)
	if _, problems, _, err := Now(dir); err != nil || len(problems) > 0 {
		t.Fatal(err, problems)
	}
	put(t, dir, `{"last_day":"36 hours","log_level":"loud","accounts":{"a":{"keep":20,"turns":9}},"claim_under":0.05,"public_admin":"off"}`)
	goesBy := func(who string, settings Settings, problems []string, broken, err error) {
		t.Helper()
		if err != nil || broken != nil || settings.LastDay.Hours() != 36 || settings.LogLevel != "warn" || settings.Accounts["a"] != (Account{Keep: 0.2, Turns: 9}) || settings.ClaimUnder != 0.05 || settings.PublicAdmin {
			t.Errorf("%s goes by %+v (%v, %v)", who, settings, broken, err)
		}
		if said := strings.Join(problems, "\n"); len(problems) != 4 || !strings.Contains(said, "last_day is not a time such as 90m or 24h; 36h counts") || !strings.Contains(said, "accounts.a.keep is 20") {
			t.Errorf("%s says %q", who, problems)
		}
	}
	for _, who := range []string{"the daemon that runs", "the same, asked again"} {
		settings, problems, broken, err := Now(dir)
		goesBy(who, settings, problems, broken, err)
	}
	forget(dir)
	settings, problems, broken, err := Load(dir)
	goesBy("the next daemon", settings, problems, broken, err)
}

// Each token that the file named since this process read it first is known until the process ends.
func TestTokensOfTheFileSinceTheStart(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		file, now string
		since     []Secret
	}{
		{`{"token":"first"}`, "first", []Secret{"first"}},
		{`{"token":"second"}`, "second", []Secret{"first", "second"}},
		{`{"token":"third"}`, "third", []Secret{"first", "second", "third"}},
		{`{"tokn":"third"}`, "", []Secret{"first", "second", "third"}},
		{`{"token":"first"}`, "first", []Secret{"first", "second", "third"}},
	} {
		put(t, dir, c.file)
		if now, since := Tokens(dir); string(now) != c.now || !slices.Equal(since, c.since) {
			t.Errorf("%s: now %q, and %d since the start; want %q and %d", c.file, string(now), len(since), c.now, len(c.since))
		}
	}
}

// Behind a writer that hangs nobody waits for ever, nor without a word.
func TestAWriterThatHangsIsNamed(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, `{"turns_per_account":7}`)
	lock, err := accesstoken.Lock(PathIn(dir))
	if err != nil {
		t.Fatal(err)
	}
	was := accesstoken.LockPatience
	accesstoken.LockPatience = 200 * time.Millisecond
	t.Cleanup(func() { accesstoken.LockPatience = was })
	err = Change(dir, "", func(s *Settings) error { s.TurnsPerAccount = 8; return nil })
	if err == nil || !strings.Contains(err.Error(), "another program") || !strings.Contains(err.Error(), "config.json.lock") {
		t.Errorf("behind a writer that hangs: %v", err)
	}
	_ = lock.Close()
	if err := Change(dir, "", func(s *Settings) error { s.TurnsPerAccount = 8; return nil }); err != nil {
		t.Error(err)
	}
}

// Whoever writes the file writes all of it. So what it says and nobody can read is no reason to write it without that, and two
// who write at once take turns.
func TestAChangeLosesNothing(t *testing.T) {
	dir := t.TempDir()
	const box = `{"name":"two","address":"https://203.0.113.6:31416","pin":"abc","token":"srk_two","admin_token":"srk_admin"}`
	for name, c := range map[string]struct{ file, mends, names string }{
		"a box with a slip in its pin":  {`{"boxes":[` + box + `]}`, "log_level", "boxes.two.pin"},
		"a key of a newer build":        {`{"colour":"blue"}`, "log_level", "colour is no setting"},
		"a key of an account":           {`{"accounts":{"a":{"kep":0.1}}}`, "accounts.a.keep", "accounts.a.kep"},
		"a value of another kind":       {`{"turns_per_account":"many"}`, "log_level", "turns"},
		"a bad near address":            {`{"boxes":[{"name":"two","address":"https://203.0.113.6:31416","near":"192.168.1.2"}]}`, "", "boxes.two.near"},
		"a value whose name only looks": {`{"log_levels":"warn"}`, "log_level", "log_levels"},
	} {
		put(t, dir, c.file)
		err := Change(dir, c.mends, func(s *Settings) error { s.LogLevel = "warn"; return nil })
		if err == nil || !strings.Contains(err.Error(), c.names) || strings.Contains(err.Error(), "srk_") {
			t.Errorf("%s: %v, want a refusal that names %s and no token", name, err, c.names)
		}
		if now, _ := os.ReadFile(PathIn(dir)); string(now) != c.file {
			t.Errorf("%s: the file is now\n%s", name, now)
		}
	}
	// What is wrong with the very key that is set goes with it.
	put(t, dir, `{"log_level":"loud","turns_per_account":7}`)
	if err := Change(dir, "log_level", func(s *Settings) error { s.LogLevel = "warn"; return nil }); err != nil {
		t.Fatal(err)
	}
	if got, problems, err := Read(dir); err != nil || len(problems) > 0 || got.LogLevel != "warn" || got.TurnsPerAccount != 7 {
		t.Fatalf("after mending the file says %+v (%v, %v)", got, problems, err)
	}

	put(t, dir, `{"log_level":`)
	if got, _, broken, err := Load(dir); err != nil || broken == nil || got.LogLevel != "warn" {
		t.Fatalf("what sr wrote is no good copy for a daemon that never read it: %+v (%v, %v)", got, broken, err)
	}
	if err := Change(dir, "turns", func(s *Settings) error { s.TurnsPerAccount = 8; return nil }); err == nil {
		t.Error("a file that somebody has yet to correct was written over with its good copy")
	}
	// While the file is gone its good copy is changed, and it is not begun anew.
	if err := os.Remove(PathIn(dir)); err != nil {
		t.Fatal(err)
	}
	if err := Change(dir, "", func(s *Settings) error { s.LogLevel = "error"; return nil }); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{FileName, lastGoodName} {
		if got, _, err := readFile(filepath.Join(dir, name)); err != nil || got.TurnsPerAccount != 7 || got.LogLevel != "error" {
			t.Errorf("after a change without the file %s says %+v (%v)", name, got, err)
		}
	}
	put(t, dir, `{}`)

	var writers sync.WaitGroup
	for i := range 12 {
		writers.Go(func() {
			if err := Change(dir, "", func(s *Settings) error {
				value := "0.1"
				return Set(s, fmt.Sprintf("accounts.a%d.keep", i), &value)
			}); err != nil {
				t.Error(err)
			}
		})
	}
	writers.Wait()
	if got, _, err := Read(dir); err != nil || len(got.Accounts) != 12 {
		t.Errorf("of twelve changes at once %d are in the file (%v)", len(got.Accounts), err)
	}
}

// forget has the next reading be that of a new process.
func forget(dir string) {
	running.Lock()
	defer running.Unlock()
	delete(running.last, dir)
}

func errorsOf(all ...error) error {
	for _, err := range all {
		if err != nil {
			return err
		}
	}
	return nil
}

// What is written reads back as it was, says nothing of a default, and is closed to others.
func TestWhatIsWrittenReadsBack(t *testing.T) {
	dir := t.TempDir()
	was := Default()
	was.Token, was.TurnsPerAccount, was.Memory, was.WaitForBoxes.Duration = "own", 12, 2500<<20, 90*time.Second
	was.Accounts = map[string]Account{"me@example.com": {Keep: 0.05, PinnedOnly: true, Last: true, Turns: 30}}
	was.Boxes = []Box{{Name: "one", Address: "https://203.0.113.5:31416", Pin: pin, Near: "100.64.0.7", Token: "peer", AdminToken: "admin", SharesClients: true}}
	if err := Write(dir, was); err != nil {
		t.Fatal(err)
	}
	got, problems, err := Read(dir)
	if err != nil || len(problems) > 0 || !reflect.DeepEqual(got, was) {
		t.Fatalf("read back %+v (%v, %v), want %+v", got, problems, err, was)
	}
	text, _ := os.ReadFile(PathIn(dir))
	if info, _ := os.Stat(PathIn(dir)); info.Mode().Perm() != 0o600 || strings.Contains(string(text), "listen") {
		t.Errorf("mode %v, text:\n%s", info.Mode(), text)
	}
	was.Boxes[0].Pin = "abc"
	if Write(dir, was) == nil {
		t.Error("a box that would not count was written")
	}
	if after, _ := os.ReadFile(PathIn(dir)); string(after) != string(text) {
		t.Error("a refused write changed the file")
	}
}

func TestSetChangesOneSettingAndRefusesWhatWouldNotCount(t *testing.T) {
	settings := Default()
	value := func(s string) *string { return &s }
	for _, c := range []struct {
		key   string
		value *string
		check func(Settings) bool
	}{
		{"listen", value("100.64.0.1:31415"), func(s Settings) bool { return s.Listen == "100.64.0.1:31415" }},
		{"claim_resets", value("true"), func(s Settings) bool { return *s.ClaimResets }},
		{"claim_resets", value("false"), func(s Settings) bool { return !*s.ClaimResets }},
		{"memory", value("2GiB"), func(s Settings) bool { return s.Memory == 2<<30 }},
		{"last_day", value("36h"), func(s Settings) bool { return s.LastDay.Hours() == 36 }},
		{"last_day", nil, func(s Settings) bool { return s.LastDay == Default().LastDay }},
		{"tailscale_access.users", value("a@example.com, b@example.com"), func(s Settings) bool {
			return slices.Equal(s.TailscaleAccess.Users, []string{"a@example.com", "b@example.com"})
		}},
		{"accounts.me.too@example.com.keep", value("0.1"), func(s Settings) bool { return s.Accounts["me.too@example.com"].Keep == 0.1 }},
		{"accounts.me.too@example.com.keep", nil, func(s Settings) bool { return len(s.Accounts) == 0 }},
		{"listen", nil, func(s Settings) bool { return s.Listen == DefaultListen }},
		{"tailscale_access", nil, func(s Settings) bool { return len(s.TailscaleAccess.Users) == 0 }},
	} {
		if err := Set(&settings, c.key, c.value); err != nil || !c.check(settings) {
			t.Errorf("%s: %v, now %+v", c.key, err, settings)
		}
	}
	before := settings
	for key, bad := range map[string]string{"turns_per_account": "-1", "listen": "here", "claim_resets": "maybe", "spare_scarce_models": "yes", "colour": "blue", "accounts.me.keep": "2",
		"accounts.me.colour": "blue", "accounts": "{}", "tailscale_access": "all", "boxes": "[]", "memory": "much", "listen.port": "1"} {
		if err := Set(&settings, key, &bad); err == nil || !reflect.DeepEqual(settings, before) {
			t.Errorf("%s %s: error %v, now %+v", key, bad, err, settings)
		}
	}
}
