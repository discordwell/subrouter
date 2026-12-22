package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discordwell/subrouter/internal/accesstoken"
)

const (
	clientTokensPath = "/_subrouter/client-tokens"
	// A token this box does not know is looked for at the others at once, at
	// most this often: anyone can present one.
	unknownClientEvery = 2 * time.Second
	clientTokensMax    = 4 << 20
)

// SharedClients shares client machines' tokens with other boxes (PATCHES
// §153): one that is added or withdrawn at any of them is good, or not, at all.
// Nil shares nothing.
type SharedClients struct {
	// Store is this box's token file.
	Store accesstoken.Store
	// Boxes are the peers, by name, whose clients are this box's too.
	Boxes []string

	// asking is held while the others are asked about a token, so that every
	// caller who presents it waits for the answer.
	asking sync.Mutex
	asked  time.Time

	mu     sync.Mutex
	warned map[string]bool
}

func (c *SharedClients) shares(peer string) bool {
	return c != nil && slices.ContainsFunc(c.Boxes, func(name string) bool { return strings.EqualFold(name, peer) })
}

// handleClientTokens tells a box this one shares with its clients: names,
// expiries and hashes of tokens, and no token.
func (s Server) handleClientTokens(w http.ResponseWriter, r *http.Request) {
	presented := s.namedToken(bearerToken(r.Header.Get("Authorization")))
	if s.SharedClients == nil || r.Method != http.MethodGet ||
		presented.Verdict != accesstoken.VerdictValid || presented.Token.Role != accesstoken.RolePeer {
		http.NotFound(w, r)
		return
	}
	clients, err := s.SharedClients.Store.Clients()
	if err != nil {
		http.Error(w, "the token file cannot be read", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, clients)
}

// RunSharedClients adopts the other boxes' clients until ctx ends.
func (s Server) RunSharedClients(ctx context.Context) {
	if s.SharedClients == nil {
		return
	}
	ticker := time.NewTicker(accesstoken.SharePollEvery)
	defer ticker.Stop()
	for {
		s.adoptClients(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// adoptClients reads each sharing peer's clients once.
func (s Server) adoptClients(ctx context.Context) {
	var asking sync.WaitGroup
	for _, p := range s.peers() {
		if s.SharedClients.shares(p.name()) && p.carriesCredentials() {
			asking.Go(func() { s.adoptClientsOf(ctx, p) })
		}
	}
	asking.Wait()
}

func (s Server) adoptClientsOf(ctx context.Context, p *RemotePool) {
	ctx, cancel := context.WithTimeout(ctx, handoverTimeout)
	defer cancel()
	at := *p.URL
	at.Path = p.URL.Path + clientTokensPath
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, at.String(), nil)
	if err != nil {
		return
	}
	request.Header.Set("Authorization", "Bearer "+p.Token)
	response, err := p.client.Do(request)
	if err != nil {
		return
	}
	defer response.Body.Close()
	var clients []accesstoken.Token
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, clientTokensMax)).Decode(&clients) != nil {
		return
	}
	added, revoked, clashing, err := s.SharedClients.Store.Adopt(clients)
	if s.Logger == nil {
		return
	}
	switch {
	case err != nil:
		s.Logger.Warn("another box's client tokens were not kept", "remote", p.name(), "error", err)
	case len(added)+len(revoked) > 0:
		s.Logger.Info("another box's client tokens kept", "remote", p.name(), "added", strings.Join(added, ","), "revoked", strings.Join(revoked, ","))
	}
	s.SharedClients.mu.Lock()
	defer s.SharedClients.mu.Unlock()
	for _, name := range clashing {
		if !s.SharedClients.warned[name] {
			if s.SharedClients.warned == nil {
				s.SharedClients.warned = map[string]bool{}
			}
			s.SharedClients.warned[name] = true
			s.Logger.Warn("a client token of another box has the name of a different one here, and is not good here", "remote", p.name(), "name", name)
		}
	}
}

// carriesCredentials: a credential may cross this link. The peer is known by
// its pinned certificate, or the link never leaves the machine.
func (p *RemotePool) carriesCredentials() bool {
	if p == nil || p.URL == nil {
		return false
	}
	if p.URL.Scheme == "https" && p.Fingerprint != "" {
		return true
	}
	address, err := netip.ParseAddr(p.URL.Hostname())
	return err == nil && address.IsLoopback()
}

// clientOfAnotherBox asks the sharing boxes about a token this one does not
// know, and classifies it again: one added there a moment ago.
func (s Server) clientOfAnotherBox(ctx context.Context, presented string) accesstoken.Result {
	unknown := accesstoken.Result{Verdict: accesstoken.VerdictUnknown}
	c := s.SharedClients
	if c == nil || !strings.HasPrefix(presented, accesstoken.Prefix) {
		return unknown
	}
	c.asking.Lock()
	defer c.asking.Unlock()
	if known := s.namedToken(presented); known.Verdict != accesstoken.VerdictUnknown || time.Since(c.asked) < unknownClientEvery {
		return known
	}
	s.adoptClients(context.WithoutCancel(ctx))
	c.asked = time.Now()
	return s.namedToken(presented)
}
