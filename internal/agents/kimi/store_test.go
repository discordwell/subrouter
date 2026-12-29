package kimi_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/agents/kimi"
)

type roundTrip func(*http.Request) string

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	status, said := 200, f(r)
	if _, err := fmt.Sscan(said, &status); err == nil {
		said = ""
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://elsewhere.example"}}, Body: io.NopCloser(strings.NewReader(said)), Request: r}, nil
}

func login(token string) kimi.CredentialInfo {
	return kimi.CredentialInfo{AccessToken: token, RefreshToken: "r-" + token, ExpiresAt: time.Now().Add(time.Hour), OAuthDeviceID: "device"}
}

func tokens(t *testing.T, store kimi.Store) (tokens string, err error) {
	t.Helper()
	all, err := store.ListAccounts(t.Context())
	for _, one := range all {
		tokens += one.Token + " "
	}
	return strings.TrimSpace(tokens), err
}

// The login of the person's own Kimi program is shown by sr, serves no turn, and is never renewed or
// written: two that renew one login sign each other out. A login that cannot be read, his or one of the
// pool, costs no other.
func TestThePersonsOwnKimiLoginIsLeftAlone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KIMI_CODE_HOME", home)
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	pool, all := kimi.ServingStore(), kimi.DefaultStore()
	if got, err := tokens(t, all); got != "" || err != nil {
		t.Errorf("on a machine without Kimi there is %q (%v)", got, err)
	}
	own := filepath.Join(home, "credentials", "kimi-code.json")
	const ended = `{"access_token":"own","refresh_token":"r-own","expires_at":1787144400,"token_type":"Bearer","expires_in":900}`
	if err := os.MkdirAll(filepath.Dir(own), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(own, []byte(ended), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"work", "home"} {
		if _, err := pool.SaveManagedCredential(name, login(name)); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := tokens(t, all); got != "own home work" || err != nil {
		t.Errorf("sr shows %q (%v), want his own and the two of the pool", got, err)
	}
	if got, err := tokens(t, pool); got != "home work" || err != nil {
		t.Errorf("turns go to %q (%v), want the two of the pool", got, err)
	}
	client := &http.Client{Transport: roundTrip(func(r *http.Request) string {
		t.Errorf("his login is renewed at %s", r.URL)
		return `{"access_token":"another","refresh_token":"another"}`
	})}
	shown, _ := all.ListAccounts(t.Context())
	for _, store := range []kimi.Store{pool, all} {
		if _, err := store.RefreshAccount(t.Context(), client, shown[0]); err == nil {
			t.Error("his login serves a turn")
		}
	}
	if _, ok, err := pool.RemoveManagedAccount("work"); !ok || err != nil {
		t.Fatalf("removed: %t (%v)", ok, err)
	}
	if now, err := os.ReadFile(own); string(now) != ended {
		t.Errorf("his file has changed: %s (%v)", now, err)
	}

	if _, err := pool.SaveManagedCredential("torn", login("torn")); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(os.Getenv("SUBROUTER_STATE_DIR"), "kimi", "*.json"))
	for _, file := range append(files, own) {
		if text, _ := os.ReadFile(file); strings.Contains(string(text), "torn") || file == own {
			_ = os.WriteFile(file, []byte("no login"), 0o600)
		}
	}
	if got, err := tokens(t, all); got != "home" || err == nil || !strings.Contains(err.Error(), "kimi-subscription:torn") || !strings.Contains(err.Error(), "CLI") {
		t.Errorf("beside two torn logins there is %q (%v), want home, and which two are torn", got, err)
	}
}

