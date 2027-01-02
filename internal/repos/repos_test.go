package repos

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ninoamine/branchbox/internal/secret"
	"github.com/ninoamine/branchbox/internal/store"
)

func TestParseSettings(t *testing.T) {
	got, err := ParseSettings("# note\n\nA=1\r\nexport B = 'x y' # why\nC=\nA=2=3\nD=\"a\\\"b\"\n")
	want := []Setting{{"A", "2=3"}, {"B", "'x y' # why"}, {"C", ""}, {"D", `"a\"b"`}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, %v", got, err)
	}
	for _, bad := range []string{"A", "=1", "a b=1", "A='x\ny'", `A="x\"`} {
		_, err := ParseSettings("OK=1\n" + bad)
		if err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("%q: got %v", bad, err)
		}
		if err != nil && strings.Contains(err.Error(), "'x") {
			t.Errorf("the message shows a value: %v", err)
		}
	}
}

func TestParseURL(t *testing.T) {
	for in, ok := range map[string]bool{
		"https://github.com/a/b": true, " https://github.com/a/b.git/ ": true, "https://me@host/b": true, "http://gitea.local:3000/a/b": true,
		"": false, "git@github.com:a/b.git": false, "ssh://git@host/b": false, "file:///etc": false, "/etc": false, "ext::sh": false,
		"https://github.com": false, "https://me:pass@host/b": false, "https://github.com/a/b?tab=x": false,
	} {
		if _, err := parseURL(in); (err == nil) != ok {
			t.Errorf("%q: got %v", in, err)
		}
	}
}

