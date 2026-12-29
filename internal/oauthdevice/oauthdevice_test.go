package oauthdevice_test

import (
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discordwell/subrouter/account"
	"github.com/discordwell/subrouter/internal/agents/grok"
	"github.com/discordwell/subrouter/internal/agents/kimi"
	"github.com/discordwell/subrouter/internal/oauthdevice"
)

// provider answers in the place of auth.kimi.com and auth.x.ai: a status and a body, or no answer.
type provider func(r *http.Request, form url.Values) (status int, header http.Header, body string, err error)

func (p provider) RoundTrip(r *http.Request) (*http.Response, error) {
	if trace := httptrace.ContextClientTrace(r.Context()); trace != nil && trace.WroteHeaders != nil {
		trace.WroteHeaders()
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	form := url.Values{}
	if r.Header.Get("Content-Type") == "application/x-www-form-urlencoded" { // or a server reads none
		form, _ = url.ParseQuery(string(body))
	}
	status, header, said, err := p(r, form)
	if err == nil {
		err = r.Context().Err()
	}
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Status: fmt.Sprint(status, " ", http.StatusText(status)), Header: header, Body: io.NopCloser(strings.NewReader(said)), Request: r}, nil
}

// While somebody types the code in his browser, sr asks as often as the provider wants it (RFC 8628) and
// goes on over whatever passes. What does not pass, he reads at once and not after a quarter of an hour.
func TestASignInWaitsAsTheProviderSays(t *testing.T) {
	const pending, slower, in = `400 {"error":"authorization_pending"}`, `{"error":"slow_down"}`, `200 {"access_token":"at"}`
	reset, dead := &net.OpError{Op: "read", Err: syscall.ECONNRESET}, errors.New("proxy settings rejected")
	for _, c := range []struct {
		name    string
		answers []any // a status, with /seconds to wait or /@ and the same as a date, and a body, or an error; the last one stays
		waits   []int // in seconds before each question
		want    any   // the token, the error, or a word of it
	}{
		{"he takes his time", []any{pending, pending, in}, []int{5, 5, 5}, "at"},
		{"slower, and it stays slower", []any{"400 " + slower, pending, in}, []int{5, 10, 10}, "at"},
		{"slower, by the clock", []any{"429/30 " + slower, in}, []int{5, 30}, "at"},
		{"slower, and the clock says less", []any{"429/3 " + slower, in}, []int{5, 10}, "at"},
		{"too many requests", []any{"429/30 busy", in}, []int{5, 30}, "at"},
		{"too many requests, until a date", []any{"429/@30 busy", in}, []int{5, 30}, "at"},
		{"what passes", []any{"503 busy", "200 <html>", reset, context.DeadlineExceeded, in}, []int{5, 5, 5, 5, 5}, "at"},
		{"he never comes", []any{"429/300 busy"}, []int{5}, oauthdevice.ErrAuthorizationExpired},
		{"he says no", []any{pending, `400 {"error":"access_denied"}`}, []int{5, 5}, oauthdevice.ErrAuthorizationDeclined},
		{"the code has ended there", []any{`400 {"error":"expired_token"}`}, []int{5}, oauthdevice.ErrAuthorizationExpired},
		{"a request that is wrong", []any{`400 {"error":"invalid_client"}`}, []int{5}, "invalid_client"},
		{"another page answers for good", []any{"200 <html>"}, []int{5, 5, 5}, "undecodable"},
		{"a certificate that nobody knows", []any{x509.UnknownAuthorityError{}}, []int{5}, "certificate"},
		{"no such host", []any{&net.DNSError{Err: "no such host", IsNotFound: true}}, []int{5}, "no such host"},
		{"a setting of his", []any{dead}, []int{5}, dead},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began, last := time.Now(), time.Now()
				var waits []int
				client := &http.Client{Transport: provider(func(*http.Request, url.Values) (int, http.Header, string, error) {
					waits, last = append(waits, int(time.Since(last).Seconds())), time.Now()
					answer := c.answers[min(len(waits), len(c.answers))-1]
					if err, failed := answer.(error); failed {
						return 0, nil, "", err
					}
					how, body, _ := strings.Cut(answer.(string), " ")
					status, wait, _ := strings.Cut(how, "/")
					code, _ := strconv.Atoi(status)
					if after, date := strings.CutPrefix(wait, "@"); date {
						seconds, _ := time.ParseDuration(after + "s")
						wait = time.Now().Add(seconds).UTC().Format(http.TimeFormat)
					}
					return code, http.Header{"Retry-After": {wait}}, body, nil
				})}
				token, err := oauthdevice.Poll(t.Context(), client, oauthdevice.Config{TokenURL: "https://provider.example/token"},
					oauthdevice.Code{DeviceCode: "dc", Interval: 5 * time.Second, ExpiresAt: began.Add(2 * time.Minute)}, nil, nil)
				if !slices.Equal(waits, c.waits) {
					t.Errorf("asked after %v seconds each, want %v", waits, c.waits)
				}
				switch want := c.want.(type) {
				case error:
					if !errors.Is(err, want) {
						t.Errorf("he reads %v, want %v", err, want)
					}
				case string:
					if want == "at" && (err != nil || token.AccessToken != want) || want != "at" && (err == nil || !strings.Contains(err.Error(), want)) {
						t.Errorf("he has %q and reads %v, want %q", token.AccessToken, err, want)
					}
				}
				if since := time.Since(began); since > 2*time.Minute {
					t.Errorf("it ended after %s, and the code after two minutes", since)
				}
			})
		})
	}
}