// A login that is torn, that is a link, or that is another account's by its name alone serves no turn and is there still: an import
// counts it, or it writes over one or takes one too many. sr can remove it. What a link leads to is not ours, and stays.
func TestAKimiLoginThatServesNothingIsStillThere(t *testing.T) {
	dir, theirs := t.TempDir(), filepath.Join(t.TempDir(), "theirs.json")
	store := kimi.Store{ManagedDir: dir}.ForServing()
	file := func(name string) string {
		return filepath.Join(dir, base64.RawURLEncoding.EncodeToString([]byte(name))+".json")
	}
	if err := errors.Join(os.WriteFile(theirs, []byte("theirs"), 0o600), os.WriteFile(file("torn"), []byte("{"), 0o600), os.WriteFile(file("WORK"), []byte("{}"), 0o600),
		os.Symlink(theirs, file("linked")), os.Symlink(theirs+".gone", file("dead"))); err != nil {
		t.Fatal(err)
	}
	ids, err := store.AccountInventoryIDs(t.Context())
	if slices.Sort(ids); err != nil || strings.Join(ids, " ") != "kimi-subscription:dead kimi-subscription:linked kimi-subscription:torn kimi-subscription:work" {
		t.Errorf("an import finds %q there (%v), want the four", ids, err)
	}
	for _, name := range []string{"torn", "linked", "dead"} {
		_, removed, err := store.RemoveManagedAccount(name)
		if _, left := os.Lstat(file(name)); !removed || err != nil || !os.IsNotExist(left) {
			t.Errorf("%s: removed %t (%v), and its file: %v", name, removed, err, left)
		}
	}
	if text, err := os.ReadFile(theirs); string(text) != "theirs" {
		t.Errorf("the file that a link led to holds %q (%v)", text, err)
	}
}

// A name goes to terminals and into a file name: Work and work are one account on each machine, and
// nothing in one can write into a terminal or stand for another account's id.
func TestANameOfAKimiAccount(t *testing.T) {
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	store := kimi.ServingStore()
	for _, bad := range []string{"red\x1b[31m", "turned\u202eround", "zero\u200bwidth", "line\u2028end", " ", "kimi-subscription:work", "KIMI-subscription:work", strings.Repeat("x", 200)} {
		if _, err := store.SaveManagedCredential(bad, login("bad")); err == nil {
			t.Errorf("%q is a name", bad)
		}
	}
	for _, name := range []string{"Work", "work"} {
		if _, err := store.SaveManagedCredential(name, login(name)); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := tokens(t, store); got != "work" || err != nil {
		t.Errorf("after a second sign-in under the same name there is %q (%v), want the second", got, err)
	}
}

// Kimi says what is used up in two forms. The choice of an account goes by both limits and their ends.
func TestWhatAKimiPlanHasLeft(t *testing.T) {
	ends := time.Now().Add(2 * time.Hour).UTC()
	for detail, want := range map[string]float64{`"remaining":"75","limit":"100"`: 25, `"used":"80","limit":"200"`: 40, `"used":0,"limit":100`: 0} {
		detail = `{` + detail + `,"resetTime":"` + ends.Format(time.RFC3339Nano) + `"}`
		client := &http.Client{Transport: roundTrip(func(r *http.Request) string {
			if r.Header.Get("Authorization") != "Bearer at" {
				t.Errorf("asked with %q", r.Header.Get("Authorization"))
			}
			return `{"usage":` + detail + `,"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":` + detail + `}]}`
		})}
		_, windows, err := kimi.ServingStore().FetchUsage(t.Context(), client, account.Account{Token: "at"})
		if err != nil || len(windows) != 2 || windows[0].Name != "weekly" || windows[0].LimitWindowSeconds != 7*24*3600 || windows[1].Name != "5h" || windows[1].LimitWindowSeconds != 5*3600 {
			t.Fatalf("%s: %+v, %v", detail, windows, err)
		}
		for _, window := range windows {
			if window.UsedPercent != want || !window.ResetAt.Equal(ends) || window.ResetAfterSeconds <= 0 {
				t.Errorf("%s: %+v, want %v percent used until %s", detail, window, want, ends)
			}
		}
	}
	// A page that refuses says so by its status, by which the daemon knows a login that is no good, and nobody goes where it sends us.
	for _, status := range []int{401, 307} {
		asked := 0
		client := &http.Client{Transport: roundTrip(func(*http.Request) string { asked++; return fmt.Sprint(status) })}
		_, _, err := kimi.ServingStore().FetchUsage(t.Context(), client, account.Account{Token: "at"})
		var refused *accounts.UsageStatusError
		if !errors.As(err, &refused) || refused.StatusCode != status || asked != 1 {
			t.Errorf("a page that answers %d is asked %d times and says %v", status, asked, err)
		}
	}
}
