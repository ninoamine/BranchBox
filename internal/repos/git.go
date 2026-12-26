package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// parseURL accepts what Git hosts offer as the HTTPS clone address.
func parseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.Trim(u.Path, "/") == "" {
		return nil, invalid("Enter the repository's HTTPS address, such as https://github.com/owner/name.")
	}
	if _, has := u.User.Password(); has {
		return nil, invalid("Leave the password out of the address and enter it as the access token.")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, invalid("The address must end with the repository's name.")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

// git runs a command that may contact the repository's host. The token reaches
// Git through the environment, so that it is in no file and no process list,
// and only for this host.
func git(ctx context.Context, dir, address, token string, args ...string) (string, error) {
	u, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	user := u.User.Username()
	if user == "" {
		user = "x-access-token" // GitHub's; other hosts ignore the name
	}
	config := [][2]string{{"credential.helper", ""}, {"core.hooksPath", "/dev/null"}, {"gc.auto", "0"}}
	if token != "" {
		config = append(config, [2]string{"credential." + u.Scheme + "://" + u.Host + ".helper",
			`!f() { [ "$1" = get ] && printf 'username=%s\npassword=%s\n' "$BRANCHBOX_GIT_USER" "$BRANCHBOX_GIT_TOKEN"; }; f`})
	}
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=http:https", "LC_ALL=C",
		"BRANCHBOX_GIT_USER="+user, "BRANCHBOX_GIT_TOKEN="+token, "GIT_CONFIG_COUNT="+strconv.Itoa(len(config)))
	for i, c := range config {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, c[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, c[1]))
	}
	c := exec.CommandContext(ctx, "git", args...)
	c.Dir, c.Env, c.WaitDelay = dir, env, 5*time.Second
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return "", errors.New(msg)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return out.String(), nil
}

// explain turns Git's message into one that says what to do.
func explain(err error, hasToken bool) string {
	msg := err.Error()
	has := func(parts ...string) bool {
		for _, p := range parts {
			if strings.Contains(strings.ToLower(msg), p) {
				return true
			}
		}
		return false
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "The Git host took too long to answer."
	case has("could not read username", "authentication failed", "not found", "error: 403", "error: 401"):
		if hasToken {
			return "The Git host refused access. Check the address, and that the token is still valid and may read this repository."
		}
		return "The Git host refused access. Check the address. A private repository needs an access token."
	case has("could not resolve host"):
		return "The Git host was not found. Check the address and your connection."
	}
	return "Git could not read the repository: " + msg
}

// Branch is a branch as of the last fetch.
type Branch struct {
	Name, Commit    string
	Subject, Author string
	Time            time.Time
	Default         bool
}

// fetch brings a bare copy up to date with the branches and tags of its origin.
func fetch(ctx context.Context, dir, address, token string) error {
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); errors.Is(err, os.ErrNotExist) {
		if _, err := git(ctx, "", address, "", "init", "--quiet", "--bare", dir); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	head, err := git(ctx, dir, address, token, "ls-remote", "--symref", "--", address, "HEAD")
	if err != nil {
		return err
	}
	if _, err := git(ctx, dir, address, token, "fetch", "--quiet", "--prune", "--force", "--no-write-fetch-head", "--",
		address, "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"); err != nil {
		return err
	}
	if ref, ok := strings.CutPrefix(head, "ref: "); ok {
		ref, _, _ = strings.Cut(ref, "\t")
		if strings.HasPrefix(ref, "refs/heads/") {
			_, err = git(ctx, dir, address, "", "symbolic-ref", "HEAD", ref)
		}
	}
	return err
}

// branches lists the default branch first, then the most recent ones.
func branches(ctx context.Context, dir string) ([]Branch, error) {
	out, err := git(ctx, dir, "", "", "for-each-ref", "--sort=-committerdate",
		"--format=%(refname:lstrip=2)%00%(objectname)%00%(committerdate:unix)%00%(authorname)%00%(subject)%00%(HEAD)", "refs/heads")
	if err != nil {
		return nil, err
	}
	var first, rest []Branch
	for l := range strings.Lines(out) {
		f := strings.Split(strings.TrimSuffix(l, "\n"), "\x00")
		if len(f) != 6 {
			return nil, fmt.Errorf("unexpected line from git: %q", l)
		}
		at, _ := strconv.ParseInt(f[2], 10, 64)
		b := Branch{Name: f[0], Commit: f[1], Time: time.Unix(at, 0), Author: f[3], Subject: f[4], Default: f[5] == "*"}
		if b.Default {
			first = append(first, b)
		} else {
			rest = append(rest, b)
		}
	}
	return append(first, rest...), nil
}
