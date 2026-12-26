// Package secret encrypts access tokens and settings before they are stored,
// using AES-256-GCM.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"errors"
	"fmt"
)

const minKey = 16

var (
	ErrNoKey    = errors.New("BRANCHBOX_SECRET_KEY is not set, so BranchBox cannot store secrets")
	ErrWrongKey = errors.New("BranchBox cannot read the stored secrets: BRANCHBOX_SECRET_KEY is not the one they were saved with")
)

// Box seals and opens values. A nil Box has no key.
type Box struct{ aead cipher.AEAD }

// New derives the key from a passphrase. An empty one gives a nil Box.
func New(passphrase string) (*Box, error) {
	if passphrase == "" {
		return nil, nil
	}
	if len(passphrase) < minKey {
		return nil, fmt.Errorf("BRANCHBOX_SECRET_KEY needs at least %d characters; create one with: openssl rand -hex 32", minKey)
	}
	k := sha256.Sum256([]byte("branchbox/secrets/v1:" + passphrase))
	block, err := aes.NewCipher(k[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	return &Box{aead}, err
}

// Seal encrypts a value. It can only be opened for the same owner.
func (b *Box) Seal(plain []byte, owner string) ([]byte, error) {
	if b == nil {
		return nil, ErrNoKey
	}
	return b.aead.Seal(nil, nil, plain, []byte(owner)), nil
}

// Open reverses Seal.
func (b *Box) Open(sealed []byte, owner string) ([]byte, error) {
	if b == nil {
		return nil, ErrNoKey
	}
	plain, err := b.aead.Open(nil, nil, sealed, []byte(owner))
	if err != nil {
		return nil, ErrWrongKey
	}
	return plain, nil
}
