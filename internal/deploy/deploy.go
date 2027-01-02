// Package deploy runs what the page asks for in the background, one job at a
// time for each environment, and keeps what the jobs print.
package deploy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/repos"
	"github.com/ninoamine/branchbox/internal/store"
)

// The actions of a job.
const (
	Deploy = "deploy"
	Stop   = "stop"
	Delete = "delete"
	Resume = "resume" // start the containers as they were
)

const (
	atOnce   = 2       // builds take all the processors they can get
	keepJobs = 10      // of each environment
	maxRead  = 1 << 18 // bytes of output returned at once
)

// Engine is the part of box.Server that jobs use.
type Engine interface {
	Deploy(context.Context, box.Deployment, io.Writer) error
	Stop(ctx context.Context, name string, w io.Writer) error
	Delete(ctx context.Context, name string, w io.Writer) error
	Resume(ctx context.Context, name string, w io.Writer) error
	Environments(ctx context.Context, gitDir string) ([]box.Environment, error)
	Interrupted(ctx context.Context, gitDir string) ([]box.Environment, error)
}

// Service is safe for concurrent use.
type Service struct {
	ctx    context.Context // ends the jobs
	store  *store.Store
	repos  *repos.Service
	engine Engine
	dir    string // of the output, and of dumps that wait for their job
	slots  chan struct{}

	mu      sync.Mutex
	running map[string]context.CancelFunc // by environment
	wg      sync.WaitGroup
}

// New keeps the output of the jobs in dir. Jobs are cancelled when ctx ends.
func New(ctx context.Context, s *store.Store, r *repos.Service, e Engine, dir string) (*Service, error) {
	uploads := filepath.Join(dir, "uploads")
	// Whatever is left there belonged to a job that was interrupted.
	if err := errors.Join(os.RemoveAll(uploads), os.MkdirAll(uploads, 0o700)); err != nil {
		return nil, err
	}
	return &Service{ctx: ctx, store: s, repos: r, engine: e, dir: dir, slots: make(chan struct{}, atOnce),
		running: map[string]context.CancelFunc{}}, s.InterruptJobs(ctx)
}

// Wait returns once no job is running.
func (s *Service) Wait() { s.wg.Wait() }

// Request asks for a job.
type Request struct {
	Repo, Branch, Action string
	// For a deployment: the environment whose data is copied, and whether to
	// replace the databases that the branch has.
	From  string
	Fresh bool
	Data  string // or a dump from SaveDump, which is deleted after the job
	Cause string // see store.Job
}

// SaveDump keeps an uploaded PostgreSQL dump for a Request. The branch remembers
// its data by the name of the file.
func (s *Service) SaveDump(name string, r io.Reader) (path string, err error) {
	name = filepath.Base(control.ReplaceAllString(name, ""))
	if len(name) > 200 || name == "." || name == ".." || name == "/" {
		name = "my.dump"
	}
	in := bufio.NewReader(r)
	if err := box.CheckDump(in, name); err != nil {
		return "", repos.Invalid{Msg: err.Error()}
	}
	dir, err := os.MkdirTemp(filepath.Join(s.dir, "uploads"), "")
	if err != nil {
		return "", err
	}
	path = filepath.Join(dir, name)
	defer func() {
		if err != nil {
			s.DropDump(path)
		}
	}()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, in)
	return path, errors.Join(err, f.Close())
}

// DropDump deletes a dump from SaveDump that no job will use.
func (s *Service) DropDump(path string) {
	if path == "" {
		return
	}
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		log.Printf("remove an uploaded dump: %v", err)
	}
}

