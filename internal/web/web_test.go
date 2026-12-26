package web

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/repos"
	"github.com/ninoamine/branchbox/internal/secret"
	"github.com/ninoamine/branchbox/internal/store"
)

func TestAccount(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key, err := secret.New("a long enough passphrase")
	if err != nil {
		t.Fatal(err)
	}
	connected, err := repos.New(t.Context(), db, key, filepath.Join(t.TempDir(), "repos"))
	if err != nil {
		t.Fatal(err)
	}
	ui := &UI{Store: db, Repos: connected, Checks: func(context.Context) []box.Check {
		return []box.Check{{Name: "Control Docker", Detail: "<b>", OK: true}}
	}}
	srv := httptest.NewServer(ui.Handler())
	defer srv.Close()
	client := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		return &http.Client{Jar: jar}
	}
	read := func(res *http.Response, err error) (int, string, string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Request.URL.Path, string(b)
	}
	form := func(name, pass, confirm string) url.Values {
		return url.Values{"username": {name}, "password": {pass}, "confirm": {confirm}}
	}
	want := func(what string, code int, path, text string) func(int, string, string) {
		return func(c int, p, body string) {
			t.Helper()
			if c != code || p != path || !strings.Contains(body, text) {
				t.Errorf("%s: got %d %s, want %d %s with %q\n%s", what, c, p, code, path, text, body)
			}
		}
	}

	a := client()
	want("first visit", 200, "/setup", "Create account")(read(a.Get(srv.URL)))
	want("short password", 422, "/setup", "at least 10")(read(a.PostForm(srv.URL+"/setup", form("ann", "short", "short"))))
	want("typo", 422, "/setup", "differ")(read(a.PostForm(srv.URL+"/setup", form("ann", "long enough", "long enougj"))))
	want("setup", 200, "/", "&lt;b&gt;")(read(a.PostForm(srv.URL+"/setup", form("ann", "long enough", "long enough"))))

	b := client()
	want("signed out", 200, "/login", "Sign in")(read(b.Get(srv.URL + "/")))
	want("second setup", 200, "/login", "Sign in")(read(b.PostForm(srv.URL+"/setup", form("eve", "long enough", "long enough"))))
	want("wrong password", 401, "/login", "Wrong")(read(b.PostForm(srv.URL+"/login", form("ann", "wrong", ""))))
	want("unknown user", 401, "/login", "Wrong")(read(b.PostForm(srv.URL+"/login", form("eve", "long enough", ""))))
	want("sign in", 200, "/", "Repositories")(read(b.PostForm(srv.URL+"/login", form("Ann", "long enough", ""))))

	// A repository whose settings are shown by name only.
	sealed, err := key.Seal([]byte(`[{"Name":"API_KEY","Value":"hunter2"}]`), "settings/shop")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AddRepo(t.Context(), &store.Repo{Name: "shop", URL: "https://example.com/shop", Settings: sealed}); err != nil {
		t.Fatal(err)
	}
	want("list", 200, "/", `href="/repos/shop"`)(read(b.Get(srv.URL + "/")))
	want("connect", 200, "/connect", "HTTPS address")(read(b.Get(srv.URL + "/connect")))
	want("bad address", 422, "/connect", `value="git@host:x"`)(read(b.PostForm(srv.URL+"/connect", url.Values{"url": {"git@host:x"}})))
	code, _, body := read(b.Get(srv.URL + "/repos/shop"))
	if code != 200 || !strings.Contains(body, "API_KEY") || strings.Contains(body, "hunter2") {
		t.Errorf("settings: got %d\n%s", code, body)
	}
	want("typo in settings", 422, "/repos/shop/settings", "line 1")(read(b.PostForm(srv.URL+"/repos/shop/settings", url.Values{"settings": {"oops"}})))
	want("change settings", 200, "/repos/shop", "No settings")(read(b.PostForm(srv.URL+"/repos/shop/settings", url.Values{"remove": {"API_KEY"}})))
	want("unknown", 404, "/repos/none", "No such repository")(read(b.Get(srv.URL + "/repos/none")))
	want("not for others", 200, "/login", "Sign in")(read(client().PostForm(srv.URL+"/repos/shop/remove", nil)))
	want("remove", 200, "/", "Connect a Git repository")(read(b.PostForm(srv.URL+"/repos/shop/remove", nil)))

	// A branch's own page must not act for the user.
	req, _ := http.NewRequest("POST", srv.URL+"/logout", nil)
	req.Header.Set("Sec-Fetch-Site", "same-site")
	if code, _, _ := read(b.Do(req)); code != http.StatusForbidden {
		t.Errorf("a post from a branch: got %d", code)
	}
	want("still signed in", 200, "/", "Repositories")(read(b.Get(srv.URL + "/")))
	want("sign out", 200, "/login", "Sign in")(read(b.PostForm(srv.URL+"/logout", nil)))
	want("after signing out", 200, "/login", "Sign in")(read(b.Get(srv.URL + "/")))
}
