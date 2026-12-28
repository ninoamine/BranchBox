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

	"github.com/coder/websocket"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/deploy"
	"github.com/ninoamine/branchbox/internal/repos"
	"github.com/ninoamine/branchbox/internal/secret"
	"github.com/ninoamine/branchbox/internal/store"
)

type fakeServer struct{ envs []box.Environment }

func (f *fakeServer) Deploy(_ context.Context, d box.Deployment, w io.Writer) error {
	_, _ = io.WriteString(w, "<building> with "+d.Env)
	return nil
}
func (f *fakeServer) Stop(context.Context, string, io.Writer) error   { return nil }
func (f *fakeServer) Delete(context.Context, string, io.Writer) error { return nil }
func (f *fakeServer) Environments(context.Context, string) ([]box.Environment, error) {
	return f.envs, nil
}
func (f *fakeServer) Terminal(context.Context, string, string, uint16, uint16) (*box.Terminal, error) {
	return nil, box.ErrNoShell
}
func (f *fakeServer) Tail(_ context.Context, name, service string, _ int) (string, error) {
	return "\x1b[1m<hello> from " + name + service, nil
}

func TestPages(t *testing.T) {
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
	engine := &fakeServer{}
	jobs, err := deploy.New(t.Context(), db, connected, engine, filepath.Join(t.TempDir(), "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	ui := &UI{Store: db, Repos: connected, Jobs: jobs, Server: engine, Checks: func(context.Context) []box.Check {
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

	engine.envs = []box.Environment{
		{Name: "shop-feature-x", Branch: "feature/x", Status: "running", URL: "http://shop-feature-x.localhost:8090", Services: []string{"web"}},
		{Name: "shop-main", Branch: "main", Status: "running"}}
	branch := srv.URL + "/repos/shop/branch?b=feature%2Fx"
	want("deployed", 200, "/repos/shop", "http://shop-feature-x.localhost:8090")(read(b.Get(srv.URL + "/repos/shop")))
	want("branch", 200, "/repos/shop/branch", "no longer in the repository")(read(b.Get(branch)))
	want("gone branch", 409, "/repos/shop/branch", "no longer in the repository")(read(b.PostForm(branch, url.Values{"action": {"deploy"}})))
	want("bad action", 400, "/repos/shop/branch", "unknown")(read(b.PostForm(branch, url.Values{"action": {"explode"}})))
	want("stop", 200, "/repos/shop/branch", "Stop")(read(b.PostForm(branch, url.Values{"action": {"stop"}})))
	jobs.Wait()
	want("stopped", 200, "/repos/shop/branch", "Done")(read(b.Get(branch)))
	want("unknown branch", 200, "/repos/shop", "Settings")(read(b.Get(srv.URL + "/repos/shop/branch?b=none")))
	want("logs", 200, "/repos/shop/logs", "\">&lt;hello&gt; from shop-feature-xweb")(read(b.Get(srv.URL + "/repos/shop/logs?service=web&b=feature%2Fx")))
	want("logs of another service", 200, "/repos/shop/logs", "no container for that")(read(b.Get(srv.URL + "/repos/shop/logs?service=-f&b=feature%2Fx")))
	want("turn on", 200, "/repos/shop/branch", "")(read(b.PostForm(branch, url.Values{"action": {"auto"}, "on": {"1"}})))
	if on, err := db.AutoDeploy(t.Context(), "shop-feature-x"); err != nil || !on {
		t.Errorf("got %v, %v", on, err)
	}
	want("terminal", 200, "/repos/shop/terminal", `data-service="web"`)(read(b.Get(srv.URL + "/repos/shop/terminal?service=web&b=feature%2Fx")))
	want("terminal of another service", 200, "/repos/shop/terminal", "no container for that")(read(b.Get(srv.URL + "/repos/shop/terminal?service=db&b=feature%2Fx")))
	connect := srv.URL + "/repos/shop/terminal/connect?service=web&b=feature%2Fx"
	dial := func(c *http.Client, origin string) (string, error) {
		conn, _, err := websocket.Dial(t.Context(), connect, &websocket.DialOptions{HTTPClient: c, HTTPHeader: http.Header{"Origin": {origin}}})
		if err != nil {
			return "", err
		}
		defer conn.CloseNow()
		_, text, err := conn.Read(t.Context())
		return string(text), err
	}
	if text, err := dial(b, srv.URL); err != nil || !strings.Contains(text, "no shell") {
		t.Errorf("terminal: got %q, %v", text, err)
	}
	if _, err := dial(b, "http://shop-main.localhost:8090"); err == nil {
		t.Error("the page of a branch opened a terminal")
	}
	if _, err := dial(client(), srv.URL); err == nil {
		t.Error("a terminal opened without signing in")
	}
	want("latest", 200, "/repos/shop/latest", "1")(read(b.Get(srv.URL + "/repos/shop/latest?b=feature%2Fx")))
	want("output", 200, "/jobs/1/output", "")(read(b.Get(srv.URL + "/jobs/1/output?from=0")))
	want("no output", 404, "/jobs/9/output", "")(read(b.Get(srv.URL + "/jobs/9/output?from=0")))
	want("remove in use", 409, "/repos/shop/remove", "Delete the deployed branches")(read(b.PostForm(srv.URL+"/repos/shop/remove", nil)))
	engine.envs = nil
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
