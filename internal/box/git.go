package box

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type repo struct {
	root   string // top of the checkout the command runs in
	gitDir string // shared .git directory: identifies the repository
}

func openRepo(ctx context.Context) (*repo, error) {
	root, err := output(ctx, "", "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("run this inside a Git repository: %w", err)
	}
	dir, err := output(ctx, root, "git", "rev-parse", "--path-format=absolute", "--git-common-dir")
	return &repo{root: root, gitDir: dir}, err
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
