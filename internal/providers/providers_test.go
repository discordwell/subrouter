package providers

import (
	"cmp"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/account"
)

// A name or a door that two rows claim leads to the first one, and the other provider is never asked.
func TestNoTwoRowsClaimAName(t *testing.T) {
	taken := map[string]account.Provider{}
	for _, p := range Table {
		names := append([]string{string(p.Name)}, p.Also...)
		for _, d := range p.Doors {
			names = append(names, append([]string{d.Path}, d.Also...)...)
		}
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			if other := taken[name]; other != "" || reserved[name] {
				t.Errorf("%s claims %q, which is taken: %s", p.Name, name, other)
			}
			taken[name] = p.Name
		}
	}
}

// What a turn does goes by these words. The net shows for each provider where the turn lands
// (what-each-answer-does-to-a-turn-by-key), and here are the sentences that it does not play.
func TestWhatAnAnswerMeans(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		of    string
		says  Says
		body  string
		after string // its Retry-After
	}{
		{"kimi 429", Spent, `{"error":{"message":"You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends."}}`, ""},
		{"kimi 429", Spent, `{"message":"You've reached your weekly (7-day) usage limit. Your quota will reset when the current 7-day window ends."}`, ""},
		{"kimi 429", Spent, `{"error":{"message":"You've reached your monthly usage limit for this billing cycle."}}`, ""},
		{"kimi 429", Spent, `{"error":"Your credit balance is insufficient. To continue, purchase extra usage or upgrade your plan"}`, ""},
		{"kimi 429", Spent, `{"error":{"message":"Your organization's Extra Usage balance has run out."}}`, ""},
		{"kimi 429", Spent, `{"error":{"message":"You've reached the Extra Usage limit set for your account by your organization."}}`, ""},
		{"kimi 429", Burst, `{"error":{"message":"You've reached your concurrent request limit. Please wait for your ongoing requests to finish and try again."}}`, ""},
		{"kimi 429", Burst, `{"error":{"message":"We're receiving too many requests at the moment. Please wait a moment and try again."}}`, ""},
		{"kimi 429", Overloaded, `{"error":{"message":"The engine is currently overloaded, please try again later"}}`, ""},
		{"kimi 403", WrongModel, `{"error":{"message":"Your current subscription does not have access to k3. Upgrade to higher-tier Kimi Code plans."}}`, ""},
		{"kimi 403", WrongModel, `{"error":"Your current plan supports only k3 up to 256K context. 1M context is available on higher-tier Kimi Code plans."}`, ""},
		{"kimi 403", Yours, `{"error":{"message":"We're unable to verify your membership benefits at this time. Please ensure your membership is active."}}`, ""},
		{"kimi 401", LoginEnded, `{"error":{"message":"The API Key appears to be invalid or may have expired. Please verify your credentials and try again."}}`, ""},
		{"gemini 400", LoginEnded, `[{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}]`, ""},
		{"gemini 400", Yours, `[{"error":{"code":400,"message":"Request contains an invalid argument.","status":"INVALID_ARGUMENT"}}]`, ""},
		{"gemini 403", LoginEnded, `[{"error":{"code":403,"message":"Your API key was reported as leaked. Please use another API key.","status":"PERMISSION_DENIED"}}]`, ""},
		{"gemini 403", LoginEnded, `[{"error":{"code":403,"message":"The caller does not have permission","status":"PERMISSION_DENIED","details":[{"reason":"FREE_TIER_VERIFICATION_REQUIRED"}]}}]`, ""},
		{"gemini 429", Burst, `[{"error":{"code":429,"message":"You exceeded your current quota, please check your plan and billing details. Please retry in 45.06576809s.","status":"RESOURCE_EXHAUSTED"}}]`, ""},
		{"zai 429", Burst, `{"error":{"code":"1302","message":"Rate limit reached for requests"}}`, ""},
		{"zai 429", Overloaded, `{"error":{"code":"1305","message":"The service may be temporarily overloaded, please try again later"}}`, ""},
		{"zai 429", Spent, `{"error":{"code":"1310","message":"Weekly/Monthly Limit Exhausted. Your limit will reset at 2026-12-31 00:00:00"}}`, ""},
		{"zai 429", WrongModel, `{"error":{"code":"1311","message":"Your current subscription plan does not yet include access to glm-5.2"}}`, ""},
		{"zai 429", Spent, `{"error":{"code":"1314","message":"Your enterprise package has expired. Please contact your enterprise administrator."}}`, ""},
		{"zai 429", LoginEnded, `{"error":{"code":"1315","message":"This API Key is limited to enterprise coding package scenarios."}}`, ""},
		{"openrouter 403", LoginEnded, `{"error":{"code":"invalid_api_key"}}`, ""},
		{"openrouter 400", Yours, `{"error":{"code":"model_not_found"}}`, ""},
		{"openrouter 404", Yours, `{"error":{"message":"no model quota exceeded-7b"}}`, ""},
		{"openrouter 401", LoginEnded, `not JSON`, ""},
		{"qwen 429", Spent, `{"error":{"code":"insufficient_quota","message":"week allocated quota exceeded"}}`, "7200"},
		{"qwen 429", Spent, `{"error":{"code":"insufficient_quota","message":"week allocated quota exceeded"}}`, "Wed, 21 Oct 2099 07:28:00 GMT"}, // no account rests for years
		{"qwen 429", Burst, `{"error":{"message":"usage limit reached for this minute"}}`, "20"},
	} {
		name, status, _ := strings.Cut(c.of, " ")
		p, _, _ := Find(name)
		a := Answer{Status: map[string]int{"400": 400, "401": 401, "402": 402, "403": 403, "404": 404, "429": 429}[status], Header: http.Header{"Retry-After": {c.after}}, Body: []byte(c.body), Now: now}
		if got := p.What(a); got.Says != c.says || (c.after != "" || strings.Contains(c.body, "retry in")) != got.Until.After(now) || got.Until.After(now.Add(9*24*time.Hour)) {
			t.Errorf("%s %s: got %v until %v, want %v", c.of, c.body, got.Says, got.Until, c.says)
		}
	}
}

