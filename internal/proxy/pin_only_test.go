package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/accounts"
	"github.com/discordwell/subrouter/selectacct"
)

// PATCHES §98: an account listed in SUBROUTER_PIN_ONLY_ACCOUNTS takes pinned
// sessions only. Every provider here is a fake; the Claude fakes fail the test
// on any request they do not expect, a claim among them.

const pinOnlyID = "test-account"

func listPinOnly(server Server, ids ...string) { server.AccountRef.SetPinOnlyAccounts(ids) }

func (d *autoResetClaude) servedList() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.served...)
}

func (d *autoResetClaude) resetServed() {
	d.mu.Lock()
	d.served = nil
	d.mu.Unlock()
}

// freshAndSpare is the test account, nearly unused, which ranks first for a
// new session, and spare.
func freshAndSpare() map[string]*autoResetProfile {
	return map[string]*autoResetProfile{
		pinOnlyID: {week: 5, fable: 5},
		"spare":   {week: 40, fable: 10},
	}
}

// 1 and 2, beside the story an-account-for-pins: a chat whose pin is dropped
// leaves the account, and with no other account a new chat is refused rather
// than placed there.
func TestAPinOnlyAccountTakesNoNewSessionAndServesItsPin(t *testing.T) {
	setAutoResetForTest(t, AutoResetOff, true)
	d := newAutoResetClaude(t, freshAndSpare())
	listPinOnly(d.server, pinOnlyID)
	if answer := d.turn("pinned", opusModel, pinOnlyID); !strings.Contains(answer.body, "msg_"+pinOnlyID) {
		t.Fatalf("the pinned turn got %+v, want the test account's answer", answer)
	}
	if got := d.servedBy("pinned"); got != "spare" {
		t.Fatalf("the same chat without its pin was served by %s, want spare", got)
	}
	alone := newAutoResetClaude(t, map[string]*autoResetProfile{pinOnlyID: {week: 5, fable: 5}})
	listPinOnly(alone.server, pinOnlyID)
	if answer := alone.turn("new", opusModel, ""); answer.status == http.StatusOK || len(alone.servedList()) != 0 {
		t.Fatalf("with no other account a new chat got %d and the upstream saw %v, want a refusal and nothing sent", answer.status, alone.servedList())
	}
}

// 3. A session forced off its account (its turn meets the weekly wall) is
// moved to the best other account, never the listed one, and with no other
// account it is not moved there either.
func TestAForcedMoveNeverLandsOnAPinOnlyAccount(t *testing.T) {
	setAutoResetForTest(t, AutoResetOff, true)
	walled := func(other bool) *autoResetClaude {
		profiles := map[string]*autoResetProfile{
			pinOnlyID: {week: 5, fable: 5},
			"spent":   {week: 50, fable: 10, turn: claudeWall("7d")},
		}
		if other {
			profiles["other"] = &autoResetProfile{week: 60, fable: 10}
		}
		d := newAutoResetClaude(t, profiles)
		d.pinSession("conversation", "spent")
		return d
	}
	calibration := walled(true)
	calibration.turn("conversation", opusModel, "")
	if got := calibration.servedList(); !reflect.DeepEqual(got, []string{"spent", pinOnlyID}) {
		t.Fatalf("calibration: unlisted, the moved turn was served by %v, want spent then %s", got, pinOnlyID)
	}
	d := walled(true)
	listPinOnly(d.server, pinOnlyID)
	if answer := d.turn("conversation", opusModel, ""); answer.status != http.StatusOK ||
		!reflect.DeepEqual(d.servedList(), []string{"spent", "other"}) {
		t.Fatalf("listed: the moved turn got %d, served by %v; want spent then other", answer.status, d.servedList())
	}
	none := walled(false)
	listPinOnly(none.server, pinOnlyID)
	if answer := none.turn("conversation", opusModel, ""); answer.status == http.StatusOK || slices.Contains(none.servedList(), pinOnlyID) {
		t.Fatalf("listed, nothing else: the turn got %d, served by %v; want the refusal and nothing on %s", answer.status, none.servedList(), pinOnlyID)
	}
}

