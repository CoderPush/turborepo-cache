// Package auth maps bearer tokens onto cache roles.
//
// The main token reads and writes the main area. The shared token, for pull
// requests and other untrusted clients, writes the shared area and reads
// shared with a fallback to main. Tokens are compared as SHA-256 digests with
// crypto/subtle so the comparison does not stop early on a mismatch and does
// not depend on the token length.
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
)

// Role is the caller identity derived from a bearer token.
type Role string

const (
	RoleMain   Role = "main"
	RoleShared Role = "shared"
)

// Authenticator holds digests of the configured tokens, not the tokens.
type Authenticator struct {
	main   [sha256.Size]byte
	shared [sha256.Size]byte
}

// New hashes both tokens. The caller must pass two different non-empty tokens.
func New(mainToken, sharedToken string) (*Authenticator, error) {
	if mainToken == "" || sharedToken == "" {
		return nil, errEmpty
	}
	if mainToken == sharedToken {
		return nil, errSame
	}
	return &Authenticator{
		main:   sha256.Sum256([]byte(mainToken)),
		shared: sha256.Sum256([]byte(sharedToken)),
	}, nil
}

// Role reports which token matched. It always compares both digests.
// Unknown tokens, including a token that somehow matches both, are rejected.
func (a *Authenticator) Role(token string) (Role, bool) {
	sum := sha256.Sum256([]byte(token))
	mainOK := subtle.ConstantTimeCompare(sum[:], a.main[:])
	sharedOK := subtle.ConstantTimeCompare(sum[:], a.shared[:])
	if mainOK == 1 && sharedOK == 0 {
		return RoleMain, true
	}
	if sharedOK == 1 && mainOK == 0 {
		return RoleShared, true
	}
	return "", false
}
