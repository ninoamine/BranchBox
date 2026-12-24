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
	m := &Manager{home: filepath.Join(t.TempDir(), "home"), port: 18080, proxy: "branchbox-e2e-proxy", out: &out, log: &log}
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
	must(m.Up(ctx, "e2e-main", false))
	must(m.Up(ctx, "e2e/other", false))
	want("e2e-main", "hello 2")
	want("e2e-other", "bonjour 2")
	want("e2e-nothing", "no running environment")

	// Both databases survive down and up, and the seed does not run twice.
	in("db", "psql", "-U", "postgres", "-c", "INSERT INTO seeded VALUES (3)")
	in("cache", "valkey-cli", "set", "k", "kept")
	must(m.Down(ctx, "e2e-main"))
	want("e2e-main", "no running environment")
	want("e2e-other", "bonjour 2")
	must(m.Up(ctx, "e2e-main", false))
	want("e2e-main", "hello 3")
	if v := in("cache", "valkey-cli", "get", "k"); v != "kept" {
		t.Fatalf("Valkey lost its data: %q", v)
	}
	must(m.Up(ctx, "e2e-main", true))
	want("e2e-main", "hello 2")
	if v := in("cache", "valkey-cli", "get", "k"); v != "" {
		t.Fatalf("--fresh kept Valkey data: %q", v)
	}

	// Uncommitted changes are ignored; a broken migration fails with its log.
	write("migrate.sql", "ALTER TABLE missing ADD COLUMN x int;\n")
	must(m.Up(ctx, "e2e-main", false))
	git("commit", "-qam", "break the migration")
	log.Reset()
	if err := m.Up(ctx, "e2e-main", false); err == nil {
		t.Fatal("a broken migration must fail")
	}
	if !strings.Contains(log.String(), `relation "missing" does not exist`) {
		t.Fatalf("the migration error is not shown:\n%s", log.String())
	}
	out.Reset()
	must(m.List(ctx))
	if !strings.Contains(out.String(), "failed") || !strings.Contains(out.String(), "http://e2e-other.localhost:18080") {
		t.Fatalf("list:\n%s", out.String())
	}

	// The same through a migrate command.
	write(ConfigFile, fixture[ConfigFile]+"migrate: {service: app, command: psql -v ON_ERROR_STOP=1 -f /app/migrate.sql}\n")
	git("commit", "-qam", "migrate command")
	if err := m.Up(ctx, "e2e-main", false); err == nil || !strings.Contains(err.Error(), "migrations failed") {
		t.Fatalf("got %v", err)
	}
	write("migrate.sql", fixture["migrate.sql"])
	git("commit", "-qam", "fix the migration")
	must(m.Up(ctx, "e2e-main", false))
	want("e2e-main", "hello 2")

	// A dump with real rows. The branch keeps its databases until --fresh.
	in("db", "psql", "-U", "postgres", "-c", "CREATE ROLE owner; ALTER TABLE seeded OWNER TO owner; INSERT INTO seeded VALUES (3), (4), (5); UPDATE greeting SET word = 'real'")
	dump, err := exec.Command("docker", "exec", "branchbox-e2e-main-db-1", "pg_dump", "-U", "postgres", "-Fc").Output()
	must(err)
	write("sample.dump", string(dump))
	must(m.LoadData(ctx, "sample.dump"))
	log.Reset()
	must(m.Up(ctx, "e2e/other", false))
	want("e2e-other", "bonjour 2")
	if !strings.Contains(log.String(), "--fresh") {
		t.Fatalf("no hint that the data is not used:\n%s", log.String())
	}
	// Restored first, then migrated; the seed does not run.
	must(m.Up(ctx, "e2e/other", true))
	want("e2e-other", "bonjour 5")
	must(m.Up(ctx, "e2e-main", true))
	want("e2e-main", "real 5")

	// A migration that only breaks on existing rows. The fixed branch goes on
	// with the same database, and the dump is not restored over it.
	write("migrate.sql", fixture["migrate.sql"]+"ALTER TABLE seeded ADD COLUMN x int NOT NULL;\n")
	git("commit", "-qam", "break on real rows")
	log.Reset()
	if err := m.Up(ctx, "e2e-main", true); err == nil || !strings.Contains(log.String(), `column "x" of relation "seeded" contains null values`) {
		t.Fatalf("got %v\n%s", err, log.String())
	}
	in("db", "psql", "-U", "postgres", "-c", "INSERT INTO seeded VALUES (6)")
	write("migrate.sql", fixture["migrate.sql"])
	git("commit", "-qam", "fix it")
	must(m.Up(ctx, "e2e-main", false))
	want("e2e-main", "real 6")

	// A damaged dump fails clearly, and the next up tries again.
	write("bad.dump", string(dump[:len(dump)-200]))
	must(m.LoadData(ctx, "bad.dump"))
	if err := m.Up(ctx, "e2e-main", true); err == nil || !strings.Contains(err.Error(), "branchbox data load") {
		t.Fatalf("got %v", err)
	}
	must(m.LoadData(ctx, "sample.dump"))
	must(m.Up(ctx, "e2e-main", false))
	want("e2e-main", "real 5")
	must(m.RemoveData(ctx))
	must(m.Up(ctx, "e2e-main", true))
	want("e2e-main", "hello 2")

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
