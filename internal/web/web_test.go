package web

import (
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/deploy"
	"github.com/ninoamine/branchbox/internal/repos"
	"github.com/ninoamine/branchbox/internal/secret"
	"github.com/ninoamine/branchbox/internal/store"
)

type fakeServer struct {
	envs     []box.Environment
	deployed box.Deployment
	data     string // what the dump held
}

func (f *fakeServer) Dump(_ context.Context, name string, w io.Writer) error {
	if name != "shop-main" {
		return errors.New("db is not running")
	}
	_, err := io.WriteString(w, "PGDMP of "+name)
	return err
}
func (f *fakeServer) Deploy(_ context.Context, d box.Deployment, w io.Writer) error {
	raw, _ := os.ReadFile(d.Data)
	f.deployed, f.data = d, string(raw)
	_, _ = io.WriteString(w, "<building> with "+d.Env)
	return nil
}
func (f *fakeServer) Stop(context.Context, string, io.Writer) error   { return nil }
func (f *fakeServer) Delete(context.Context, string, io.Writer) error { return nil }
func (f *fakeServer) Resume(context.Context, string, io.Writer) error { return nil }
func (f *fakeServer) Interrupted(context.Context, string) ([]box.Environment, error) {
	return nil, nil
}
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

func TestDumps(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Its address does not answer, so what is there already is used.
	connected, err := repos.New(ctx, db, nil, filepath.Join(dir, "repos"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AddRepo(ctx, &store.Repo{Name: "shop", URL: "http://127.0.0.1:1/shop"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetFetched(ctx, "shop", time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		args = append([]string{"-C", connected.Path("shop"), "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)
		out, err := exec.Command("git", args...).Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.Mkdir(connected.Path("shop"), 0o700); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "--bare")
	git("update-ref", "refs/heads/new", git("commit-tree", "-m", "first", git("mktree")))
	engine := &fakeServer{envs: []box.Environment{{Name: "shop-main", Branch: "main", Status: "running"}, {Name: "shop-off", Branch: "off", Status: "running"}}}
	jobs, err := deploy.New(ctx, db, connected, engine, filepath.Join(dir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	ui := &UI{Store: db, Repos: connected, Jobs: jobs, Server: engine, Checks: func(context.Context) []box.Check { return nil }}
	srv := httptest.NewServer(ui.Handler())
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	page := srv.URL + "/repos/shop/branch?b=new"
	send := func(from, name, content string) (int, string) {
		t.Helper()
		var body strings.Builder
		form := multipart.NewWriter(&body)
		_ = form.WriteField("b", "new")
		_ = form.WriteField("from", from)
		w, _ := form.CreateFormFile("dump", name)
		_, _ = io.WriteString(w, content)
		_ = form.WriteField("action", "deploy") // the button comes last
		_ = form.Close()
		res, err := c.Post(page, form.FormDataContentType(), strings.NewReader(body.String()))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		jobs.Wait()
		if left, _ := os.ReadDir(filepath.Join(dir, "jobs", "uploads")); len(left) > 0 {
			t.Errorf("%s: the upload was kept: %v", name, left)
		}
		return res.StatusCode, string(raw)
	}
	big := "PGDMP" + strings.Repeat("x", 1<<20)
	if _, body := send("@file", "a.dump", big); !strings.Contains(body, "Create your account") && !strings.Contains(body, "Confirm password") {
		t.Errorf("without signing in: got %s", body)
	}
	if _, err := c.PostForm(srv.URL+"/setup", url.Values{"username": {"amine"}, "password": {"correct horse"}, "confirm": {"correct horse"}}); err != nil {
		t.Fatal(err)
	}
	// Without a key there are no settings to keep.
	res, err := c.PostForm(page, url.Values{"action": {"settings"}, "settings": {"A=1"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 422 || !strings.Contains(string(raw), "BRANCHBOX_SECRET_KEY is not set") || !strings.Contains(string(raw), ">A=1</textarea>") {
		t.Errorf("settings without a key: got %d %s", res.StatusCode, raw)
	}
	if code, body := send("@file", "a.sql", "CREATE TABLE"); code != 422 || !strings.Contains(body, "a.sql is not a PostgreSQL dump") {
		t.Errorf("SQL: got %d %s", code, body)
	}
	if code, body := send("@file", "", ""); code != 422 || !strings.Contains(body, "Choose the dump file") {
		t.Errorf("no file: got %d %s", code, body)
	}
	if engine.deployed.Branch != "" {
		t.Errorf("deployed %+v", engine.deployed)
	}
	if code, _ := send("shop-main", "a.dump", big); code != 200 || engine.deployed.From != "shop-main" || engine.deployed.Data != "" {
		t.Errorf("a copy of a branch: got %d, %+v", code, engine.deployed)
	}
	if code, _ := send("@file", "../../my data.dump", big); code != 200 || engine.data != big || filepath.Base(engine.deployed.Data) != "my data.dump" || engine.deployed.From != "" {
		t.Errorf("got %d, %+v with %d bytes", code, engine.deployed, len(engine.data))
	}

	for branch, want := range map[string]string{"main": "PGDMP of shop-main", "off": "db is not running"} {
		res, err := c.Get(srv.URL + "/repos/shop/dump?b=" + branch)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		file := strings.Contains(res.Header.Get("Content-Disposition"), `filename="shop-main-`)
		if !strings.Contains(string(raw), want) || file != (branch == "main") {
			t.Errorf("%s: got %q %v", branch, raw, res.Header)
		}
	}
}

func TestPassword(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, _, err := ResetPassword(t.Context(), db); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("without an account: %v", err)
	}
	srv := httptest.NewServer((&UI{Store: db}).Handler())
	defer srv.Close()
	post := func(c *http.Client, path string, form url.Values) (int, string) {
		t.Helper()
		res, err := c.PostForm(srv.URL+path, form)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw)
	}
	// Redirects are not followed: the first page needs more than this test has.
	client := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	signedIn := func(c *http.Client) bool {
		res, err := c.Get(srv.URL + "/account")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode == 200
	}
	login := func(pass string) *http.Client {
		c := client()
		post(c, "/login", url.Values{"username": {"amine"}, "password": {pass}})
		return c
	}
	a := client()
	post(a, "/setup", url.Values{"username": {"amine"}, "password": {"the first one"}, "confirm": {"the first one"}})
	b := login("the first one")
	if !signedIn(a) || !signedIn(b) {
		t.Fatal("not signed in")
	}
	for _, x := range []struct{ current, pass, confirm, want string }{
		{"a wrong one", "the second one", "the second one", "current password is wrong"},
		{"the first one", "short", "short", "at least 10"},
		{"the first one", "the second one", "the third one", "differ"},
	} {
		if code, body := post(a, "/account", url.Values{"current": {x.current}, "password": {x.pass}, "confirm": {x.confirm}}); code != 422 || !strings.Contains(body, x.want) {
			t.Errorf("%+v: got %d %s", x, code, body)
		}
	}
	if code, _ := post(a, "/account", url.Values{"current": {"the first one"}, "password": {"the second one"}, "confirm": {"the second one"}}); code != 303 {
		t.Errorf("got %d", code)
	}
	if !signedIn(a) || signedIn(b) || signedIn(login("the first one")) || !signedIn(login("the second one")) {
		t.Error("the change did not apply, or signed out the wrong browser")
	}
	name, pass, err := ResetPassword(t.Context(), db)
	if err != nil || name != "amine" {
		t.Fatalf("got %q, %v", name, err)
	}
	if signedIn(a) || signedIn(login("the second one")) || !signedIn(login(pass)) {
		t.Error("the reset did not apply")
	}
}
