package box

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestGateway(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "/elsewhere", http.StatusSeeOther)
			return
		}
		_, _ = io.WriteString(w, strings.Join([]string{r.Host, r.URL.RequestURI(), r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-For")}, " "))
	}))
	defer app.Close()
	g := newGateway(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "the UI") }), 8090)
	addr := app.Listener.Addr().(interface{ String() string }).String()
	host, port, _ := strings.Cut(addr, ":")
	up := route{name: "shop-main", container: host}
	for _, c := range port {
		up.port = up.port*10 + int(c-'0')
	}
	g.set([]route{up, {name: "gone", container: "127.0.0.1", port: 1}})

	get := func(host string) (int, string) {
		r := httptest.NewRequest("GET", "/a%2Fb?x=1;y", nil)
		r.Host = host
		r.Header.Set("X-Forwarded-For", "forged")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	for host, want := range map[string]string{
		"localhost:8090":           "the UI",
		"127.0.0.1:8090":           "the UI",
		"Shop-Main.localhost:8090": "Shop-Main.localhost:8090 /a%2Fb?x=1;y Shop-Main.localhost:8090 192.0.2.1",
	} {
		if code, body := get(host); code != 200 || body != want {
			t.Errorf("%s: got %d %q, want %q", host, code, body, want)
		}
	}
	for host, want := range map[string]int{
		"gone.localhost":       502,
		"other.localhost":      404,
		"evil.example":         404, // a name that somebody pointed at 127.0.0.1
		"localhost.evil.com":   404,
		"shop-main.localhost.": 404,
	} {
		if code, body := get(host); code != want || strings.Contains(body, "the UI") {
			t.Errorf("%s: got %d %q, want %d", host, code, body, want)
		}
	}
	if n := g.probe(t.Context(), up, "/moved"); n != http.StatusSeeOther {
		t.Errorf("probe: got %d", n)
	}
	if n := g.probe(t.Context(), route{container: "127.0.0.1", port: 1}, "/"); n != 0 {
		t.Errorf("probe of nothing: got %d", n)
	}
}

func TestEnvName(t *testing.T) {
	if n := (&repo{}).envName("feature/x"); n != "feature-x" {
		t.Errorf("got %q", n)
	}
	if n := (&repo{name: "Shop"}).envName("feature/x"); n != "shop-feature-x" {
		t.Errorf("got %q", n)
	}
	if (&state{Name: "a"}).project() != "branchbox-a" {
		t.Error("environments from before there was a prefix must keep their project")
	}
}

