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
	"github.com/ninoamine/branchbox/internal/store"
)

func TestAccount(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ui := &UI{Store: db, Checks: func(context.Context) []box.Check {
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
