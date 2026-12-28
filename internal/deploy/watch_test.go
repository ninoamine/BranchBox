package deploy

import (
	"context"
	"io"
	"net/http/cgi"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/repos"
	"github.com/ninoamine/branchbox/internal/store"
)

func TestFollow(t *testing.T) {
	ctx, dir, work := t.Context(), t.TempDir(), t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "user.name=Ann", "-c", "user.email=a@example.com"}, args...)...)
		c.Dir = work
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	push := func(branch string) string {
		run("checkout", "-qB", branch)
		run("commit", "-q", "--allow-empty", "-m", "to "+branch)
		return run("rev-parse", "HEAD")
	}
	run("init", "-q", "-b", "main")
	first := push("main")
	exe, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	host := httptest.NewServer(&cgi.Handler{Path: exe, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + work, "GIT_HTTP_EXPORT_ALL=1"}})
	defer host.Close()
	db, err := store.Open(ctx, filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.AddRepo(ctx, &store.Repo{Name: "shop", URL: host.URL + "/.git"}); err != nil {
		t.Fatal(err)
	}
	rs, err := repos.New(ctx, db, nil, filepath.Join(dir, "repos"))
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{deploy: func(context.Context, box.Deployment, io.Writer) error { return nil }}
	s, err := New(ctx, db, rs, e, filepath.Join(dir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	seen := &attempts{last: map[string]string{}}
	// started runs one check and tells what it began for main.
	started := func(env box.Environment) string {
		t.Helper()
		env.Name, env.Branch = "shop-main", "main"
		e.envs = []box.Environment{env}
		before, err := s.Jobs(ctx, env.Name)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.follow(ctx, "shop", seen); err != nil {
			t.Fatal(err)
		}
		s.Wait()
		after, err := s.Jobs(ctx, env.Name)
		if err != nil {
			t.Fatal(err)
		}
		if len(after) == len(before) {
			return ""
		}
		return after[0].Action + " " + after[0].Cause
	}
	expect := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: started %q, want %q", what, got, want)
		}
	}

	running := box.Environment{Commit: first, Status: "running"}
	expect("nothing new", started(running), "")
	push("other")
	expect("another branch", started(running), "")
	push("main")
	expect("a push to a branch that was not chosen", started(running), "")
	if err := db.SetAutoDeploy(ctx, "shop-main", true); err != nil {
		t.Fatal(err)
	}
	expect("a push", started(running), "deploy push")
	expect("the same push again", started(running), "")
	push("main")
	expect("stopped by the user, or done", started(box.Environment{Commit: first, Status: "stopped"}), "")
	id, err := db.StartJob(ctx, "shop", "shop-main", Deploy, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishJob(ctx, id, store.Failed, "a setting was missing"); err != nil {
		t.Fatal(err)
	}
	expect("after a failure", started(box.Environment{Commit: first, Status: "stopped"}), "deploy push")

	run("checkout", "-q", "other")
	run("branch", "-D", "main")
	expect("deleted", started(running), "stop gone")
	expect("deleted and stopped", started(box.Environment{Status: "stopped"}), "")

	// The loop does the same until it is stopped.
	push("main")
	e.envs = []box.Environment{{Name: "shop-main", Branch: "main", Status: "running", Commit: first}}
	loop, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.Watch(loop, 10*time.Millisecond) }()
	for range 500 {
		if jobs, _ := s.Jobs(ctx, "shop-main"); len(jobs) > 0 && jobs[0].Action == Deploy && jobs[0].Status == store.Succeeded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-done
	s.Wait()
	if jobs, _ := s.Jobs(ctx, "shop-main"); jobs[0].Action != Deploy || jobs[0].Cause != Pushed || jobs[1].Action != Stop {
		t.Errorf("got %+v, %+v", jobs[0], jobs[1])
	}
}
