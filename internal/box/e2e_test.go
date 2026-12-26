package box

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A small app with PostgreSQL and Valkey. It answers with the greeting from
// its database, the number of rows, and a counter kept in Valkey.
var fixture = map[string]string{
	"docker-compose.yml": `services:
  app:
    build: .
    container_name: fixed-name
    ports: ["8080:8080"]
    environment: {PGHOST: db, PGUSER: postgres, PGPASSWORD: "${PASSWORD:?}"}
    depends_on: {db: {condition: service_healthy}}
  db:
    image: postgres:18-alpine
    environment: {POSTGRES_PASSWORD: "${PASSWORD:?}"}
    healthcheck: {test: pg_isready -U postgres -h 127.0.0.1, interval: 1s, retries: 30}
  cache:
    image: valkey/valkey:9-alpine
    command: valkey-server --save 1 1
`,
	"Dockerfile": "FROM postgres:18-alpine\nCOPY . /app\nENTRYPOINT [\"sh\", \"/app/start.sh\"]\n",
	"start.sh": `set -e
psql -v ON_ERROR_STOP=1 -f /app/migrate.sql
exec nc -lk -p 8080 -e sh /app/page.sh
`,
	"page.sh": `while read -r l && [ "$l" != "$(printf '\r')" ]; do :; done
printf 'HTTP/1.0 200 OK\r\n\r\n'
psql -At -c "select word || ' ' || (select count(*) from seeded) from greeting"
`,
	"migrate.sql": `CREATE TABLE IF NOT EXISTS greeting (word text);
CREATE TABLE IF NOT EXISTS seeded (n int);
INSERT INTO greeting SELECT 'hello' WHERE NOT EXISTS (SELECT 1 FROM greeting);
`,
	"seed.sql":   "INSERT INTO seeded VALUES (1), (2);\n",
	".gitignore": ".env\n",
	ConfigFile: `web: {service: app, port: 8080}
databases: [db, cache]
seed: {service: db, command: psql -U postgres -v ON_ERROR_STOP=1, file: seed.sql}
timeout: 60s
`,
}