// Start begins a job in the background, and takes over the dump of the request.
func (s *Service) Start(ctx context.Context, q Request) (err error) {
	defer func() {
		if err != nil {
			s.DropDump(q.Data)
		}
	}()
	if _, err := s.repos.Get(ctx, q.Repo); err != nil {
		return err
	}
	env := box.EnvName(q.Repo, q.Branch)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[env] != nil {
		return repos.Invalid{Msg: "BranchBox is still working on this branch. Wait for it, or cancel it first."}
	}
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	id, err := s.store.StartJob(ctx, q.Repo, env, q.Action, q.Cause)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(s.file(id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return errors.Join(err, s.store.FinishJob(ctx, id, store.Failed, "BranchBox could not write to its disk."))
	}
	job, cancel := context.WithCancel(s.ctx)
	s.running[env] = cancel
	s.wg.Go(func() {
		defer cancel()
		err := s.run(job, env, q, out)
		s.DropDump(q.Data)
		s.finish(job, env, id, q, err, out)
		s.mu.Lock()
		delete(s.running, env)
		s.mu.Unlock()
	})
	return nil
}

func (s *Service) run(ctx context.Context, env string, q Request, out io.Writer) error {
	switch q.Action {
	case Stop:
		return s.engine.Stop(ctx, env, out)
	case Delete:
		return s.engine.Delete(ctx, env, out)
	case Deploy, Resume:
	default:
		return fmt.Errorf("unknown action %q", q.Action)
	}
	select {
	case s.slots <- struct{}{}:
	default:
		fmt.Fprintln(out, "Waiting for other deployments to finish")
		select {
		case s.slots <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() { <-s.slots }()
	if q.Action == Resume {
		return s.engine.Resume(ctx, env, out)
	}
	fmt.Fprintln(out, "Getting the latest commits")
	if err := s.repos.Update(ctx, q.Repo); ctx.Err() != nil {
		return ctx.Err()
	} else if err != nil {
		fmt.Fprintf(out, "warning: %v\nGoing on with what was downloaded before\n", err)
	}
	settings, err := s.repos.EnvFile(ctx, q.Repo, q.Branch)
	if err != nil {
		return err
	}
	return s.engine.Deploy(ctx, box.Deployment{Repo: q.Repo, GitDir: s.repos.Path(q.Repo), Branch: q.Branch,
		Env: settings, From: q.From, Data: q.Data, Fresh: q.Fresh}, out)
}

// finish records the outcome, also when BranchBox itself is stopping.
func (s *Service) finish(job context.Context, env string, id int64, q Request, err error, out *os.File) {
	ctx := context.WithoutCancel(s.ctx)
	status, problem := store.Succeeded, ""
	switch {
	case err == nil:
	case s.ctx.Err() != nil:
		status, problem = store.Failed, "BranchBox was stopped in the meantime."
	case job.Err() != nil:
		status = store.Cancelled
	default:
		status, problem = store.Failed, err.Error()
		fmt.Fprintf(out, "\nerror: %s\n", problem)
	}
	if err := out.Close(); err != nil {
		log.Printf("job %d: %v", id, err)
	}
	if err := s.store.FinishJob(ctx, id, status, problem); err != nil {
		log.Printf("job %d: %v", id, err)
	}
	keep := keepJobs
	if q.Action == Delete && status == store.Succeeded {
		keep = 0
		if err := errors.Join(s.store.SetAutoDeploy(ctx, env, false), s.repos.ForgetBranch(ctx, q.Repo, q.Branch)); err != nil {
			log.Printf("job %d: %v", id, err)
		}
	}
	if err := s.prune(ctx, env, keep); err != nil {
		log.Printf("remove old output of %s: %v", env, err)
	}
}

func (s *Service) prune(ctx context.Context, env string, keep int) error {
	jobs, err := s.store.Jobs(ctx, env)
	if err != nil || len(jobs) <= keep {
		return err
	}
	return s.forget(ctx, jobs[keep:])
}

// forget deletes jobs and what they printed.
func (s *Service) forget(ctx context.Context, jobs []*store.Job) error {
	for _, j := range jobs {
		if err := errors.Join(os.RemoveAll(s.file(j.ID)), s.store.DeleteJob(ctx, j.ID)); err != nil {
			return err
		}
	}
	return nil
}

// Cancel stops the job that is running for an environment, if there is one.
func (s *Service) Cancel(env string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancel := s.running[env]; cancel != nil {
		cancel()
	}
}

// Busy reports whether a job is running for an environment.
func (s *Service) Busy(env string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[env] != nil
}

// RemoveRepo forgets a repository, unless branches of it are deployed.
func (s *Service) RemoveRepo(ctx context.Context, name string) error {
	envs, err := s.engine.Environments(ctx, s.repos.Path(name))
	if err != nil {
		return err
	}
	if len(envs) > 0 {
		return repos.Invalid{Msg: "Delete the deployed branches of this repository first."}
	}
	jobs, err := s.store.RepoJobs(ctx, name)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.Status == store.Running {
			return repos.Invalid{Msg: "BranchBox is still working on a branch of this repository."}
		}
	}
	if err := s.repos.Remove(ctx, name); err != nil {
		return err
	}
	return s.forget(ctx, jobs)
}

func (s *Service) file(id int64) string {
	return filepath.Join(s.dir, strconv.FormatInt(id, 10)+".log")
}

// Jobs lists what was done to an environment, the newest first.
func (s *Service) Jobs(ctx context.Context, env string) ([]*store.Job, error) {
	return s.store.Jobs(ctx, env)
}

// Output is a part of what a job printed.
type Output struct {
	Text string
	Next int64 // where the next part starts
	Done bool  // there is no more to come
}

// Output reads what a job printed after an offset; a negative one asks for the
// end of the output. Parts end with a whole line.
func (s *Service) Output(ctx context.Context, id, from int64) (*Output, error) {
	// Asked before reading, so that nothing written in between is missed.
	j, err := s.store.Job(ctx, id)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(s.file(id))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	cut := false
	if from < 0 {
		if from = max(0, fi.Size()-maxRead); from > 0 {
			cut = true
		}
	}
	raw := make([]byte, min(maxRead, max(0, fi.Size()-from)))
	n, err := f.ReadAt(raw, from)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	raw = raw[:n]
	done := j.Status != store.Running
	end := from+int64(n) >= fi.Size()
	if !done || !end {
		if i := bytes.LastIndexByte(raw, '\n'); i >= 0 || n < maxRead {
			raw = raw[:i+1]
		}
	}
	o := &Output{Next: from + int64(len(raw)), Done: done && end}
	if cut { // it starts in the middle of a line
		_, raw, _ = bytes.Cut(raw, []byte("\n"))
	}
	o.Text = Plain(string(raw))
	return o, nil
}

var control = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(\x07|\x1b\\\\)|[\x00-\x08\x0b-\x1f\x7f]")

// Plain removes colours and other instructions to a terminal.
func Plain(s string) string { return control.ReplaceAllString(s, "") }
