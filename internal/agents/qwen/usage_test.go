package qwen

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (status int, body string)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := f(r)
	return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://elsewhere.example"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// console asks for the limits and the plan of an account whose console answers each question with this.
func console(t *testing.T, status int, body string) (limits UsageDetails, limitsErr error, plan SubscriptionDetails, planErr error) {
	t.Helper()
	root := t.TempDir()
	if err := SaveConsoleCredentialIn(root, "a", ConsoleCredential{AccessToken: "secret"}); err != nil {
		t.Fatal(err)
	}
	asked := 0
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (int, string) {
		if asked++; r.Header.Get("Authorization") != "Bearer secret" || r.URL.Host != "bailian-singapore-cs.alibabacloud.com" {
			t.Errorf("%s is asked with %q", r.URL.Host, r.Header.Get("Authorization"))
		}
		return status, body
	})}
	limits, limitsErr = FetchUsageIn(t.Context(), client, root, "a")
	plan, planErr = FetchSubscriptionIn(t.Context(), client, root, "a")
	if asked != 2 {
		t.Errorf("%d %s: asked %d times, want once for each", status, body, asked)
	}
	return limits, limitsErr, plan, planErr
}

// Alibaba's console wraps what it says as deep as it likes. A limit that it leaves out is unknown, and
// neither used up nor free, and a plan is one only beside its dates or its number: other pages of the
// account have a "planName" too.
func TestWhatAQwenPlanHasLeft(t *testing.T) {
	ends := time.Now().Add(2 * time.Hour).Truncate(time.Millisecond)
	limits, err, _, _ := console(t, 200, fmt.Sprintf(`{"data":{"DataV2":{"data":{"data":[{"per1WeekPercentage":0.25,"per1WeekResetTime":%d}]}}}}`, ends.UnixMilli()))
	if err != nil || limits.FiveHour != nil || limits.Weekly == nil || limits.Weekly.UsedPercent != 25 || !limits.Weekly.ResetAt.Equal(ends) || limits.Weekly.ResetAfterSeconds <= 0 {
		t.Errorf("the limits are %+v (%v), want a quarter of the week and nothing of the five hours", limits, err)
	}
	limits, err, _, _ = console(t, 200, `{"data":{"per5HourPercentage":1.5,"per1WeekPercentage":0}}`)
	if err != nil || limits.FiveHour == nil || limits.FiveHour.UsedPercent != 100 || limits.FiveHour.LimitWindowSeconds != 5*3600 || limits.Weekly == nil || limits.Weekly.UsedPercent != 0 {
		t.Errorf("the limits are %+v (%v), want five hours used up and a week that is whole", limits, err)
	}
	for body, want := range map[string]string{
		`{"data":{"DataV2":{"data":{"data":[{"specCode":"pro","status":"VALID"}]}}}}`: "Pro",
		`{"spec_code":"standard"}`:               "Standard",
		`{"planName":"lite","instanceCode":"i"}`: "Lite",
		`{"plan_name":"max","endTime":2000}`:     "Max",
		`{"a":{"planName":"max","status":"VALID"},"b":{"planName":"Enterprise","endTime":1},"z":{"specCode":"lite"}}`: "Lite",
		`{"a":{"planName":"Pro","status":"VALID"},"z":{"planName":"Max","instance_code":"i"}}`:                        "Max",
		`{"planName":"pro","status":"VALID"}`:          "",
		`{"planName":"Enterprise","instanceCode":"i"}`: "",
	} {
		if _, _, plan, err := console(t, 200, body); plan.Plan != want || (err == nil) != (want != "") {
			t.Errorf("%s is the plan %q (%v), want %q", body, plan.Plan, err, want)
		}
	}
}

// Only a login that has ended has a person sign in again, and he reads the command once, though two pages
// say it, with a name that his shell takes as it is. Alibaba says it with any status. A page that answers
// with another address is not followed there.
func TestOnlyAnEndedConsoleLoginAsksForAPerson(t *testing.T) {
	const ended = "BailianGateway.Login.NotLogined"
	for _, c := range []struct {
		status int
		body   string
		want   bool
	}{
		{401, "login required", true},
		{200, `{"code":"` + ended + `"}`, true},
		{200, `{"data":{"success":false,"errorCode":"` + ended + `"}}`, true},
		{403, `{"error":{"errorCode":"` + ended + `"}}`, true},
		{403, `{"code":"BailianGateway.Workspace.NotAuthorised"}`, false},
		{403, `{"code":"Other","message":"` + ended + `"}`, false},
		{403, ended, false},
		{200, `{"code":"Wrapper.` + ended + `"}`, false},
		{200, `{"data":{"message":"` + ended + `"}}`, false},
		{307, "", false},
		{502, "", false},
	} {
		_, limits, _, plan := console(t, c.status, c.body)
		said := StatusError("qwen-token:team's $(x)", limits, plan)
		if limits == nil || plan == nil || errors.Is(said, ErrConsoleLoginRequired) != c.want {
			t.Errorf("%d %s: he reads %v", c.status, c.body, said)
		}
		if command := `sr qwen login 'qwen-token:team'"'"'s $(x)'`; strings.Count(said.Error(), command) != map[bool]int{true: 1}[c.want] {
			t.Errorf("%d %s: he reads %v, want the command %t", c.status, c.body, said, c.want)
		}
	}
}

// Alibaba's own program needs the key of the plan while somebody signs in in his browser. Its folder does not keep it, and when it
// ends well without a login, since nobody went through with it, that is no sign-in. One that somebody did finish goes into the pool and
// to a box with the region and the site that the program chose, or another console is asked, which does not know it.
func TestASignInLeavesTheLoginAndNotTheKey(t *testing.T) {
	const chosen = `"access_token":"secret","console_region":"eu","console_site":"domestic","console_switch_agent":7`
	for _, finished := range []bool{true, false} {
		root := t.TempDir()
		file := ConsoleConfigPathIn(root, "a")
		if err := PrepareConsoleLoginIn(root, "a", "plan-key", "https://plan.example/v1"); err != nil {
			t.Fatal(err)
		}
		text, _ := os.ReadFile(file)
		if !strings.Contains(string(text), `"plan-key"`) || !strings.Contains(string(text), "plan.example") {
			t.Errorf("the program finds %s", text)
		}
		if finished {
			if err := os.WriteFile(file, []byte(strings.Replace(string(text), "{", "{"+chosen+",", 1)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		err := FinishConsoleLoginIn(root, "a")
		login, missing := ExportConsoleCredentialIn(root, "a")
		if text, _ := os.ReadFile(file); (err == nil) != finished || (missing == nil) != finished || strings.Contains(string(text), "plan") {
			t.Errorf("he finished it: %v; it says %v and %v, and the folder keeps %s", finished, err, missing, text)
		}
		if finished {
			pool := t.TempDir()
			err := SaveConsoleCredentialIn(pool, "a", login)
			there, _ := ExportConsoleCredentialIn(pool, "a")
			if text, _ := json.Marshal(there); err != nil || string(text) != "{"+chosen+"}" {
				t.Errorf("the pool gets %s (%v), want {%s}", text, err, chosen)
			}
		}
	}
}