func TestEndToEnd(t *testing.T) {
	if os.Getenv("BRANCHBOX_E2E") == "" {
		t.Skip("set BRANCHBOX_E2E=1 to run against Docker")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	git := func(args ...string) {
		t.Helper()
		args = append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "e2e-main")
	for n, text := range fixture {
		write(n, text)
	}
	write(".env", "PASSWORD='pa$word'\n")
	git("add", ".")
	git("commit", "-qm", "app")
	git("checkout", "-qb", "e2e/other")
	write("migrate.sql", fixture["migrate.sql"]+"UPDATE greeting SET word = 'bonjour';\n")
	git("commit", "-qam", "change the greeting")
	git("checkout", "-q", "e2e-main")

	var out, log bytes.Buffer
	m := &Manager{home: filepath.Join(t.TempDir(), "home"), port: 18080, proxy: "branchbox-e2e-proxy", prefix: cliPrefix, out: &out, log: &log}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%v\n%s", err, log.String())
		}
	}
	get := func(name string) string {
		t.Helper()
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/", m.port), nil)
		req.Host = name + ".localhost"
		res, err := http.DefaultClient.Do(req)
		must(err)
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return strings.TrimSpace(string(b))
	}
	want := func(name, text string) {
		t.Helper()
		if got := get(name); !strings.Contains(got, text) {
			t.Fatalf("%s: got %q, want %q", name, got, text)
		}
	}
	in := func(service string, args ...string) string {
		t.Helper()
		s, err := docker(ctx, append([]string{"exec", "branchbox-e2e-main-" + service + "-1"}, args...)...)
		must(err)
		return s
	}
	t.Cleanup(func() {
		for _, b := range []string{"e2e-main", "e2e/other"} {
			_ = m.Delete(context.Background(), b) // already gone when the test passes
		}
	})

	anonymous := func() string {
		t.Helper()
		v, err := docker(ctx, "volume", "ls", "-q", "--filter", "label=com.docker.volume.anonymous")
		must(err)
		return v
	}
	before := anonymous()

	// Two branches side by side, each with its own data.
	must(m.Up(ctx, "e2e-main", UpOptions{}))
	must(m.Up(ctx, "e2e/other", UpOptions{}))
	want("e2e-main", "hello 2")
	want("e2e-other", "bonjour 2")
	want("e2e-nothing", "no running environment")

	// Logs and commands reach the right branch and service.
	logs := func(branch string, o LogsOptions) string {
		t.Helper()
		out.Reset()
		must(m.Logs(ctx, branch, o))
		return out.String()
	}
	if l := logs("e2e-main", LogsOptions{}); !strings.Contains(l, "CREATE TABLE") || !strings.Contains(l, "ready to accept connections") {
		t.Fatalf("logs of all services:\n%s", l)
	}
	if l := logs("e2e/other", LogsOptions{Service: "app"}); !strings.Contains(l, "UPDATE 1") || strings.Contains(l, "ready to accept connections") {
		t.Fatalf("logs of the app:\n%s", l)
	}
	if l := logs("e2e/other", LogsOptions{Service: "db", Tail: "1"}); strings.Count(l, "\n") != 1 {
		t.Fatalf("logs with a tail of 1:\n%s", l)
	}
	if err := m.Logs(ctx, "e2e-main", LogsOptions{Service: "web"}); err == nil || !strings.Contains(err.Error(), "only for: app, cache, db") {
		t.Fatalf("got %v", err)
	}
	followed, cancel := context.WithTimeout(ctx, 3*time.Second)
	must(m.Logs(followed, "e2e-main", LogsOptions{Follow: true}))
	if followed.Err() == nil {
		t.Fatal("logs stopped following")
	}
	cancel()
	out.Reset()
	must(m.Exec(ctx, "e2e/other", "db", strings.NewReader("select word from greeting"), "psql", "-U", "postgres", "-At"))
	if out.String() != "bonjour\n" {
		t.Fatalf("exec: %q", out.String())
	}
	if err := m.Exec(ctx, "e2e-main", "db", nil, "sh", "-c", "exit 7"); err != (ExitError{7}) {
		t.Fatalf("got %v", err)
	}

	// Both databases survive down and up, and the seed does not run twice.
	in("db", "psql", "-U", "postgres", "-c", "INSERT INTO seeded VALUES (3)")
	in("cache", "valkey-cli", "set", "k", "kept")
	must(m.Down(ctx, "e2e-main"))
	want("e2e-main", "no running environment")
	want("e2e-other", "bonjour 2")
	if err := m.Logs(ctx, "e2e-main", LogsOptions{}); err == nil || !strings.Contains(err.Error(), "branchbox up e2e-main") {
		t.Fatalf("got %v", err)
	}
	must(m.Up(ctx, "e2e-main", UpOptions{}))
	want("e2e-main", "hello 3")
	if v := in("cache", "valkey-cli", "get", "k"); v != "kept" {
		t.Fatalf("Valkey lost its data: %q", v)
	}
	must(m.Up(ctx, "e2e-main", UpOptions{Fresh: true}))
	want("e2e-main", "hello 2")
	if v := in("cache", "valkey-cli", "get", "k"); v != "" {
		t.Fatalf("--fresh kept Valkey data: %q", v)
	}

	// Uncommitted changes are ignored; a broken migration fails with its log.
	write("migrate.sql", "ALTER TABLE missing ADD COLUMN x int;\n")
	must(m.Up(ctx, "e2e-main", UpOptions{}))
	git("commit", "-qam", "break the migration")
	log.Reset()
	if err := m.Up(ctx, "e2e-main", UpOptions{}); err == nil {
		t.Fatal("a broken migration must fail")
	}
	if !strings.Contains(log.String(), `relation "missing" does not exist`) {
		t.Fatalf("the migration error is not shown:\n%s", log.String())
	}
	if l := logs("e2e-main", LogsOptions{Service: "app"}); !strings.Contains(l, `relation "missing" does not exist`) {
		t.Fatalf("logs of a stopped app:\n%s", l)
	}
	if err := m.Exec(ctx, "e2e-main", "app", nil, "true"); err == nil || !strings.Contains(err.Error(), "branchbox logs e2e-main app") {
		t.Fatalf("got %v", err)
	}
	out.Reset()
	must(m.List(ctx))
	if !strings.Contains(out.String(), "failed") || !strings.Contains(out.String(), "http://e2e-other.localhost:18080") {
		t.Fatalf("list:\n%s", out.String())
	}

	// The same through a migrate command.
	write(ConfigFile, fixture[ConfigFile]+"migrate: {service: app, command: psql -v ON_ERROR_STOP=1 -f /app/migrate.sql}\n")
	git("commit", "-qam", "migrate command")
	if err := m.Up(ctx, "e2e-main", UpOptions{}); err == nil || !strings.Contains(err.Error(), "migrations failed") {
		t.Fatalf("got %v", err)
	}
	write("migrate.sql", fixture["migrate.sql"])
	git("commit", "-qam", "fix the migration")
	must(m.Up(ctx, "e2e-main", UpOptions{}))
	want("e2e-main", "hello 2")

	// Two dumps with real rows, a different one for each branch.
	dump := func(file, sql string) string {
		t.Helper()
		in("db", "psql", "-U", "postgres", "-c", sql)
		raw, err := exec.Command("docker", "exec", "branchbox-e2e-main-db-1", "pg_dump", "-U", "postgres", "-Fc").Output()
		must(err)
		write(file, string(raw))
		return string(raw)
	}
	dump("three.dump", "CREATE ROLE owner; ALTER TABLE seeded OWNER TO owner; INSERT INTO seeded VALUES (3); UPDATE greeting SET word = 'real'")
	five := dump("five.dump", "INSERT INTO seeded VALUES (4), (5)")

	// A branch that has databases keeps them unless --fresh is given too.
	if err := m.Up(ctx, "e2e/other", UpOptions{Data: "five.dump"}); err == nil || !strings.Contains(err.Error(), "--fresh") {
		t.Fatalf("got %v", err)
	}
	if err := m.Up(ctx, "e2e/other", UpOptions{Fresh: true, Data: "seed.sql"}); err == nil || !strings.Contains(err.Error(), "pg_dump -Fc") {
		t.Fatalf("got %v", err)
	}
	want("e2e-other", "bonjour 2")
	// Restored first, then migrated; the seed does not run.
	must(m.Up(ctx, "e2e/other", UpOptions{Fresh: true, Data: "five.dump"}))
	want("e2e-other", "bonjour 5")
	must(m.Delete(ctx, "e2e-main"))
	must(m.Up(ctx, "e2e-main", UpOptions{Data: "three.dump"})) // a new branch
	want("e2e-main", "real 3")

	// A migration that only breaks on existing rows, tried on the dump that the
	// branch already has. The fixed branch goes on with the same database.
	must(os.Remove(filepath.Join(dir, "three.dump")))
	write("migrate.sql", fixture["migrate.sql"]+"ALTER TABLE seeded ADD COLUMN x int NOT NULL;\n")
	git("commit", "-qam", "break on real rows")
	log.Reset()
	if err := m.Up(ctx, "e2e-main", UpOptions{Fresh: true}); err == nil || !strings.Contains(log.String(), `column "x" of relation "seeded" contains null values`) {
		t.Fatalf("got %v\n%s", err, log.String())
	}
	in("db", "psql", "-U", "postgres", "-c", "INSERT INTO seeded VALUES (6)")
	write("migrate.sql", fixture["migrate.sql"])
	git("commit", "-qam", "fix it")
	must(m.Up(ctx, "e2e-main", UpOptions{}))
	want("e2e-main", "real 4")

	// A damaged dump fails clearly, and another one can follow without --fresh.
	write("bad.dump", five[:len(five)-200])
	if err := m.Up(ctx, "e2e-main", UpOptions{Fresh: true, Data: "bad.dump"}); err == nil || !strings.Contains(err.Error(), "could not load bad.dump") {
		t.Fatalf("got %v", err)
	}
	must(m.Up(ctx, "e2e-main", UpOptions{Data: "five.dump"}))
	want("e2e-main", "real 5")

	// The same without a dump file: straight from a running branch, which stays
	// as it is.
	in("db", "psql", "-U", "postgres", "-c", "INSERT INTO seeded VALUES (6), (7)")
	refused := func(branch string, o UpOptions, text string) {
		t.Helper()
		if err := m.Up(ctx, branch, o); err == nil || !strings.Contains(err.Error(), text) {
			t.Fatalf("got %v, want %q", err, text)
		}
	}
	refused("e2e/other", UpOptions{From: "e2e-main"}, "--from e2e-main --fresh")
	refused("e2e/other", UpOptions{From: "e2e/other", Fresh: true}, "another branch")
	refused("e2e/other", UpOptions{From: "missing", Fresh: true}, "no environment")
	refused("e2e/other", UpOptions{From: "e2e-main", Data: "five.dump"}, "not both")
	want("e2e-other", "bonjour 5")
	must(m.Up(ctx, "e2e/other", UpOptions{From: "e2e-main", Fresh: true}))
	want("e2e-other", "bonjour 7")
	want("e2e-main", "real 7")
	must(m.Delete(ctx, "e2e/other"))
	must(m.Up(ctx, "e2e/other", UpOptions{From: "e2e-main"})) // a new branch
	want("e2e-other", "bonjour 7")

	// --fresh loads the copy it has, even when the other branch is down.
	must(m.Down(ctx, "e2e-main"))
	refused("e2e/other", UpOptions{From: "e2e-main", Fresh: true}, "branchbox up e2e-main")
	want("e2e-other", "bonjour 7")
	must(m.Up(ctx, "e2e/other", UpOptions{Fresh: true}))
	want("e2e-other", "bonjour 7")

	// Nothing is left behind.
	must(m.Delete(ctx, "e2e-main"))
	must(m.Delete(ctx, "e2e/other"))
	for _, args := range [][]string{
		{"ps", "-aq", "--filter", "name=branchbox-e2e"},
		{"volume", "ls", "-q", "--filter", "name=branchbox-e2e"},
		{"network", "ls", "-q", "--filter", "name=branchbox-e2e"},
		{"images", "-q", "--filter", "reference=branchbox-e2e*"},
	} {
		left, err := lines(ctx, args...)
		must(err)
		if len(left) > 0 {
			t.Errorf("docker %v still lists %v", args, left)
		}
	}
	if after := anonymous(); after != before {
		t.Errorf("anonymous volumes left:\n%s", after)
	}
	if left, _ := os.ReadDir(filepath.Join(m.home, "envs")); len(left) > 0 {
		t.Errorf("files left: %v", left)
	}
}