func TestWhatMayBeDeclared(t *testing.T) {
	ResetForTest()
	t.Cleanup(ResetForTest)
	for what, given := range map[string][]Declared{
		"a name of Claude's":            {{Name: "claude", Address: "https://x.test/v1"}},
		"an address of the daemon":      {{Name: "v1", Address: "https://x.test/v1"}},
		"a built-in name":               {{Name: "kimi", Address: "https://x.test/v1"}},
		"another built-in name":         {{Name: "fine", Also: []string{"glm"}, Address: "https://x.test/v1"}},
		"a reserved other name":         {{Name: "fine", Also: []string{"anthropic"}, Address: "https://x.test/v1"}},
		"no name":                       {{Address: "https://x.test/v1"}},
		"a name that is a path":         {{Name: "a/b", Address: "https://x.test/v1"}},
		"a name that is a hidden file":  {{Name: ".acme", Address: "https://x.test/v1"}},
		"a name with a colon":           {{Name: "fine", Also: []string{"apikey:team"}, Address: "https://x.test/v1"}},
		"a name with a new line":        {{Name: "fine", Also: []string{"a\nb"}, Address: "https://x.test/v1"}},
		"a name too long for a file":    {{Name: strings.Repeat("a", 64), Address: "https://x.test/v1"}},
		"one name twice":                {{Name: "dupe", Address: "https://a.test/v1"}, {Name: "dupe", Address: "https://b.test/v1"}},
		"no address":                    {{Name: "fine"}},
		"another scheme":                {{Name: "fine", Address: "ftp://x.test/v1"}},
		"no host":                       {{Name: "fine", Address: "https:///v1"}},
		"a password in the address":     {{Name: "fine", Address: "https://user:password@x.test/v1"}},
		"the key would go in the clear": {{Name: "fine", Address: "http://x.test/v1"}},
	} {
		if err := Declare(given); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
	first := []Declared{{Name: "gateway", Address: "http://127.0.0.1:8080/v1", Also: []string{"gw"}}}
	if err := Declare(first); err != nil {
		t.Fatal(err)
	}
	if err := Declare([]Declared{{Name: "claude", Address: "https://x.test/v1"}}); err == nil {
		t.Fatal("calibration: a name of Claude's was accepted")
	}
	if p, _, _ := Find("gw"); p.Name != "gateway" {
		t.Error("a declaration that was refused changed what was declared before")
	}
	Freeze()
	if err := Declare(first); err != nil {
		t.Errorf("the same once more, while the daemon serves: %v", err)
	}
	if err := Declare(nil); err == nil {
		t.Error("a provider was taken away while the daemon serves")
	}
}

// On 2026-12-29 a test that had set no address asked the vendor itself, since the door fell back to the
// table's. serve gives every door its address by a flag, and a door without one leads nowhere.
func TestADoorWithoutAnAddressLeadsNowhere(t *testing.T) {
	for _, p := range Table {
		for _, d := range p.Doors {
			if at := cmp.Or(d.Address(nil, false), d.Address(nil, true)); at != nil {
				t.Errorf("/%s leads to %s, and nobody set that", d.Path, at)
			}
		}
	}
}

// A provider's address may hold a query, and somebody may put a gateway before any provider.
func TestAnAddressThatSomebodySet(t *testing.T) {
	one, err := ParseDeclared("x|y=https://h.test/v1?a=b")
	if err != nil || one.Name != "x" || !slices.Equal(one.Also, []string{"y"}) || one.Address != "https://h.test/v1?a=b" {
		t.Errorf("read as %+v, %v", one, err)
	}
	if _, err := ParseDeclared("no-equals-sign"); err == nil {
		t.Error("a declaration without an address was accepted")
	}
	_, d, _ := Find("kimi")
	gateway, _ := url.Parse("https://gateway.test/kimi")
	if at := d.Address(Set{"kimi": gateway}, false); at != gateway || d.Behind("/kimi/v1/messages", at) != "/v1/messages" {
		t.Errorf("a gateway without a version gets %s behind %v", d.Behind("/kimi/v1/messages", at), at)
	}
}
