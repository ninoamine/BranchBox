package deploy

import (
	"context"
	"errors"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/repos"
	"github.com/ninoamine/branchbox/internal/store"
)

// Why BranchBox starts a job on its own.
const (
	Pushed    = "push"
	Gone      = "gone"    // the branch was deleted at the Git host
	Restarted = "restart" // Docker or the machine was restarted
)

// ResumeAll starts the branches that were running when Docker stopped.
func (s *Service) ResumeAll(ctx context.Context) error {
	list, err := s.repos.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range list {
		envs, err := s.engine.Interrupted(ctx, s.repos.Path(r.Name))
		errs = append(errs, err)
		for _, e := range envs {
			errs = append(errs, s.Start(ctx, Request{Repo: r.Name, Branch: e.Branch, Action: Resume, Cause: Restarted}))
		}
	}
	return errors.Join(errs...)
}

// Watch looks for pushes to every repository until ctx ends.
func (s *Service) Watch(ctx context.Context, every time.Duration) {
	seen := &attempts{last: map[string]string{}}
	t := time.NewTicker(every)
	defer t.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	checking := &attempts{last: map[string]string{}}
	for {
		list, err := s.repos.List(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("watch: %v", err)
		}
		for _, r := range list {
			// A slow repository does not hold up the others.
			if !checking.first(r.Name, "now") {
				continue
			}
			wg.Go(func() {
				defer checking.forget(r.Name)
				if err := s.follow(ctx, r.Name, seen); err != nil && ctx.Err() == nil {
					log.Printf("watch %s: %v", r.Name, err)
				}
			})
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
	}
}

// follow fetches a repository. Of the deployed branches that the user chose for
// it, it then deploys new commits, and stops those that were deleted.
func (s *Service) follow(ctx context.Context, repo string, seen *attempts) error {
	if err := s.repos.Update(ctx, repo); err != nil {
		if errors.As(err, new(repos.Invalid)) || errors.Is(err, store.ErrNotFound) {
			return nil // the page shows it, or the repository was removed
		}
		return err
	}
	x, err := s.repos.Get(ctx, repo)
	if err != nil {
		return err
	}
	branches, err := s.repos.Branches(ctx, x)
	if err != nil {
		return err
	}
	envs, err := s.engine.Environments(ctx, s.repos.Path(repo))
	if err != nil {
		return err
	}
	for _, e := range envs {
		if s.Busy(e.Name) {
			continue // looked at again next time
		}
		if auto, err := s.store.AutoDeploy(ctx, e.Name); err != nil {
			return err
		} else if !auto {
			continue
		}
		q := Request{Repo: repo, Branch: e.Branch, Action: Deploy, Cause: Pushed}
		commit := ""
		if i := slices.IndexFunc(branches, func(b repos.Branch) bool { return b.Name == e.Branch }); i >= 0 {
			commit = branches[i].Commit
			on, err := s.on(ctx, e)
			if err != nil {
				return err
			}
			if commit == e.Commit || !on {
				continue
			}
		} else {
			q.Action, q.Cause = Stop, Gone
			if e.Status == "stopped" {
				continue
			}
		}
		// Once for each commit: what failed or was cancelled is not repeated
		// every minute.
		if !seen.first(e.Name, commit) {
			continue
		}
		if err := s.Start(ctx, q); err != nil && !errors.As(err, new(repos.Invalid)) {
			return err
		}
	}
	return nil
}

// on reports whether the user wants the branch to run. One that was stopped
// waits for a click. One whose deployment failed may be fixed by the push.
func (s *Service) on(ctx context.Context, e box.Environment) (bool, error) {
	if e.Status != "stopped" {
		return true, nil
	}
	jobs, err := s.store.Jobs(ctx, e.Name)
	return len(jobs) > 0 && jobs[0].Action == Deploy && jobs[0].Status == store.Failed, err
}

// attempts remembers the last thing that was tried for each name.
type attempts struct {
	mu   sync.Mutex
	last map[string]string
}

// first reports whether what differs from the last time, and remembers it.
func (a *attempts) first(name, what string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if last, ok := a.last[name]; ok && last == what {
		return false
	}
	a.last[name] = what
	return true
}

func (a *attempts) forget(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.last, name)
}
