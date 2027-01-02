// Package secret encrypts access tokens and settings before they are stored,
// using AES-256-GCM.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const minKey = 16

var (
	ErrNoKey    = errors.New("BRANCHBOX_SECRET_KEY is not set, but it was when the stored secrets were saved")
	ErrWrongKey = errors.New("BranchBox cannot read the stored secrets: its key (BRANCHBOX_SECRET_KEY, if you set one) is not the one they were saved with")
)

// Box seals and opens values. A nil Box has no key.
type Box struct {
	aead cipher.AEAD
	old  *Box // what it cannot open is tried with this one
}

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
	return &Box{aead: aead}, err
}

// Load returns the Box of a passphrase, or without one, of the key in a file.
// The file is created unless stored is true: then there are secrets that need
// another key, and the Box is nil. A passphrase that is set later also opens
// what was saved with the file.
func Load(passphrase, file string, stored bool) (*Box, error) {
	given, err := New(passphrase)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		if given != nil || stored {
			return given, nil
		}
		raw = []byte(rand.Text() + rand.Text())
		err = create(file, raw)
	}
	if err != nil {
		return nil, err
	}
	own, err := New(string(raw))
	if err != nil || own == nil {
		return nil, fmt.Errorf("the key in %s is damaged", file)
	}
	if given == nil {
		return own, nil
	}
	given.old = own
	return given, nil
}

// create writes a file that is either complete or absent after a crash.
func create(file string, raw []byte) error {
	f, err := os.CreateTemp(filepath.Dir(file), "key-*") // readable by the user only
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // gone already once it is renamed
	_, err = f.Write(raw)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), file)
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
		if b.old != nil {
			return b.old.Open(sealed, owner)
		}
		return nil, ErrWrongKey
	}
	return plain, nil
}
