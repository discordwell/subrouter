package accounts

import "errors"

const StoreAuthorityChallengeHeader = "X-Subrouter-Store-Challenge"

// StoreAuthorityProof: no launcher from before control.sock runs on Windows.
func StoreAuthorityProof(string, string) (id, proof string, err error) {
	return "", "", errors.New("not on Windows")
}