// newSessionVerdictOf is a usage-status row's normalized.new_session.
func newSessionVerdictOf(t *testing.T, row map[string]json.RawMessage) selectacct.NewSessionVerdict {
	t.Helper()
	var normalized struct {
		NewSession *selectacct.NewSessionVerdict `json:"new_session"`
	}
	if err := json.Unmarshal(row["normalized"], &normalized); err != nil || normalized.NewSession == nil {
		t.Fatalf("row has no new-session verdict: %s", row["normalized"])
	}
	return *normalized.NewSession
}

// 4 and the views: a peer reads in usage-status that the account takes nobody,
// not even a chat that has to leave its own account, and the pool page reads
// the mark in pool.json.
func TestPeersSeeAPinOnlyAccountIneligible(t *testing.T) {
	setAutoResetForTest(t, AutoResetOff, true)
	box := newAutoResetClaude(t, freshAndSpare())
	listPinOnly(box.server, pinOnlyID)
	usage, board := usageRows(t, box.server), poolRowsOf(t, box.server)
	listed, spare := newSessionVerdictOf(t, usage[pinOnlyID]), newSessionVerdictOf(t, usage["spare"])
	if listed.Eligible || listed.Reason != selectacct.VerdictPinOnly || listed.RefugeeCap != (selectacct.RefugeeCap{Published: true}) || !spare.Eligible {
		t.Errorf("a peer reads %+v for the listed account and %+v for the other", listed, spare)
	}
	if !board[pinOnlyID].PinOnly || board["spare"].PinOnly {
		t.Errorf("pool.json marks the listed account %v and the other %v", board[pinOnlyID].PinOnly, board["spare"].PinOnly)
	}
}

