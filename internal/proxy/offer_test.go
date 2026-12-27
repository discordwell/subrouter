package proxy

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/discordwell/subrouter/internal/budget"
)

// described is a Claude chat as one box describes it to another.
func described(sessionID, target string) placement {
	header := claudeCodeHeaders()
	header.Set("X-Claude-Code-Session-Id", sessionID)
	header.Set("X-Subrouter-Agent", "claude")
	header.Set("X-Subrouter-Session", sessionID)
	header.Set(remotePoolHopHeader, "1")
	if target != "" {
		header.Set(remotePoolTargetAccountHeader, target)
	}
	return placement{Method: http.MethodPost, URL: (&url.URL{Path: "/v1/messages"}).RequestURI(), Header: header}
}

// asked puts a question to b as a's daemon does.
func (p *pair) asked(t *testing.T, path string, question, answer any) int {
	t.Helper()
	response, err := p.a.peer().ask(t.Context(), path, question, nil)
	if err != nil || response == nil {
		t.Fatalf("%s: %v, %v", path, response, err)
	}
	if answer != nil && json.NewDecoder(response.Body).Decode(answer) != nil {
		t.Fatalf("%s: status %d and no answer", path, response.StatusCode)
	}
	return response.StatusCode
}

// The owner, 2026-09-28 (P3): the daemon that has an account decides whether it may take
// work, by one implementation. So a box takes a chat on each account just as it has offered
// it, and an offer alone changes nothing there.
func TestABoxTakesAChatJustWhereItOffersTo(t *testing.T) {
	p := newPair(t, map[string]string{"ann": boxUsage(0)}, map[string]string{
		"roomy": boxUsage(10), "spent": boxUsage(100), "pinned": boxUsage(10),
		"small": e2eUsage(time.Now(), 5, 4*time.Hour, 98, 30*time.Hour), // it takes a chat or a few
	}, nil, nil)
	p.b.server.AccountRef.pinOnly.Store(&map[string]bool{"pinned": true})

	take := func(sessionID, target string, crowded bool) int {
		chat := described(sessionID, target)
		chat.Crowded = crowded
		return p.asked(t, placePath, chat, nil)
	}
	offers := func(sessionID string) map[string]accountOffer {
		var answer offerAnswer
		if status := p.asked(t, offerPath, offerQuestion{placement: described(sessionID, ""), Sessions: []string{sessionID}}, &answer); status != http.StatusOK || answer.Session != "" {
			t.Fatalf("asked for an offer: status %d, the chat %q lives there", status, answer.Session)
		}
		out := map[string]accountOffer{}
		for _, offer := range answer.Offers {
			out[offer.ID] = offer
		}
		return out
	}
	for i := range 40 {
		if take("filling-"+strconv.Itoa(i), "small", false) != http.StatusNoContent {
			break
		}
	}
	before := p.b.server.Sessions.All()
	got := offers("asks")
	if len(got) != 4 || got["small"].Standing != budget.Crowded || got["roomy"].Standing != budget.Open {
		t.Fatalf("offers: %+v", got)
	}
	if after := p.b.server.Sessions.All(); len(after) != len(before) {
		t.Errorf("a question left %d sessions where there were %d", len(after), len(before))
	}
	for id, offer := range got {
		for _, crowded := range []bool{false, true} {
			want := offer.Refused == "" && (offer.Standing < budget.Crowded || crowded && offer.Standing == budget.Crowded)
			if status := take("new-"+id+strconv.FormatBool(crowded), id, crowded); (status == http.StatusNoContent) != want {
				t.Errorf("%s was offered as %s %q; told to take a chat, knowing that nobody has room %v, the box answered %d", id, offer.Standing, offer.Refused, crowded, status)
			}
		}
	}

	var answer offerAnswer
	p.asked(t, offerPath, offerQuestion{placement: described("new-roomytrue", ""), Sessions: []string{"nobody", "new-roomytrue"}}, &answer)
	if answer.Session != "new-roomytrue" || answer.Account != "roomy" {
		t.Errorf("asked for a chat that lives there: %+v", answer)
	}
}
