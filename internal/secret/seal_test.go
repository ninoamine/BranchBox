package secret

import (
	"bytes"
	"errors"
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
