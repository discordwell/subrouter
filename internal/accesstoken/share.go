package accesstoken

import (
	"errors"
	"time"
)

// A client machine's token is good at every box that shares its clients
// (PATCHES §153), so it is added and withdrawn at any one of them. The boxes
// copy each other's membership tokens as they stand in the file: a name, an
// expiry and a hash. The token itself is nowhere but on the client.

// Clients is what this store tells another box: its membership tokens, the
// revoked ones too.
func (s Store) Clients() ([]Token, error) {
	tokens, err := s.read()
	if err != nil {
		return nil, err
	}
	var clients []Token
	for _, token := range tokens {
		if token.Role == RoleMembership && token.Problem() == nil {
			clients = append(clients, token)
		}
	}
	return clients, nil
}

var errNothingNew = errors.New("nothing new")

// Adopt takes over what another box says of its clients. A token this store
// has is revoked if it is revoked there. One that it does not have, and that
// is active, is added, unless another active token has its name. Nothing but a
// membership token is taken, whatever the other box sends. Adopting the same
// list again changes nothing.
func (s Store) Adopt(clients []Token) (added, revoked, clashing []string, err error) {
	now := s.now()
	err = s.mutate(func(tokens []Token) ([]Token, error) {
		added, revoked, clashing = nil, nil, nil
		at, active := map[string]int{}, map[string]bool{}
		for i, token := range tokens {
			at[token.Hash] = i
			active[token.Name] = active[token.Name] || token.StateAt(now) == StateActive
		}
		for _, client := range clients {
			if client.Role != RoleMembership || client.Problem() != nil {
				continue
			}
			i, known := at[client.Hash]
			switch {
			case known && tokens[i].Role == RoleMembership && client.Revoked && !tokens[i].Revoked:
				tokens[i].Revoked, tokens[i].RevokedAt = true, client.RevokedAt
				revoked = append(revoked, client.Name)
			case known || client.StateAt(now) != StateActive:
			case active[client.Name]:
				clashing = append(clashing, client.Name)
			default:
				at[client.Hash], active[client.Name] = len(tokens), true
				tokens = append(tokens, Token{Name: client.Name, Role: RoleMembership, Hash: client.Hash, Prefix: client.Prefix,
					CreatedAt: client.CreatedAt, ExpiresAt: client.ExpiresAt.UTC()})
				added = append(added, client.Name)
			}
		}
		if len(added)+len(revoked) == 0 {
			return nil, errNothingNew
		}
		return tokens, nil
	})
	if errors.Is(err, errNothingNew) {
		err = nil
	}
	return added, revoked, clashing, err
}

// SharePollEvery is how often a box reads the others' clients: how long a
// token withdrawn at one box is still good at another.
const SharePollEvery = 15 * time.Second
