package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStore(t *testing.T) {
	ctx, file := t.Context(), filepath.Join(t.TempDir(), "a?b.db") // an odd name must not become an option
	s, err := Open(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("others can read the records: %v %v", fi, err)
	}
	id, err := s.CreateFirstUser(ctx, "Ann", "h")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateFirstUser(ctx, "eve", "h"); !errors.Is(err, ErrExists) {
		t.Errorf("a second first account: %v", err)
	}
	for token, expires := range map[string]time.Time{"live": time.Now().Add(time.Hour), "old": time.Now().Add(-time.Hour)} {
		if err := s.CreateSession(ctx, []byte(token), id, expires); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if s, err = Open(ctx, file); err != nil { // everything is still there
		t.Fatal(err)
	}
	defer s.Close()
	if u, err := s.SessionUser(ctx, []byte("live")); err != nil || u.Name != "Ann" {
		t.Errorf("got %v, %v", u, err)
	}
	if _, err := s.SessionUser(ctx, []byte("old")); !errors.Is(err, ErrNotFound) {
		t.Errorf("an expired session: %v", err)
	}
	if err := s.DeleteSession(ctx, []byte("live")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SessionUser(ctx, []byte("live")); !errors.Is(err, ErrNotFound) {
		t.Errorf("a session after signing out: %v", err)
	}
}