// What a provider leaves out has the RFC's value, and without a place to go or a code there is no sign-in.
func TestACodeIsShownWhole(t *testing.T) {
	now := time.Now()
	for said, want := range map[string]oauthdevice.Code{
		`{"device_code":"d","user_code":"u","verification_uri":"v","verification_uri_complete":"c","interval":7,"expires_in":600}`: {DeviceCode: "d", UserCode: "u", VerificationURI: "v", VerificationURIComplete: "c", Interval: 7 * time.Second, ExpiresAt: now.Add(10 * time.Minute)},
		`{"device_code":"d","user_code":"u","verification_url":"v"}`:                                                               {DeviceCode: "d", UserCode: "u", VerificationURI: "v", Interval: 5 * time.Second, ExpiresAt: now.Add(15 * time.Minute)},
		`{"user_code":"u","verification_uri":"v"}`:                                                                                 {},
		`{"device_code":"d","verification_uri":"v"}`:                                                                               {},
		`{"device_code":"d","user_code":"u"}`:                                                                                      {},
	} {
		client := &http.Client{Transport: provider(func(*http.Request, url.Values) (int, http.Header, string, error) { return 200, nil, said, nil })}
		got, err := oauthdevice.RequestCode(t.Context(), client, oauthdevice.Config{DeviceAuthURL: "https://provider.example/device"}, now)
		if got != want || (err == nil) != (want != oauthdevice.Code{}) {
			t.Errorf("%s gives %+v, %v", said, got, err)
		}
	}
}

// subscription is a provider whose login sr gets by a code and keeps in a file of its own.
type subscription struct {
	name  string
	store interface {
		ListAccounts(context.Context) ([]account.Account, error)
		RefreshAccount(context.Context, *http.Client, account.Account) (account.Account, error)
	}
	signIn func(ctx context.Context, client *http.Client, out io.Writer) error
	remove func() (bool, error)
	scope  string // without which a login opens nothing
}

