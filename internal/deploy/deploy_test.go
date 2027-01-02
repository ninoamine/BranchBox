package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/repos"
	"github.com/ninoamine/branchbox/internal/store"
)

// engine does what the test tells it to.
type engine struct {
	deploy func(context.Context, box.Deployment, io.Writer) error
	envs   []box.Environment
	down   []box.Environment
	resume []string
}

func (e *engine) Deploy(ctx context.Context, d box.Deployment, w io.Writer) error {
	return e.deploy(ctx, d, w)
}
func (e *engine) Stop(context.Context, string, io.Writer) error   { return nil }
func (e *engine) Delete(context.Context, string, io.Writer) error { return nil }
func (e *engine) Resume(_ context.Context, name string, _ io.Writer) error {
	e.resume = append(e.resume, name)
	return nil
}
func (e *engine) Interrupted(context.Context, string) ([]box.Environment, error) {
	return e.down, nil
}
func (e *engine) Environments(context.Context, string) ([]box.Environment, error) {
	return e.envs, nil
}

func TestJobs(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Nothing answers there: the deployment goes on with what it has.
	if err := db.AddRepo(ctx, &store.Repo{Name: "shop", URL: "http://127.0.0.1:1/shop"}); err != nil {
		t.Fatal(err)
	}
	rs, err := repos.New(ctx, db, nil, filepath.Join(dir, "repos"))
	if err != nil {
		t.Fatal(err)
	}
	background, stop := context.WithCancel(ctx)
	defer stop()
	e := &engine{}
	s, err := New(background, db, rs, e, filepath.Join(dir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	const env = "shop-feature-x"
	deploy := Request{Repo: "shop", Branch: "feature/x", Action: Deploy, From: "shop-main", Fresh: true}
	last := func() *store.Job {
		t.Helper()
		jobs, err := s.Jobs(ctx, env)
		if err != nil || len(jobs) == 0 {
			t.Fatalf("got %v, %v", jobs, err)
		}
		return jobs[0]
	}

	// Its output can be followed while it runs, in whole lines.
	step, wrote := make(chan bool), make(chan bool)
	e.deploy = func(_ context.Context, d box.Deployment, w io.Writer) error {
		if d.Repo != "shop" || d.Branch != "feature/x" || d.From != "shop-main" || !d.Fresh || d.GitDir != rs.Path("shop") {
			t.Errorf("got %+v", d)
		}
		fmt.Fprint(w, "\x1b[32mgreen\x1b[0m\nhalf")
		wrote <- true
		<-step
		fmt.Fprint(w, " line")
		return errors.New("no luck")
	}
	if err := s.Start(ctx, deploy); err != nil {
		t.Fatal(err)
	}
	<-wrote
	var bad repos.Invalid
	if err := s.Start(ctx, Request{Repo: "shop", Branch: "feature/x", Action: Stop}); !errors.As(err, &bad) {
		t.Errorf("a second job for the same branch: %v", err)
	}
	if err := s.RemoveRepo(ctx, "shop"); !errors.As(err, &bad) {
		t.Errorf("removed a repository in use: %v", err)
	}
	first, err := s.Output(ctx, last().ID, -1)
	if err != nil || first.Done || !strings.HasSuffix(first.Text, "\ngreen\n") || !strings.Contains(first.Text, "warning: ") {
		t.Errorf("got %+v, %v", first, err)
	}
	step <- true
	s.Wait()
	rest, err := s.Output(ctx, last().ID, first.Next)
	if err != nil || !rest.Done || rest.Text != "half line\nerror: no luck\n" {
		t.Errorf("got %+v, %v", rest, err)
	}
	if j := last(); j.Status != store.Failed || j.Problem != "no luck" || s.Busy(env) {
		t.Errorf("got %+v", j)
	}

	// Cancelling, and BranchBox stopping, end the work.
	e.deploy = func(ctx context.Context, _ box.Deployment, _ io.Writer) error {
		wrote <- true
		<-ctx.Done()
		return ctx.Err()
	}
	if err := s.Start(ctx, deploy); err != nil {
		t.Fatal(err)
	}
	<-wrote
	s.Cancel(env)
	s.Wait()
	if j := last(); j.Status != store.Cancelled {
		t.Errorf("got %+v", j)
	}

	// No more than two at once.
	for i := range atOnce + 1 {
		if err := s.Start(ctx, Request{Repo: "shop", Branch: fmt.Sprint(i), Action: Deploy}); err != nil {
			t.Fatal(err)
		}
	}
	for range atOnce {
		<-wrote
	}
	select {
	case <-wrote:
		t.Error("too many at once")
	case <-time.After(50 * time.Millisecond):
	}
	for i := range atOnce + 1 {
		s.Cancel(fmt.Sprint("shop-", i))
	}
	go func() { // the third may still get its turn before it is cancelled
		select {
		case <-wrote:
		case <-ctx.Done():
		}
	}()
	s.Wait()

	// Only the last jobs are kept, and none of a deleted branch.
	files := func() int {
		list, _ := filepath.Glob(filepath.Join(dir, "jobs", "*.log"))
		return len(list)
	}
	before := files()
	for range keepJobs + 3 {
		if err := s.Start(ctx, Request{Repo: "shop", Branch: "feature/x", Action: Stop}); err != nil {
			t.Fatal(err)
		}
		s.Wait()
	}
	if jobs, _ := s.Jobs(ctx, env); len(jobs) != keepJobs || files() != before+keepJobs-2 {
		t.Errorf("kept %d jobs and %d files", len(jobs), files())
	}
	if err := db.SetAutoDeploy(ctx, env, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx, Request{Repo: "shop", Branch: "feature/x", Action: Delete}); err != nil {
		t.Fatal(err)
	}
	s.Wait()
	if on, err := db.AutoDeploy(ctx, env); err != nil || on {
		t.Errorf("a new branch of that name would be updated by pushes: %v, %v", on, err)
	}
	if jobs, _ := s.Jobs(ctx, env); len(jobs) != 0 {
		t.Errorf("kept %v", jobs)
	}

	e.down = []box.Environment{{Name: env, Branch: "feature/x"}}
	if err := s.ResumeAll(ctx); err != nil {
		t.Fatal(err)
	}
	s.Wait()
	if j := last(); len(e.resume) != 1 || e.resume[0] != env || j.Action != Resume || j.Cause != Restarted || j.Status != store.Succeeded {
		t.Errorf("resumed %v: %+v", e.resume, j)
	}

	e.envs = []box.Environment{{Name: env}}
	if err := s.RemoveRepo(ctx, "shop"); !errors.As(err, &bad) {
		t.Errorf("removed a repository with a deployed branch: %v", err)
	}
	e.envs = nil
	if err := s.RemoveRepo(ctx, "shop"); err != nil || files() != 0 {
		t.Errorf("got %v, %d files left", err, files())
	}

	// A job that was running when BranchBox was killed.
	id, err := db.StartJob(ctx, "shop", env, Deploy, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(ctx, db, rs, e, dir); err != nil {
		t.Fatal(err)
	}
	if j, err := db.Job(ctx, id); err != nil || j.Status != store.Failed || j.Finished.IsZero() {
		t.Errorf("got %+v, %v", j, err)
	}
}
