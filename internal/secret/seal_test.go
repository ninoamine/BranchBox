package secret

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestBox(t *testing.T) {
	b, err := New("a passphrase that is long")
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := b.Seal([]byte("token"), "shop")
	if err != nil || bytes.Contains(sealed, []byte("token")) {
		t.Fatalf("%q %v", sealed, err)
	}
	if got, err := b.Open(sealed, "shop"); err != nil || string(got) != "token" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := b.Open(sealed, "other"); !errors.Is(err, ErrWrongKey) {
		t.Errorf("opened for another owner: %v", err)
	}
	other, _ := New("another passphrase, also long")
	if _, err := other.Open(sealed, "shop"); !errors.Is(err, ErrWrongKey) {
		t.Errorf("opened with another key: %v", err)
	}
	if _, err := New("short"); err == nil {
		t.Error("accepted a short key")
	}
	none, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := none.Seal(nil, ""); !errors.Is(err, ErrNoKey) {
		t.Errorf("got %v", err)
	}
}

func TestLoad(t *testing.T) {
	file := filepath.Join(t.TempDir(), "secret.key")
	load := func(passphrase string, stored bool) *Box {
		t.Helper()
		b, err := Load(passphrase, file, stored)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	opens := func(b *Box, sealed []byte) bool {
		got, err := b.Open(sealed, "shop")
		return err == nil && string(got) == "token"
	}
	const passphrase = "a passphrase that is long"
	given, _ := load(passphrase, false).Seal([]byte("token"), "shop")
	if b := load("", true); b != nil {
		t.Error("made a key although the stored secrets need another")
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("made a file that is not needed")
	}
	sealed, err := load("", false).Seal([]byte("token"), "shop")
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("got %v, %v", fi, err)
	}
	if b := load("", true); !opens(b, sealed) || opens(b, given) {
		t.Error("the key in the file changed")
	}
	if b := load(passphrase, true); !opens(b, sealed) || !opens(b, given) {
		t.Error("a passphrase that was added does not open both")
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load("", file, true); err == nil {
		t.Error("took an empty file for a key")
	}
}
