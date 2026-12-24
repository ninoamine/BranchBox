package box

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"feature-login":    "feature-login",
		"feature/Login_v2": "feature-login-v2",
		"--fix//it--":      "fix-it",
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("a", 80)
	if a, b := Slug(long+"1"), Slug(long+"2"); a == b || len(a) > maxLabel {
		t.Errorf("long names must stay distinct and fit in a DNS label: %q %q", a, b)
	}
	if a, b := Slug("日本"), Slug("中国"); a == b || a == "" {
		t.Errorf("names without ASCII letters must stay distinct: %q %q", a, b)
	}
}

const minimal = "web: {service: app, port: 80}\n"

func TestParseConfig(t *testing.T) {
	c, err := parseConfig([]byte(minimal + "databases: [db]\ntimeout: 30s\n"))
	if err != nil || c.Timeout != 30*time.Second || c.Databases[0] != "db" {
		t.Fatalf("got %+v, %v", c, err)
	}
	for name, y := range map[string]string{
		"empty":           "",
		"no service":      "web: {port: 80}",
		"no port":         "web: {service: app}",
		"relative health": "web: {service: app, port: 80, health: ok}",
		"unknown key":     minimal + "database: [db]",
		"web as database": minimal + "databases: [app]",
		"empty migrate":   minimal + "migrate: {service: app}",
		"seed outside":    minimal + "seed: {service: app, command: cat, file: ../x.sql}",
	} {
		if _, err := parseConfig([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func isolated(t *testing.T, services, rest string) (*composeFile, error) {
	t.Helper()
	f, err := parseCompose("p", []byte(`{"name":"x","services":{`+services+`}`+rest+`}`))
	if err != nil {
		t.Fatal(err)
	}
	c, err := parseConfig([]byte(minimal + "databases: [db]\n"))
	if err != nil {
		t.Fatal(err)
	}
	return f, f.isolate(c, "/src")
}

func TestIsolate(t *testing.T) {
	f, err := isolated(t, `
		"app":{"build":{"context":"/src"},"image":"shop:dev","container_name":"shop","ports":[{"target":80,"published":"8080"}]},
		"worker":{"image":"shop:dev"},
		"db":{"image":"postgres:18","ports":[{"target":5432}],"volumes":[{"type":"volume","source":"data","target":"/var/lib/postgresql"},{"type":"bind","source":"/src/init","target":"/init"}]}`,
		`,"volumes":{"data":{"name":"shared"}},"networks":{"default":{"name":"shared"},"corp":{"name":"corp","external":true}}`)
	if err != nil {
		t.Fatal(err)
	}
	app := f.service("app")
	if app["ports"] != nil || app["container_name"] != nil || f.service("db")["ports"] != nil {
		t.Error("host ports and container names must go")
	}
	if app["image"] != "p-app" || f.service("worker")["image"] != "p-app" || f.service("db")["image"] != "postgres:18" {
		t.Errorf("images: %v %v", app["image"], f.service("worker")["image"])
	}
	if n := f.section("volumes")["data"].(object)["name"]; n != "p_data" {
		t.Errorf("volume name %v", n)
	}
	nets := f.section("networks")
	if nets["default"].(object)["name"] != "p_default" || nets["corp"].(object)["name"] != "corp" {
		t.Errorf("networks %v", nets)
	}
}

func TestIsolateRefusesSharedDatabases(t *testing.T) {
	mount := func(m string) string { return `"app":{"image":"a"},"db":{"image":"b","volumes":[` + m + `]}` }
	vol := mount(`{"type":"volume","source":"v","target":"/d"}`)
	for name, c := range map[string][2]string{
		"outside folder":  {mount(`{"type":"bind","source":"/home/me/pg","target":"/d"}`), ""},
		"sibling folder":  {mount(`{"type":"bind","source":"/src2","target":"/d"}`), ""},
		"external volume": {vol, `,"volumes":{"v":{"name":"v","external":true}}`},
		"device volume":   {vol, `,"volumes":{"v":{"driver_opts":{"type":"none","device":"/pg"}}}`},
		"host network":    {`"app":{"image":"a","network_mode":"host"},"db":{"image":"b"}`, ""},
		"missing service": {`"app":{"image":"a"}`, ""},
	} {
		if _, err := isolated(t, c[0], c[1]); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := isolated(t, mount(`{"type":"bind","source":"/etc/certs","target":"/c","read_only":true}`), ""); err != nil {
		t.Errorf("read-only mounts are harmless: %v", err)
	}
}

func TestPersist(t *testing.T) {
	f, err := isolated(t, `"app":{"image":"a"},"db":{"image":"b","volumes":[{"type":"volume","source":"v","target":"/kept/"}]}`, `,"volumes":{"v":{}}`)
	if err != nil {
		t.Fatal(err)
	}
	f.persist("db", []string{"/kept", "/data"})
	m := f.mounts("db")
	if len(m) != 2 || m[1]["target"] != "/data" || f.section("volumes")["branchbox-db-data"] == nil {
		t.Errorf("mounts %v, volumes %v", m, f.section("volumes"))
	}
}

func TestKnownData(t *testing.T) {
	for image, want := range map[string]int{"valkey/valkey:9-alpine": 1, "localhost:5000/redis": 1, "redis@sha256:ab": 1, "redis-exporter:1": 0} {
		if got := len(knownData(image)); got != want {
			t.Errorf("%s: got %d", image, got)
		}
	}
}

func TestFirstStatus(t *testing.T) {
	if n := firstStatus("Connecting to x\n  HTTP/1.1 303 See Other\n  HTTP/1.1 200 OK\n"); n != 303 {
		t.Errorf("got %d", n)
	}
	if n := firstStatus("wget: can't connect to remote host: Connection refused\n"); n != 0 {
		t.Errorf("got %d", n)
	}
}

func TestLockIsExclusive(t *testing.T) {
	m := &Manager{home: t.TempDir()}
	unlock, err := m.lock(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := m.lock(ctx, "a"); err == nil {
		t.Fatal("locked twice")
	}
	unlock()
	if again, err := m.lock(t.Context(), "a"); err != nil {
		t.Fatal(err)
	} else {
		again()
	}
}

func TestCopyDump(t *testing.T) {
	m := &Manager{home: t.TempDir()}
	s := &state{Name: "a"}
	if err := os.MkdirAll(m.dir(s.Name), 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "x.dump")
	for text, ok := range map[string]bool{"PGDMP rows": true, "": false, "-- PostgreSQL database dump\n": false} {
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		tmp, err := m.copyDump(s, file)
		if !ok {
			if err == nil || !strings.Contains(err.Error(), "pg_dump -Fc") {
				t.Errorf("%q: got %v", text, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(tmp); string(got) != text {
			t.Errorf("copied %q, want %q", got, text)
		}
		if fi, err := os.Stat(tmp); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("others can read the dump: %v %v", fi, err)
		}
	}
	if left, _ := os.ReadDir(m.dir(s.Name)); len(left) != 1 {
		t.Errorf("a refused file leaves something behind: %v", left)
	}
}

func TestBehind(t *testing.T) {
	origin, clone := t.TempDir(), t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		args = append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)
		if _, err := output(t.Context(), dir, "git", args...); err != nil {
			t.Fatal(err)
		}
	}
	git(origin, "init", "-q", "-b", "main")
	git(origin, "commit", "-q", "--allow-empty", "-m", "one")
	git(clone, "clone", "-q", origin, ".")
	git(clone, "branch", "--no-track", "local")
	r := &repo{root: clone}
	if b := r.behind(t.Context(), "main"); b != "" {
		t.Errorf("up to date, got %q", b)
	}
	git(origin, "commit", "-q", "--allow-empty", "-m", "two")
	git(clone, "fetch", "-q")
	if b := r.behind(t.Context(), "main"); !strings.Contains(b, "missing 1 commit") || !strings.HasSuffix(b, "git pull") {
		t.Errorf("checked out: got %q", b)
	}
	git(clone, "checkout", "-q", "local")
	b := r.behind(t.Context(), "main")
	_, fix, _ := strings.Cut(b, "to update it: git ")
	git(clone, strings.Fields(fix)...) // the suggested command must work
	if b := r.behind(t.Context(), "main"); b != "" {
		t.Errorf("after the fix: got %q", b)
	}
	if b := r.behind(t.Context(), "local"); b != "" {
		t.Errorf("no upstream: got %q", b)
	}
}