func TestUseHostPaths(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "envs", "x", "src")
	if err := os.MkdirAll(filepath.Join(src, "conf"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	try := func(d *mount, source string) (object, string, error) {
		t.Helper()
		f, err := parseCompose("p", []byte(`{"services":{"app":{"volumes":[{"type":"bind","source":"`+source+`","target":"/c","read_only":true}]}}}`))
		if err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer
		m := &Manager{home: home, data: d, log: &log}
		err = m.useHostPaths(f, src)
		return f.mounts("app")[0], log.String(), err
	}

	got, _, err := try(&mount{volume: "v"}, src+"/conf")
	if err != nil || got["type"] != "volume" || got["read_only"] != true || got["volume"].(object)["subpath"] != "envs/x/src/conf" {
		t.Errorf("volume: %v %v", got, err)
	}
	got, _, err = try(&mount{folder: "/on/host"}, src+"/conf")
	if err != nil || got["type"] != "bind" || got["source"] != "/on/host/envs/x/src/conf" {
		t.Errorf("folder: %v %v", got, err)
	}
	if _, _, err = try(&mount{volume: "v"}, src+"/new/folder"); err != nil {
		t.Error(err)
	}
	if fi, err := os.Stat(src + "/new/folder"); err != nil || !fi.IsDir() {
		t.Errorf("a missing folder is not created: %v", err)
	}
	if _, _, err = try(&mount{volume: "v"}, src+"/link/ssh"); err == nil {
		t.Error("followed a link out of the checkout")
	}
	got, log, err := try(&mount{volume: "v"}, "/home/me/.kube")
	if err != nil || got["source"] != "/home/me/.kube" || !strings.Contains(log, "warning") {
		t.Errorf("elsewhere: %v %q %v", got, log, err)
	}
}

// TestServerEndToEnd runs TestInsideContainer the way the server runs: in a
// container that controls Docker and keeps its data in a volume.
func TestServerEndToEnd(t *testing.T) {
	if os.Getenv("BRANCHBOX_E2E") == "" {
		t.Skip("set BRANCHBOX_E2E=1 to run against Docker")
	}
	const name = "branchboxd-e2e"
	bin := filepath.Join(t.TempDir(), "box.test")
	build := exec.Command("go", "test", "-c", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	clean := func() {
		for _, args := range [][]string{{"rm", "-f", name}, {"volume", "rm", name}, {"network", "rm", name}} {
			_ = exec.Command("docker", args...).Run() // most are gone already
		}
	}
	clean()
	defer clean()
	for _, args := range [][]string{
		{"volume", "create", name},
		{"network", "create", name},
		{"create", "--name", name, "--network", name, "-v", name + ":/data", "-v", "/var/run/docker.sock:/var/run/docker.sock",
			"-e", "BRANCHBOX_HOME=/data", "-e", "BRANCHBOX_INSIDE=1", "--entrypoint", "/box.test", "docker:29-cli",
			"-test.v", "-test.run", "^TestInsideContainer$"},
		{"cp", bin, name + ":/box.test"},
		{"start", "-a", name},
	} {
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("docker %s: %v\n%s", args[0], err, out)
		}
	}
}

func TestInsideContainer(t *testing.T) {
	if os.Getenv("BRANCHBOX_INSIDE") == "" {
		t.Skip("started by TestServerEndToEnd")
	}
	dir, ctx := t.TempDir(), t.Context()
	for n, text := range map[string]string{
		"compose.yml": `services:
  web:
    build: .
    volumes: ["./site:/usr/share/nginx/html:ro", "./uploads:/uploads", "~/.kube:/kube"]
    environment: {GREETING: "${GREETING:?}", PORT: "${BRANCHBOX_PORT:-none}"}
    secrets: [key]
    configs: [{source: extra, target: /etc/extra}]
secrets: {key: {file: ./key.txt}}
configs: {extra: {file: ./extra.txt}}
`,
		"Dockerfile":      "FROM nginx:stable-alpine-slim\n",
		"site/index.html": "from the repository",
		"key.txt":         "a secret",
		"extra.txt":       "a config",
		ConfigFile:        "web: {service: web, port: 80, health: /}\ntimeout: 30s\n",
	} {
		file := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"commit", "-qm", "site"}} {
		if _, err := output(ctx, dir, "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...); err != nil {
			t.Fatal(err)
		}
	}

	var log bytes.Buffer
	s, err := NewServer(ctx, &log, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range s.Checks(ctx) {
		if !c.OK {
			t.Errorf("%s: %s", c.Name, c.Detail)
		}
	}
	bare := t.TempDir()
	if _, err := output(ctx, "", "git", "clone", "-q", "--bare", dir, bare); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Delete(ctx, "e2e-main", &log); err != nil {
			t.Error(err)
		}
		left, err := lines(ctx, "ps", "-aq", "--filter", "label="+projectLabel+"=branchboxd-e2e-main")
		if err != nil || len(left) > 0 {
			t.Errorf("left behind: %v %v", left, err)
		}
	}()
	d := Deployment{Repo: "e2e", GitDir: bare, Branch: "main"}
	if err := s.Deploy(ctx, d, &log); err == nil || !strings.Contains(err.Error(), "GREETING") || !strings.Contains(err.Error(), "settings of the repository") {
		t.Fatalf("a missing setting: %v", err)
	}
	d.Env = "GREETING='hi there'\n"
	if err := s.Deploy(ctx, d, &log); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	get := func(s *Server) string {
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "e2e-main.localhost:8090"
		w := httptest.NewRecorder()
		s.Gateway.ServeHTTP(w, req)
		return w.Body.String()
	}
	if got := get(s); got != "from the repository" {
		t.Errorf("got %q", got)
	}
	in := func(args ...string) string {
		t.Helper()
		out, err := docker(ctx, append([]string{"exec", "branchboxd-e2e-main-web-1"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	term, err := s.Terminal(ctx, "e2e-main", "web", 100, 30)
	if err != nil {
		t.Fatal(err)
	}
	if err := term.Resize(90, 20); err != nil {
		t.Error(err)
	}
	if _, err := term.WriteString("sleep 4321 & stty size; echo $((40+2))\n"); err != nil {
		t.Error(err)
	}
	shown, buf := "", make([]byte, 1024)
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(shown, "20 90\r\n42") && time.Now().Before(deadline); {
		n, err := term.Read(buf)
		if shown += string(buf[:n]); err != nil {
			break
		}
	}
	if !strings.Contains(shown, "20 90\r\n42") {
		t.Errorf("terminal shows %q", shown)
	}
	if got := in("ps"); !strings.Contains(got, "sleep 4321") {
		t.Errorf("got %q", got)
	}
	_ = term.Close()
	s.WaitTerminals()
	time.Sleep(200 * time.Millisecond) // for the signal to arrive
	if got := in("ps"); strings.Contains(got, "sleep 4321") {
		t.Errorf("left running: %q", got)
	}
	if got := in("printenv", "GREETING", "PORT"); got != "hi there\nnone" { // not the server's own
		t.Errorf("got %q", got)
	}
	if got := in("cat", "/run/secrets/key", "/etc/extra"); got != "a secreta config" {
		t.Errorf("got %q", got)
	}
	if got := in("ls", "/kube"); got != "" { // the home folder is the branch's own
		t.Errorf("got %q", got)
	}
	in("touch", "/uploads/new")
	if _, err := os.Stat(filepath.Join(s.dir("e2e-main"), "src", "uploads", "new")); err != nil {
		t.Error(err)
	}

	list, err := s.Environments(ctx, bare)
	if err != nil || len(list) != 1 || list[0].Status != "running" || list[0].Branch != "main" || !slices.Equal(list[0].Services, []string{"web"}) {
		t.Errorf("got %+v, %v", list, err)
	}
	if text, err := s.Tail(ctx, "e2e-main", "web", 50); err != nil || !strings.Contains(text, "GET /") {
		t.Errorf("logs: got %q, %v", text, err)
	}

	// A replaced server finds the branches that are running.
	if _, err := docker(ctx, "network", "disconnect", "branchboxd-e2e-main_default", s.proxy); err != nil {
		t.Fatal(err)
	}
	again, err := NewServer(ctx, &log, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if got := get(again); got != "from the repository" {
		t.Errorf("after a restart: got %q", got)
	}
	interrupted := func() int {
		t.Helper()
		list, err := again.Interrupted(ctx, bare)
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	if n := interrupted(); n != 0 {
		t.Errorf("%d interrupted while it is running", n)
	}
	id := in("hostname")
	if _, err := docker(ctx, "stop", "branchboxd-e2e-main-web-1"); err != nil {
		t.Fatal(err)
	}
	if n := interrupted(); n != 1 {
		t.Errorf("got %d interrupted, want 1", n)
	}
	if err := again.Resume(ctx, "e2e-main", &log); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if got := get(again); got != "from the repository" || in("hostname") != id {
		t.Errorf("after resuming: got %q from %s, before %s", got, in("hostname"), id)
	}
	if err := again.Stop(ctx, "e2e-main", &log); err != nil {
		t.Error(err)
	}
	if list, err := again.Environments(ctx, ""); err != nil || len(list) != 1 || list[0].Status != "stopped" {
		t.Errorf("got %+v, %v", list, err)
	}
	if n := interrupted(); n != 0 {
		t.Errorf("%d interrupted after it was stopped", n)
	}
	if strings.Contains(log.String(), "branchbox up") {
		t.Errorf("the page has no commands:\n%s", log.String())
	}
}