// gitHost serves the repositories in root to those who know the token.
func gitHost(t *testing.T, root, token string) string {
	t.Helper()
	exe, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{Path: exe, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, _ := r.BasicAuth(); user != "x-access-token" || pass != token {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSL_CAINFO", ca)
	return srv.URL
}

func TestService(t *testing.T) {
	const token = "s3cret-token"
	ctx, root, home := t.Context(), t.TempDir(), t.TempDir()
	work := filepath.Join(root, "shop")
	run := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "user.name=Ann", "-c", "user.email=a@example.com"}, args...)...)
		c.Dir = work
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	run("init", "-q", "-b", "trunk")
	run("commit", "-q", "--allow-empty", "-m", "first")
	run("branch", "old/one")
	run("checkout", "-qb", "feature/x")
	run("commit", "-q", "--allow-empty", "-m", "newer")
	run("checkout", "-q", "trunk")
	address := gitHost(t, root, token) + "/shop"

	db, err := store.Open(ctx, filepath.Join(home, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key, _ := secret.New("a long enough passphrase")
	s, err := New(ctx, db, key, filepath.Join(home, "repos"))
	if err != nil {
		t.Fatal(err)
	}
	refused := func(err error, text string) {
		t.Helper()
		if bad := (Invalid{}); !errors.As(err, &bad) || !strings.Contains(err.Error(), text) {
			t.Errorf("got %v, want %q", err, text)
		}
	}
	_, err = s.Connect(ctx, Input{URL: address})
	refused(err, "needs an access token")
	_, err = s.Connect(ctx, Input{URL: address, Token: "wrong"})
	refused(err, "still valid")
	_, err = s.Connect(ctx, Input{URL: "http://127.0.0.1:1/shop", Token: token})
	refused(err, "only sent over HTTPS")
	if list, err := s.List(ctx); err != nil || len(list) != 0 {
		t.Errorf("a refused repository was saved: %v %v", list, err)
	}

	name, err := s.Connect(ctx, Input{URL: address, Token: token, Settings: "A=1\nPASSWORD=hunter2"})
	if err != nil || name != "shop" {
		t.Fatalf("got %q, %v", name, err)
	}
	_, err = s.Connect(ctx, Input{URL: address, Token: token})
	refused(err, "already")
	names := func() string {
		t.Helper()
		s.Wait()
		r, err := s.Get(ctx, name)
		if err != nil || r.Problem != "" || r.Fetching {
			t.Fatalf("got %+v, %v", r, err)
		}
		bs, err := s.Branches(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, b := range bs {
			out = append(out, b.Name+":"+b.Subject)
		}
		return strings.Join(out, " ")
	}
	if got := names(); !strings.HasPrefix(got, "trunk:first ") || !strings.Contains(got, "feature/x:newer") || !strings.Contains(got, "old/one:first") {
		t.Errorf("got %s", got)
	}

	// Rewritten, new and deleted branches are followed.
	run("branch", "-D", "old/one")
	run("commit", "-q", "--amend", "--allow-empty", "-m", "rewritten")
	run("branch", "-m", "feature/x", "feature") // a folder of the old name is in the way
	s.Fetch(name)
	if got := names(); got != "trunk:rewritten feature:newer" {
		t.Errorf("got %s", got)
	}

	// Nothing secret is written in the clear.
	if err := filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p)
		for _, secret := range []string{token, "hunter2"} {
			if strings.Contains(string(raw), secret) {
				t.Errorf("%s contains %s", p, secret)
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.ChangeSettings(ctx, name, "", "B=2\nA=3", []string{"PASSWORD"}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Settings(ctx, name, ""); err != nil || !reflect.DeepEqual(got, []Setting{{"A", "3"}, {"B", "2"}}) {
		t.Errorf("got %v, %v", got, err)
	}
	if err := s.ChangeSettings(ctx, name, "feature", "B=own\nC=4", nil); err != nil {
		t.Fatal(err)
	}
	if got, err := s.EnvFile(ctx, name, "feature"); err != nil || got != "A=3\nB=own\nC=4\n" {
		t.Errorf("a branch with its own settings: got %q, %v", got, err)
	}
	if err := s.ChangeSettings(ctx, name, "gone", "D=5", nil); err != nil {
		t.Fatal(err)
	}
	for branch, want := range map[string]int{"feature": 2, "gone": 0} {
		if err := s.ForgetBranch(ctx, name, branch); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Settings(ctx, name, branch); err != nil || len(got) != want {
			t.Errorf("%s keeps %v, %v", branch, got, err)
		}
	}
	if got, err := s.EnvFile(ctx, name, "trunk"); err != nil || got != "A=3\nB=2\n" {
		t.Errorf("got %q, %v", got, err)
	}
	if err := s.Update(ctx, name); err != nil {
		t.Error(err)
	}
	refused(s.ChangeToken(ctx, name, "wrong"), "still valid")
	refused(s.ChangeToken(ctx, name, ""), "needs an access token")

	// Another key does not lose what is stored, and says what is wrong.
	otherKey, _ := secret.New("some other passphrase")
	other, err := New(ctx, db, otherKey, s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.ChangeSettings(ctx, name, "", "C=1", nil); !errors.Is(err, secret.ErrWrongKey) {
		t.Errorf("got %v", err)
	}
	refused(other.Update(ctx, name), "BRANCHBOX_SECRET_KEY")
	if r, _ := other.Get(ctx, name); !strings.Contains(r.Problem, "BRANCHBOX_SECRET_KEY") || r.Fetched.IsZero() {
		t.Errorf("got %+v", r)
	}

	// Removing it, also in the middle of a fetch, leaves nothing.
	s.Fetch(name)
	if err := s.Remove(ctx, name); err != nil {
		t.Fatal(err)
	}
	s.Wait()
	if left, _ := os.ReadDir(s.dir); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
	if _, err := s.Get(ctx, name); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("got %v", err)
	}

	stopped, cancel := context.WithCancel(ctx)
	cancel()
	late, err := New(stopped, db, key, s.dir)
	if err != nil {
		t.Fatal(err)
	}
	late.Fetch(name) // does nothing
	late.Wait()
}