// The life of a login at Kimi and at Grok, from the sign-in to the removal, as the story
// kimi-and-grok-stay-signed-in has it, and here what a provider rarely does.
func TestALoginLivesThroughEachRenewal(t *testing.T) {
	const life = 15 * time.Minute
	held := false // the lock that a removal takes too, or a renewal under way would bring a removed login back
	lock := func(_ context.Context, change func() error) error {
		held = true
		defer func() { held = false }()
		return change()
	}
	ours, xai := kimi.ServingStore(), grok.DefaultStore()
	ours.RefreshTransaction, xai.RefreshTransaction = lock, lock
	for _, s := range []subscription{
		{"kimi", ours, func(ctx context.Context, client *http.Client, out io.Writer) error {
			_, err := ours.SignInManaged(ctx, client, "work", out)
			return err
		}, func() (bool, error) { _, ok, err := ours.RemoveManagedAccount("work"); return ok, err }, ""},
		{"grok", xai, func(ctx context.Context, client *http.Client, out io.Writer) error {
			login, err := xai.Authorize(ctx, client, out)
			if err == nil {
				_, err = xai.SaveCredential(login)
			}
			return err
		}, func() (bool, error) { _, ok, err := xai.RemoveCredential(); return ok, err }, "grok-cli:access"},
	} {
		t.Run(s.name, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("SUBROUTER_STATE_DIR", state)
			synctest.Test(t, func(t *testing.T) {
				var token, sent string // what the provider gives next, and the refresh token that it was sent last
				var renewals, addresses int
				var devices []string
				answering := func(context.Context) {}
				client := &http.Client{Timeout: 30 * time.Second, Transport: provider(func(r *http.Request, form url.Values) (int, http.Header, string, error) {
					if r.Method == http.MethodGet {
						addresses++
						return 200, nil, `{"device_authorization_endpoint":"https://auth.x.ai/device","token_endpoint":"https://auth.x.ai/token"}`, nil
					}
					devices = append(devices, r.Header.Get("X-Msh-Device-Id"))
					switch form.Get("grant_type") {
					case "":
						if form.Get("client_id") == "" || !strings.Contains(form.Get("scope"), s.scope) {
							t.Errorf("a sign-in asks for %v", form)
						}
						return 200, nil, `{"device_code":"d","user_code":"ABCD-1234","verification_uri":"https://go.example","interval":5,"expires_in":600}`, nil
					case "refresh_token":
						if renewals++; !held {
							t.Error("a login is renewed without the lock")
						}
						sent = form.Get("refresh_token")
						answering(r.Context())
					}
					return 200, nil, token, nil
				})}
				lists := func() string {
					all, err := s.store.ListAccounts(t.Context())
					if err != nil {
						return err.Error()
					}
					var tokens []string
					for _, one := range all {
						tokens = append(tokens, cmp.Or(one.Token, "an account without a login"))
					}
					return strings.Join(tokens, " ")
				}

				// A login that nobody could renew is none, and neither is one of which nobody knows how long it serves.
				for _, token = range []string{`{"access_token":"a0","expires_in":900}`, `{"access_token":"a0","refresh_token":"r0"}`} {
					if err := s.signIn(t.Context(), client, io.Discard); err == nil || lists() != "" {
						t.Errorf("a sign-in that is answered with %s: %v, and there is %q", token, err, lists())
					}
				}
				token = `{"access_token":"a1","refresh_token":"r1","expires_in":900}`
				var shown strings.Builder
				if err := s.signIn(t.Context(), client, &shown); err != nil || lists() != "a1" {
					t.Fatalf("a sign-in: %v, and there is %q", err, lists())
				}
				if said := shown.String(); !strings.Contains(said, "https://go.example") || !strings.Contains(said, "ABCD-1234") {
					t.Errorf("he reads %q, and not where to go and with which code", said)
				}
				// kept is the login's file, which nobody else may read.
				kept := func() (file string) {
					t.Helper()
					_ = filepath.WalkDir(state, func(path string, d os.DirEntry, _ error) error {
						if filepath.Ext(path) == ".json" {
							file = path
						}
						return nil
					})
					if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
						t.Errorf("others can read the login: %v (%v)", info.Mode(), err)
					}
					return file
				}
				kept()
				all, _ := s.store.ListAccounts(t.Context())
				// serves has a turn ask for the login: it is renewed only when it is near its end.
				serves := func(when, want string, renewed int) {
					t.Helper()
					before := renewals
					got, err := s.store.RefreshAccount(t.Context(), client, all[0])
					if err != nil || got.Token != want || lists() != want || renewals-before != renewed {
						t.Errorf("%s: a turn has %q (%v), the file has %q, renewed %d times, want %q and %d", when, got.Token, err, lists(), renewals-before, want, renewed)
					}
				}
				serves("fresh", "a1", 0)

				// The box that a login was sent to has a device of its own, and Kimi knows the login by the first.
				_ = os.WriteFile(filepath.Join(state, "kimi", "device-id"), []byte("another"), 0o600)
				time.Sleep(life - 4*time.Minute)
				token = `{"access_token":"a2"}` // no word of what has not changed, nor of when it ends
				answering = func(context.Context) { time.Sleep(40 * time.Second) }
				serves("a slow and short answer", "a2", 1)
				serves("right after it", "a2", 0)
				time.Sleep(2 * time.Hour)
				token = `{"access_token":"a3","refresh_token":"r3","expires_in":900}`
				serves("two hours later", "a3", 1)
				if sent != "r1" {
					t.Errorf("it was renewed with %q, want r1: no other has come since", sent)
				}
				time.Sleep(life)
				token = `{"access_token":"a4","refresh_token":"r4","expires_in":900}`
				leaving, leave := context.WithCancel(t.Context())
				answering = func(context.Context) { leave(); time.Sleep(time.Second) }
				if _, _ = s.store.RefreshAccount(leaving, client, all[0]); lists() != "a4" || sent != "r3" {
					t.Errorf("whoever asked has left: the file has %q, renewed with %q, want a4 and r3", lists(), sent)
				}
				if told := slices.Compact(devices); s.name == "kimi" && (len(told) != 1 || told[0] == "") {
					t.Errorf("Kimi was told of the devices %q, want one", told)
				}

				file := kept()
				// The proxy goes by these words, and a torn login has to be said and not be nobody's.
				for _, torn := range []string{`{"access_token":"secret-a","refresh_token":"secret-r"}bplist00`, `{"access_token":"secret-a","expires_at":"secret-date"}`, `{}`} {
					_ = os.WriteFile(file, []byte(torn), 0o600)
					if said := lists(); !strings.Contains(said, "unreadable credential") || strings.Contains(said, "secret") {
						t.Errorf("the file has %s: %s", torn, said)
					}
				}
				for _, there := range []bool{true, false} {
					if ok, err := s.remove(); ok != there || err != nil || lists() != "" {
						t.Errorf("removed: %t (%v), and there is %q", ok, err, lists())
					}
				}
				if addresses > 1 {
					t.Errorf("xAI was asked %d times for its addresses, want once", addresses)
				}
			})
		})
	}
}

