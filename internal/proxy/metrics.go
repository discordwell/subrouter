package proxy

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/internal/buildversion"
)

// MetricsPath is what this worker has counted since it started and what its accounts have left, as Prometheus reads it. A new worker
// counts from 0, which rate() and increase() know. The names of what upstream's program counted too are the ones that it had.
const MetricsPath = "/_subrouter/metrics"

// accountCount is one of the counts by account.
type accountCount struct {
	of                accountCounter
	provider, account string
	reason            string // of a failover or an eviction
}

type accountCounter string

const (
	countPlaced    accountCounter = "placements"
	countServed    accountCounter = "routed_requests"
	countEvicted   accountCounter = "sticky_evictions"
	countFailed    accountCounter = "failovers"
	countLacksRoom accountCounter = "capacity_marks"
)

func (t *TrafficStats) count(of accountCounter, provider accounts.Provider, account string, reason accountMoveReason) {
	if t == nil || account == "" {
		return
	}
	t.accountsMu.Lock()
	defer t.accountsMu.Unlock()
	if t.accounts == nil {
		t.accounts = map[accountCount]uint64{}
	}
	t.accounts[accountCount{of, string(schedulerAccountProvider(provider)), account, string(reason)}]++
}

func (s Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var page strings.Builder
	about := func(name, kind, help string) {
		fmt.Fprintf(&page, "# HELP subrouter_%s %s\n# TYPE subrouter_%[1]s %[3]s\n", name, help, kind)
	}
	value := func(name string, value any, labels ...string) {
		var said []string
		for i := 0; i+1 < len(labels); i += 2 {
			said = append(said, fmt.Sprintf("%s=\"%s\"", labels[i], strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(labels[i+1])))
		}
		if page.WriteString("subrouter_" + name); len(said) > 0 {
			page.WriteString("{" + strings.Join(said, ",") + "}")
		}
		fmt.Fprintf(&page, " %v\n", value)
	}

	seen := s.Traffic.Snapshot(s.StreamDrops, time.Now())
	about("build_info", "gauge", "The build that serves.")
	value("build_info", 1, "version", buildversion.Version())
	about("requests_total", "counter", "Requests of clients.")
	value("requests_total", seen.Requests)
	about("responses_total", "counter", "Their answers by class. sent_on: another box answers.")
	for _, class := range []struct {
		name string
		n    uint64
	}{{"2xx", seen.Responses.Class2xx}, {"4xx", seen.Responses.Class4xx}, {"5xx", seen.Responses.Class5xx}, {"other", seen.Responses.Other}, {"sent_on", seen.Responses.SentOn}} {
		value("responses_total", class.n, "class", class.name)
	}
	about("server_errors_total", "counter", "Answers of 5xx, by who made them.")
	value("server_errors_total", seen.Proxy5xx, "by", "subrouter")
	value("server_errors_total", seen.Upstream5xx, "by", "provider")
	about("client_aborts_total", "counter", "Requests whose client left before there was an answer.")
	value("client_aborts_total", seen.ClientAborts)

	counts := map[accountCount]uint64{}
	if s.Traffic != nil {
		s.Traffic.accountsMu.Lock()
		maps.Copy(counts, s.Traffic.accounts)
		s.Traffic.accountsMu.Unlock()
	}
	pools := []AccountPoolSnapshot{s.accountPoolSnapshot(r.Context(), accounts.ProviderClaude, ""), s.accountPoolSnapshot(r.Context(), accounts.ProviderCodex, "")}
	for _, pool := range pools {
		for _, account := range pool.Accounts { // one that nothing has happened to stands at 0, or its first turn would be no increase
			for _, of := range []accountCounter{countPlaced, countServed, countLacksRoom} {
				counts[accountCount{of: of, provider: string(pool.Provider), account: account.Account}] += 0
			}
		}
	}
	ordered := slices.SortedFunc(maps.Keys(counts), func(a, b accountCount) int {
		return strings.Compare(a.provider+"\x00"+a.account+"\x00"+a.reason, b.provider+"\x00"+b.account+"\x00"+b.reason)
	})
	for _, counter := range []struct {
		of   accountCounter
		help string
	}{
		{countPlaced, "New chats placed on the account."}, {countServed, "Turns that the account answered."},
		{countEvicted, "Chats that moved off the account when they were placed anew, by reason."}, {countFailed, "Turns that went on at another account, by why this one did not serve them."},
		{countLacksRoom, "Times that a model had no room at the account."},
	} {
		name := string(counter.of) + "_total"
		about(name, "counter", counter.help)
		for _, one := range ordered {
			labels := []string{"provider", one.provider, "account", one.account}
			if one.reason != "" {
				labels = append(labels, "reason", one.reason)
			}
			if one.of == counter.of {
				value(name, counts[one], labels...)
			}
		}
	}

	for _, gauge := range []struct {
		name, help string
		read       bool // it comes from a reading of the plan, which a key has not
		of         func(AccountState) any
	}{
		{"sticky_assignments", "Chats whose account it is, at work or not.", false, func(a AccountState) any { return a.Sessions }},
		{"active_sessions", "Chats with a turn under way.", false, func(a AccountState) any { return a.ActiveSessions }},
		{"week_left", "The share of its week that is left, by the last reading.", true, func(a AccountState) any { return a.WeeklyHeadroom }},
		{"short_window_left", "The share of its five hours that is left.", true, func(a AccountState) any { return a.ShortHeadroom }},
		{"takes_chats", "1 where a new chat can go there.", false, func(a AccountState) any {
			if a.UsableNew && !a.Blocked {
				return 1
			}
			return 0
		}},
	} {
		about(gauge.name, "gauge", gauge.help)
		for _, pool := range pools {
			for _, account := range pool.Accounts {
				if gauge.read && !(account.Known && account.AuthMode == accounts.AuthModeOAuth) {
					continue
				}
				value(gauge.name, gauge.of(account), "provider", string(pool.Provider), "account", account.Account)
			}
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(page.String()))
}