// latchFiles is what the state directory holds of §93.2's latches.
func latchFiles(t *testing.T, stateDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(stateDir, "auto-reset"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// 5 in real mode (SUBROUTER_AUTO_RESET=1, as on every daemon), beside the story
// what-uses-up-a-saved-reset, which has the week: pinned turns that meet the
// Fable wall on a listed account with a saved Fable reset get the provider's own
// refusal and nothing is claimed. Unlisted, the claim runs.
func TestARealModePinnedTurnAtAPinOnlyWallClaimsAndHoldsNothing(t *testing.T) {
	setAutoResetForTest(t, AutoResetReal, true)
	for _, listed := range []bool{false, true} {
		f := newClaudeClaimFake(t, map[string]*claudeClaimProfile{
			pinOnlyID: {week: 50, fable: 95, grants: []bool{true}}, "spare": {week: 40, fable: 10},
		})
		d := f.daemon(t, t.TempDir())
		if listed {
			listPinOnly(d.server, pinOnlyID)
		}
		f.set(pinOnlyID, func(p *claudeClaimProfile) { p.fable = 100 })
		ask := func() int {
			answer := d.ask("pinned", "claude-fable-5-2", http.Header{"X-Subrouter-Account-Id": {pinOnlyID}})
			settle(t, d.server)
			return answer.status
		}
		first, second := ask(), ask()
		if claims, _ := f.counts(); first != http.StatusTooManyRequests || (second == http.StatusOK) == listed || (claims == 0) != listed {
			t.Errorf("listed %v: the pinned turns got %d and %d, with %d claims", listed, first, second, claims)
		}
	}
}

// 6. §95 never chooses a listed account: in shadow and real mode the same
// account is chosen unlisted, and listed publishes nothing.
func TestAPinOnlyAccountIsNeverChosenForAReset(t *testing.T) {
	for _, mode := range []AutoResetMode{AutoResetShadow, AutoResetReal} {
		for _, listed := range []bool{false, true} {
			d := choiceClaude(t, mode, true, nil, nil)
			if listed {
				listPinOnly(d.server, "held")
			}
			d.pass()
			would, inside := published(t, usageRows(t, d.server)["held"])
			chosen := would != nil || inside != nil
			if chosen == listed {
				t.Fatalf("%s, listed %v: would_choose %+v, reset_choice %+v", mode, listed, would, inside)
			}
			if listed && len(choiceLines(d.logs)) != 0 {
				t.Fatalf("%s, listed: choice lines %v, want none", mode, choiceLines(d.logs))
			}
		}
	}
}

func meterNamed(t *testing.T, meters []UsagePoolMeter, provider, meter string) UsagePoolMeter {
	t.Helper()
	for _, m := range meters {
		if m.Provider == provider && m.Meter == meter {
			return m
		}
	}
	t.Fatalf("no %s %s meter", provider, meter)
	return UsagePoolMeter{}
}

// 7. The pool figures §94 to §96 read leave a listed account out, each with a
// check of its own: burn.json, a peer's reading of this daemon's body, and the
// pool that decides whether a saved reset is used.
func TestThePoolFiguresLeaveAPinOnlyAccountOut(t *testing.T) {
	grant := autoResetWeekGrant("reset", 1, false)
	grant["ends_at"] = time.Now().Add(10 * 24 * time.Hour).UTC().Format(time.RFC3339)
	for _, listed := range []bool{false, true} {
		d := worthClaude(t, AutoResetShadow, map[string]float64{pinOnlyID: 3.0, "spare": 1.2}, map[string]*autoResetProfile{
			pinOnlyID: {week: 30, fable: 10, block: cedarBlock(grant), roll: 100 * time.Hour},
			"spare":   {week: 40, fable: 10, block: cedarBlock(grant), roll: 100 * time.Hour},
		})
		want := []string{"spare", pinOnlyID}
		if listed {
			listPinOnly(d.server, pinOnlyID)
			want = want[:1]
		}
		var burning, peers []string
		for _, account := range meterNamed(t, burnReport(t, d.server).Meters, string(accounts.ProviderClaude), usageMeterWeek).Accounts {
			burning = append(burning, account.ID)
		}
		rec := httptest.NewRecorder()
		d.server.handleUsageStatus(rec, loopbackRequest(http.MethodGet, remotePoolUsagePath, ""))
		for _, row := range readPeerBurn("box", AdminSnapshot{Body: rec.Body.Bytes(), At: time.Now()}).rows {
			peers = append(peers, row.id)
		}
		slices.Sort(burning)
		slices.Sort(peers)
		snapshot, _ := d.server.AccountRef.UsageStatusSnapshot()
		holders := 0
		for _, holding := range d.server.resetPoolOf(d.server.withHeldResets(snapshot), d.server.AccountRef.sharedAutoResets().clock()).holdings {
			holders += holding.holders
		}
		if !slices.Equal(burning, want) || !slices.Equal(peers, want) || holders != len(want) {
			t.Errorf("listed %v: burn.json counts %v, a peer %v, and %d hold a reset; want %v", listed, burning, peers, holders, want)
		}
	}
}

// 8. The daemon sends a listed account nothing of its own: no paid Claude
// Messages probe and no §90 start of a Codex week.
func TestThePoolSendsAPinOnlyAccountNothingOfItsOwn(t *testing.T) {
	transport := &claudeProbeTransport{}
	transport.set(http.StatusInternalServerError, `{}`)
	ref := cacheTestAccountRef(t, transport)
	listed := accounts.Account{ID: pinOnlyID, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-listed"}
	other := accounts.Account{ID: "other", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-other"}
	ref.SetPinOnlyAccounts([]string{pinOnlyID})
	if windows, err := ref.claudeFableProbe(context.Background(), ref.client, listed); err != nil || windows != nil {
		t.Fatalf("the listed account's Fable probe = %v, %v; want nothing", windows, err)
	}
	ref.probeClaudeLiveness(context.Background(), ref.client, listed)
	if got := transport.calls("tok-listed"); got != 0 {
		t.Fatalf("Messages probes on the listed account = %d, want 0", got)
	}
	_, _ = ref.claudeFableProbe(context.Background(), ref.client, other)
	if got := transport.calls("tok-other"); got != 1 {
		t.Fatalf("calibration: probes on an unlisted account = %d, want 1", got)
	}

	server := Server{AccountRef: &AccountRef{}, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))}
	codex := accounts.Account{ID: pinOnlyID, Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
	if !server.selfStartAllowed(codex, accounts.ProviderCodex) {
		t.Fatal("calibration: an unlisted Codex account may not be started")
	}
	listPinOnly(server, pinOnlyID)
	if server.selfStartAllowed(codex, accounts.ProviderCodex) {
		t.Fatal("a listed Codex account may be started by the daemon's own turn")
	}
}

// askWith sends one Messages turn for session with extra headers and names
// the account that served it, "" for none.
func (d *autoResetClaude) askWith(session string, header http.Header) (int, string) {
	d.t.Helper()
	d.resetServed()
	req, err := http.NewRequest(http.MethodPost, d.proxy.URL+"/v1/messages",
		strings.NewReader(`{"model":"`+opusModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		d.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", session)
	for name, values := range header {
		req.Header[name] = values
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	_ = response.Body.Close()
	settle(d.t, d.server)
	served := d.servedList()
	if len(served) == 0 {
		return response.StatusCode, ""
	}
	return response.StatusCode, served[len(served)-1]
}

// 1. A caller's preference is softer than a pin: a new session that prefers
// a listed account starts on the scheduler's pick instead.
func TestAPreferenceForAPinOnlyAccountIsNotHonoured(t *testing.T) {
	setAutoResetForTest(t, AutoResetOff, true)
	for _, listed := range []bool{false, true} {
		d := newAutoResetClaude(t, map[string]*autoResetProfile{
			pinOnlyID: {week: 60, fable: 10},
			"spare":   {week: 5, fable: 5},
		})
		if listed {
			listPinOnly(d.server, pinOnlyID)
		}
		status, served := d.askWith(fmt.Sprintf("prefers-%v", listed), http.Header{"X-Subrouter-Preferred-Account-Id": {pinOnlyID}})
		want := pinOnlyID
		if listed {
			want = "spare"
		}
		if status != http.StatusOK || served != want {
			t.Fatalf("listed %v: a new session preferring the test account got %d on %q, want %s", listed, status, served, want)
		}
	}
}

// 3. An admission spill (one request of a saturated account, sent to the
// least loaded free account) never lands on a listed account.
func TestASpillNeverLandsOnAPinOnlyAccount(t *testing.T) {
	setAutoResetForTest(t, AutoResetOff, true)
	for _, listed := range []bool{false, true} {
		d := newAutoResetClaude(t, map[string]*autoResetProfile{
			"busy":    {week: 40, fable: 10},
			pinOnlyID: {week: 5, fable: 5},
			"zeta":    {week: 60, fable: 10},
		})
		control := testAdmissionSpillControl(2, 4, 1)
		d.server.admission = control
		d.proxy = httptest.NewServer(d.server.Handler())
		t.Cleanup(d.proxy.Close)
		if listed {
			listPinOnly(d.server, pinOnlyID)
		}
		d.pinSession("fan-out", "busy")
		// busy is full with a request waiting, zeta carries one request and is
		// free, and the test account carries none: the least loaded.
		control.mu.Lock()
		bucket := control.bucketLocked(admissionKeyFor(accounts.ProviderClaude, "busy", "claude-opus"))
		bucket.active = bucket.limit
		bucket.waiters = append(bucket.waiters, &admissionWaiter{ready: make(chan struct{})})
		control.bucketLocked(admissionKeyFor(accounts.ProviderClaude, "zeta", "claude-opus")).active = 1
		control.mu.Unlock()
		status, served := d.askWith("fan-out", nil)
		want := pinOnlyID
		if listed {
			want = "zeta"
		}
		if status != http.StatusOK || served != want {
			t.Fatalf("listed %v: the saturated account's request got %d on %q, want it spilled to %s", listed, status, served, want)
		}
	}
}

// 3. The cooked Codex pool's failover redeem (§29.5) spends no credit on a
// listed account and moves no session there.
func TestTheCookedCodexRedeemSkipsAPinOnlyAccount(t *testing.T) {
	for _, listed := range []bool{true, false} {
		var consume int
		server, _ := cookedPoolServer(t, true, &consume)
		server.SchedulerRef.MarkExhausted(accounts.ProviderCodex, "cooked@example.com", "")
		if listed {
			listPinOnly(server, "cooked@example.com")
		}
		_, ok := server.redeemForFailover(context.Background(), accounts.ProviderCodex, "codex", "s1", "", nil)
		if ok != !listed || consume != map[bool]int{true: 0, false: 1}[listed] {
			t.Fatalf("listed %v: revived %v with %d consume calls", listed, ok, consume)
		}
		if _, placed := server.Sessions.Get("codex", "s1"); placed == listed {
			t.Fatalf("listed %v: the session placed %v", listed, placed)
		}
	}
}
