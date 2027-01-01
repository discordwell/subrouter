// Package askcheck holds the places where the program makes a request against a list that says why. How often each asks, and in
// whose name, says the tape of what-the-daemon-asks-by-itself in internal/edge, but for what the lab does not play.
package askcheck

import (
	"fmt"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"testing"
)

const request = `http\.(NewRequest(WithContext)?|Get|Head|Post|PostForm)\(|[cC]lient\.(Get|Head|Post|PostForm)\(|tls\.Dialer\{`

// asked is how many places a file has and what for, or a folder without its files that stand here themselves.
var asked = map[string]string{
	"internal/accounts/codex_auth.go":       "1 renews a login of Codex",
	"internal/accounts/codex_reset.go":      "2 list the credits of a Codex account and use one",
	"internal/accounts/codex_usage.go":      "1 reads the usage page of a Codex account",
	"internal/accounts/openai_admin.go":     "1 reads what an organization's keys cost, by hand and with its administrator's key",
	"internal/agents/claude/reset.go":       "1 reads the saved resets of a Claude account and whose it is, and uses one",
	"internal/agents/claude/setup_token.go": "1 asks Claude for one token where no page tells the limits, or whether a login works",
	"internal/agents/claude/store.go":       "2 renew a login of Claude and read its usage page",
	"internal/agents/grok/store.go":         "1 finds where Grok signs somebody in",
	"internal/agents/kimi/usage.go":         "1 reads the usage page of a Kimi account",
	"internal/agents/qwen/usage.go":         "1 reads the usage of a Qwen plan on its console",
	"internal/oauthdevice":                  "1 signs somebody in to Kimi or Grok, and renews that login",
	"internal/proxy":                        "4 send a client's turn on: to Azure, to Bedrock, by the paid key, and one of Fable again as Opus",
	"internal/proxy/front.go":               "1 opens a connection to a provider and asks nothing, to know whether this machine is online",
	"internal/proxy/provider_health.go":     "1 asks a provider whether a key works, while somebody looks",
	"internal/proxy/self_start_week.go":     "1 starts the week of a Codex account with one word",
	"cmd/subrouter/standby_policy.go":       "1 asks Anthropic through the daemon what a starting Claude Code asks, to have the answer while the daemon is away",
	"cmd/subrouter":                         "24 ask the daemon, its supervisor, its boxes, this program's releases and whose certificate the address of sr host attach --url has, and no provider. That of sr try-key is a turn on a key, which the daemon sends on, and only a person types it",
}

func TestEachRequestStandsOnTheList(t *testing.T) {
	grep := exec.Command("git", "grep", "--untracked", "-cE", request, "--", "*.go", ":!*_test.go", ":!ops", ":!cmd/mockupstream",
		":!internal/relay", ":!internal/standby", ":!internal/broker", ":!internal/stackauth", ":!internal/transcript") // boxes, a team's vault and sign-in, clouds
	grep.Dir = "../.."
	said, err := grep.Output()
	found := map[string]int{}
	for place := range asked {
		found[place] = 0
	}
	for line := range strings.Lines(string(said)) {
		place, count, _ := strings.Cut(strings.TrimSpace(line), ":")
		if asked[place] == "" {
			place = path.Dir(place)
		}
		n, _ := strconv.Atoi(count)
		found[place] += n
	}
	for place, n := range found {
		if !strings.HasPrefix(asked[place], fmt.Sprint(n, " ")) {
			t.Errorf("%s makes %d requests (%v), and the list says %q. Say there whom a new one asks and why, and if that is a provider, ask the owner first", place, n, err, asked[place])
		}
	}
}
