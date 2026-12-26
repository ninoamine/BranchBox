package box

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type repo struct {
	name   string // prefix of its environments' names, if several repositories are in use
	root   string // top of the checkout the command runs in
	gitDir string // shared .git directory: identifies the repository
	// A repository that the server keeps is bare: nothing is checked out in it,
	// and env takes the place of an .env file.
	bare bool
	env  string
}

// openRepo opens the repository that dir, or the current folder, is part of.
func openRepo(ctx context.Context, dir string) (*repo, error) {
	root, err := output(ctx, dir, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("run this inside a Git repository: %w", err)
	}
	gitDir, err := output(ctx, root, "git", "rev-parse", "--path-format=absolute", "--git-common-dir")
	return &repo{root: root, gitDir: gitDir}, err
}

// envName names the environment of a branch.
func (r *repo) envName(branch string) string { return EnvName(r.name, branch) }

// EnvName names the environment of a branch. The repository is empty on the
// command line.
func EnvName(repository, branch string) string {
	if repository == "" {
		return Slug(branch)
	}
	return Slug(repository + "/" + branch)
}

// config reads the branch's configuration from its checkout, or else the one of
// the repository: what is checked out there, or its default branch.
func (r *repo) config(ctx context.Context, src string) (*Config, error) {
	if !r.bare {
		return LoadConfig(src, r.root)
	}
	if _, err := os.Stat(filepath.Join(src, ConfigFile)); errors.Is(err, os.ErrNotExist) {
		if raw, err := output(ctx, r.root, "git", "show", "HEAD:"+ConfigFile); err == nil {
			return parseConfig([]byte(raw))
		}
	}
	return LoadConfig(src)
}

// commit returns the latest local commit of a branch.
func (r *repo) commit(ctx context.Context, branch string) (string, error) {
	c, err := output(ctx, r.root, "git", "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err == nil {
		return c, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if _, err := output(ctx, r.root, "git", "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch); err == nil {
		return "", fmt.Errorf("branch %q exists only on origin; create it locally with: git branch %s origin/%s", branch, branch, branch)
	}
	return "", fmt.Errorf("no local branch named %q", branch)
}

// behind says how to update a branch that lacks commits its upstream had at the
// last fetch. It returns "" when there are none, or no upstream.
func (r *repo) behind(ctx context.Context, branch string) string {
	up, err := output(ctx, r.root, "git", "for-each-ref", "--format=%(upstream:short)", "refs/heads/"+branch)
	if err != nil || up == "" {
		return ""
	}
	n, err := output(ctx, r.root, "git", "rev-list", "--count", "refs/heads/"+branch+".."+up)
	if err != nil || n == "0" {
		return ""
	}
	fix := "git fetch . " + up + ":" + branch
	if head, _ := output(ctx, r.root, "git", "branch", "--show-current"); head == branch {
		fix = "git pull"
	}
	return fmt.Sprintf("your local %s is missing %s commit(s) from %s; to update it: %s", branch, n, up, fix)
}

// checkout puts commit in dir, a clone of its own, so the user's repository
// and checkout are never touched. A clone, unlike a worktree, has a real .git
// folder, which builds that read the version from Git need inside the image.
// Untracked files stay: they can be the app's data.
func (r *repo) checkout(ctx context.Context, dir, branch, commit string) error {
	if _, err := os.Stat(filepath.Join(dir, ".git", "HEAD")); errors.Is(err, os.ErrNotExist) {
		if err := os.RemoveAll(dir); err != nil { // a clone that was interrupted
			return err
		}
		if _, err := output(ctx, r.root, "git", "clone", "--quiet", "--no-checkout", r.gitDir, dir); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if _, err := output(ctx, dir, "git", "cat-file", "-e", commit); err != nil {
		if _, err := output(ctx, dir, "git", "fetch", "--quiet", r.gitDir, "refs/heads/"+branch); err != nil {
			return err
		}
	}
	// No reflog: it would change .git, and with it the build cache, every time.
	_, err := output(ctx, dir, "git", "-c", "core.logAllRefUpdates=false", "checkout", "--quiet", "--force", "--detach", commit)
	return err
}