// An update finds each login as the build before wrote it, or everybody has to sign in again. Ten turns find it over at once and one
// renews it: a refresh token that comes for the second time ends the login. It keeps the name by which a person knows it, though the
// answer does not say that.
func TestALoginOfTheBuildBeforeIsRenewedOnce(t *testing.T) {
	state := t.TempDir()
	t.Setenv("SUBROUTER_STATE_DIR", state)
	type store interface {
		ListAccounts(context.Context) ([]account.Account, error)
		RefreshAccount(context.Context, *http.Client, account.Account) (account.Account, error)
	}
	for file, c := range map[string]struct {
		store        store
		wrote, known string
	}{
		"kimi/d29yaw.json": {kimi.ServingStore(), `{"access_token":"a1","refresh_token":"r1","expires_at":1,"account_label":"Work","oauth_device_id":"its-device"}`, "kimi-subscription:work Work "},
		"grok/oauth.json":  {grok.DefaultStore(), `{"access_token":"a1","refresh_token":"r1","expires_at":1,"email":"me@example.com"}`, "grok-subscription Grok (me@example.com) me@example.com"},
	} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(state, file)), 0o700), os.WriteFile(filepath.Join(state, file), []byte(c.wrote), 0o600)); err != nil {
			t.Fatal(err)
		}
		finds := func(token string) account.Account {
			t.Helper()
			all, err := c.store.ListAccounts(t.Context())
			if err != nil || len(all) != 1 || all[0].Token != token || all[0].ID+" "+all[0].Label+" "+all[0].Email != c.known {
				t.Fatalf("%s: the daemon finds %+v (%v), want %s with %s", file, all, err, c.known, token)
			}
			return all[0]
		}
		login := finds("a1")
		var renewals atomic.Int32
		client := &http.Client{Transport: provider(func(r *http.Request, form url.Values) (int, http.Header, string, error) {
			if r.Method == http.MethodGet {
				return 200, nil, `{"device_authorization_endpoint":"https://auth.x.ai/device","token_endpoint":"https://auth.x.ai/token"}`, nil
			}
			renewals.Add(1)
			if device := r.Header.Get("X-Msh-Device-Id"); form.Get("refresh_token") != "r1" || strings.HasPrefix(file, "kimi") && device != "its-device" {
				t.Errorf("%s: renewed with %q for the device %q", file, form.Get("refresh_token"), device)
			}
			time.Sleep(50 * time.Millisecond) // the other turns are here by then
			return 200, nil, `{"access_token":"a2","refresh_token":"r2","expires_in":900}`, nil
		})}
		var turns sync.WaitGroup
		for range 10 {
			turns.Go(func() {
				if got, err := c.store.RefreshAccount(t.Context(), client, login); err != nil || got.Token != "a2" {
					t.Errorf("%s: a turn has %q (%v), want a2", file, got.Token, err)
				}
			})
		}
		turns.Wait()
		if n := renewals.Load(); n != 1 {
			t.Errorf("%s: ten turns renewed it %d times, want once", file, n)
		}
		finds("a2")
	}
}

// A refresh token goes to the address that it was meant for, and to none that this one names.
func TestARenewalFollowsNoRedirect(t *testing.T) {
	var asked []string
	client := &http.Client{Transport: provider(func(r *http.Request, form url.Values) (int, http.Header, string, error) {
		asked = append(asked, r.URL.Host+" "+form.Get("refresh_token"))
		return http.StatusTemporaryRedirect, http.Header{"Location": {"https://elsewhere.example/token"}}, "", nil
	})}
	_, err := oauthdevice.Refresh(t.Context(), client, oauthdevice.Config{TokenURL: "https://provider.example/token"}, "secret", time.Now())
	if err == nil || !slices.Equal(asked, []string{"provider.example secret"}) {
		t.Errorf("asked %q, %v", asked, err)
	}
}
