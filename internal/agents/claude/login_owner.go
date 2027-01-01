package claude

import (
	"cmp"
	"context"
	"strings"
)

// LoginOwner is the account at Anthropic that a login belongs to, as far as anybody has said. The sign-in names both. Of a login from
// before that was kept the daemon learns the organization, which stands on each answer to a turn.
type LoginOwner struct {
	Email        string `json:"email,omitempty"`
	Organization string `json:"organization,omitempty"`
}

// SameAs says whether two logins belong to one account, and known whether that can be told. The address decides where both have one: the
// members of a team share its organization.
func (o LoginOwner) SameAs(other LoginOwner) (same, known bool) {
	switch {
	case o.Email != "" && other.Email != "":
		return strings.EqualFold(o.Email, other.Email), true
	case o.Organization != "" && other.Organization != "":
		return strings.EqualFold(o.Organization, other.Organization), true
	}
	return false, false
}

// Version tells this login from any other, and from itself after a renewal. It is the Account.CredentialVersion of the login.
func (credential *CredentialInfo) Version() string { return loginVersion(credential) }

// NoteLoginOwner writes down what is known of the owner of a profile's login, as long as that login is still of this version.
func (s Store) NoteLoginOwner(ctx context.Context, name, version string, owner LoginOwner) error {
	login, err := s.ReadCredential(ctx, s.claudeInstancePath(name))
	if err != nil || login == nil || loginVersion(login) != version {
		return err
	}
	return s.updateProfile(name, func(profile *Profile) bool {
		was := profile.Owner
		profile.Owner = LoginOwner{Email: cmp.Or(owner.Email, was.Email), Organization: cmp.Or(owner.Organization, was.Organization)}
		return profile.Owner != was
	})
}
