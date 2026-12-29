package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discordwell/subrouter/internal/accounts"
)

// "sr add" with no argument must not silently pick a provider. A Claude user
// who runs it and gets a ChatGPT login has been sent somewhere they did not ask
// to go, and on a pipe it must say what to run rather than block on a read.
func TestAddWithoutProviderRefusesNonInteractively(t *testing.T) {
	var out, errOut bytes.Buffer
	runner := srRunner{program: "sr", in: strings.NewReader(""), out: &out, errOut: &errOut}
	for _, args := range [][]string{nil, {"gemini"}} {
		if err := runner.addProvider(t.Context(), args); err == nil || !strings.Contains(err.Error(), "sr add codex") || !strings.Contains(err.Error(), "sr add claude") {
			t.Errorf("sr add %v says %v, and not what to type", args, err)
		}
	}
}

func TestRemoteAddClaudeDispatchesToClaudeEnrollment(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	called := false
	client := &http.Client{Transport: srRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host != "api.anthropic.com" {
			t.Fatalf("wrong provider: %s", request.URL.Host)
		}
		called = true
		return nil, errors.New("stop before storing test credential")
	})}
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: accounts.CodexStore{Dir: t.TempDir()}, in: strings.NewReader(""), out: &out, errOut: &out, client: client}
	err := runner.runRemoteAccountCommand(t.Context(), srServerConfig{Name: "selected", URL: "https://router.example.com"}, []string{"add", "claude", "work", "--token", testSetupToken})
	if err == nil || !called {
		t.Fatalf("Claude enrollment not reached: called=%v err=%v", called, err)
	}
}

// Reject injected/unsupported arguments before running OAuth or making a
// request to a server. This also covers aliases and malformed boolean flags.
func TestAddCodexRejectsArgumentsBeforeSideEffects(t *testing.T) {
	for _, remote := range []bool{false, true} {
		path := "local"
		if remote {
			path = "remote"
		}
		t.Run(path, func(t *testing.T) {
			for _, provider := range []string{"codex", "openai", "chatgpt"} {
				for _, args := range [][]string{{"--bogus"}, {"--device-auth=invalid"}, {"--device-auth", "unexpected"}, {"--device-auth", "--config", "malicious"}} {
					t.Run(provider+"/"+strings.Join(args, "_"), func(t *testing.T) {
						t.Setenv("HOME", t.TempDir())
						fake := &recordingSRCommandRunner{}
						requests := 0
						client := &http.Client{Transport: srRoundTripFunc(func(*http.Request) (*http.Response, error) {
							requests++
							return nil, errors.New("unexpected network request")
						})}
						var out bytes.Buffer
						runner := srRunner{program: "cx", cmd: fake, client: client, out: &out, errOut: &out}
						input := append([]string{provider}, args...)
						var err error
						if remote {
							err = runner.runRemoteAccountCommand(t.Context(), srServerConfig{Name: "test", URL: "https://router.example.com"}, append([]string{"add"}, input...))
						} else {
							err = runner.addProvider(t.Context(), input)
						}
						if err == nil || !remote && !strings.Contains(err.Error(), "cx codex add") { // the name that was typed
							t.Fatalf("invalid arguments: %v", err)
						}
						if len(fake.commands) != 0 || requests != 0 {
							t.Fatalf("invalid arguments caused side effects: commands=%d requests=%d", len(fake.commands), requests)
						}
					})
				}
			}
		})
	}
}

func TestAddCodexDeviceAuthPreservesActiveAuthAndCleansTemporaryHome(t *testing.T) {
	for _, args := range [][]string{{"codex", "--device-auth"}, {"ChatGPT", "--device-auth"}, {"codex"}, {"codex", "--device-auth", "incomplete"}} {
		complete := len(args) < 3 // else the login leaves no refresh token
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CODEX_HOME", t.TempDir())
			active := testCodexAuth("active@example.com", "acct_active")
			if err := accounts.WriteActiveCodexAuth(active); err != nil {
				t.Fatal(err)
			}
			activePath := accounts.DefaultCodexAuthPath()
			before, err := os.ReadFile(activePath)
			if err != nil {
				t.Fatal(err)
			}
			auth := testCodexAuth("device@example.com", "acct_device")
			if !complete {
				auth.Tokens.RefreshToken = ""
			}
			loginHome := ""
			fake := &recordingSRCommandRunner{loginAuth: auth, onLogin: func(env []string) {
				loginHome = filepath.Dir(authPathFromEnv(env))
				if loginHome == filepath.Dir(activePath) {
					t.Fatal("login reused active Codex home")
				}
				info, err := os.Stat(loginHome)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0o700 {
					t.Fatal("temporary login home is not private")
				}
			}}
			var out bytes.Buffer
			runner := srRunner{program: "sr", store: accounts.DefaultCodexStore(), cmd: fake, in: strings.NewReader(""), out: &out, errOut: &out}
			err = runner.addProvider(t.Context(), args[:min(2, len(args))])
			if (err == nil) != complete {
				t.Fatalf("unexpected login result: complete=%t err=%v", complete, err)
			}
			if device := fake.hasCommand("codex", "login", "--device-auth"); device != (len(args) > 1) {
				t.Errorf("sr add %v ran %#v", args, fake.commands)
			}
			for _, token := range []string{auth.Tokens.AccessToken, auth.Tokens.IDToken} {
				if strings.Contains(out.String(), token) {
					t.Error("login output exposed an OAuth token")
				}
			}
			after, err := os.ReadFile(activePath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Error("active auth changed during isolated login")
			}
			if loginHome == "" {
				t.Fatal("isolated login did not run")
			}
			if _, err := os.Stat(loginHome); !os.IsNotExist(err) {
				t.Error("temporary login home was not removed")
			}
			stored, found, err := runner.store.FindStored("device@example.com")
			if err != nil {
				t.Fatal(err)
			}
			if found != complete {
				t.Fatalf("stored account presence = %t, want %t", found, complete)
			}
			if found && stored.OAuthCredentialOrigin != accounts.CodexOAuthOriginIsolatedServerLogin {
				t.Error("missing isolated login provenance")
			}
		})
	}
}
