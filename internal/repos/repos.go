// Package repos connects Git repositories and keeps a copy of each.
package repos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/secret"
	"github.com/ninoamine/branchbox/internal/store"
)

const (
	checkTimeout = 20 * time.Second
	fetchTimeout = 15 * time.Minute
	maxName      = 30 // leaves room for the branch in a host name
)

// Invalid is an error whose text tells the user what to change.
type Invalid struct{ Msg string }

func (e Invalid) Error() string { return e.Msg }

func invalid(f string, a ...any) error { return Invalid{Msg: fmt.Sprintf(f, a...)} }

// Repo is a connected repository, without its secrets.
type Repo struct {
	Name, URL string
	HasToken  bool
	Fetched   time.Time // zero before the first success
	Problem   string    // why the last fetch failed
	Fetching  bool      // because of a click, or for the first time
}

// Service is safe for concurrent use.
type Service struct {
	ctx   context.Context // ends the fetches in the background
	store *store.Store
	key   *secret.Box
	dir   string

	mu   sync.Mutex
	busy map[string]*fetching
	wg   sync.WaitGroup
}

// fetching is a fetch that is running.
type fetching struct {
	done  chan struct{} // closed at the end
	quiet bool          // nobody is waiting for it
}

// New keeps the copies in dir. A nil key works for public repositories without
// settings. Fetches stop when ctx ends.
func New(ctx context.Context, s *store.Store, key *secret.Box, dir string) (*Service, error) {
	return &Service{ctx: ctx, store: s, key: key, dir: dir, busy: map[string]*fetching{}}, os.MkdirAll(dir, 0o700)
}

// Wait returns once no fetch is running.
func (s *Service) Wait() { s.wg.Wait() }

// CanKeepSecrets reports whether there is a key to encrypt them with.
func (s *Service) CanKeepSecrets() bool { return s.key != nil }

// Path is where the copy of a repository is kept, a bare one.
func (s *Service) Path(name string) string { return filepath.Join(s.dir, name+".git") }

func (s *Service) view(r *store.Repo) *Repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.busy[r.Name]
	return &Repo{Name: r.Name, URL: r.URL, HasToken: r.Token != nil, Fetched: r.Fetched, Problem: r.Problem,
		Fetching: f != nil && (!f.quiet || r.Fetched.IsZero() && r.Problem == "")}
}

// List returns every repository by name.
func (s *Service) List(ctx context.Context) ([]*Repo, error) {
	rs, err := s.store.Repos(ctx)
	if err != nil {
		return nil, err
	}
	var out []*Repo
	for _, r := range rs {
		out = append(out, s.view(r))
	}
	return out, nil
}

// Get returns store.ErrNotFound for an unknown name.
func (s *Service) Get(ctx context.Context, name string) (*Repo, error) {
	r, err := s.store.Repo(ctx, name)
	if err != nil {
		return nil, err
	}
	return s.view(r), nil
}

// Input is what the user enters to connect a repository.
type Input struct {
	URL, Name, Token, Settings string
}

// Connect checks the access, saves the repository and starts the first fetch.
func (s *Service) Connect(ctx context.Context, in Input) (string, error) {
	u, err := parseURL(in.URL)
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = strings.TrimSuffix(path.Base(u.Path), ".git")
	}
	if name = box.Slug(name); len(name) > maxName {
		return "", invalid("Choose a name of up to %d characters; it becomes part of each branch's address.", maxName)
	}
	settings, err := ParseSettings(in.Settings)
	if err != nil {
		return "", Invalid{Msg: err.Error()}
	}
	r := &store.Repo{Name: name, URL: u.String()}
	token := strings.TrimSpace(in.Token)
	if r.Token, err = s.sealToken(r, token); err != nil {
		return "", err
	}
	if r.Settings, err = s.sealSettings(owner(name, ""), settings); err != nil {
		return "", err
	}
	if _, err := s.store.Repo(ctx, name); err == nil {
		return "", taken(name)
	}
	if err := s.check(ctx, r.URL, token); err != nil {
		return "", err
	}
	s.mu.Lock()
	leaving := s.busy[name] != nil
	s.mu.Unlock()
	if leaving {
		return "", invalid("The previous repository named %s is still being removed. Try again in a moment.", name)
	}
	if err := s.store.AddRepo(ctx, r); errors.Is(err, store.ErrExists) {
		return "", taken(name)
	} else if err != nil {
		return "", err
	}
	s.Fetch(name)
	return name, nil
}

func taken(name string) error {
	return invalid("There is already a repository named %s. Choose another name.", name)
}

func (s *Service) check(ctx context.Context, address, token string) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if _, err := git(ctx, s.dir, address, token, "ls-remote", "--quiet", "--", address, "HEAD"); err != nil {
		return Invalid{Msg: explain(err, token != "")}
	}
	return nil
}

func (s *Service) sealToken(r *store.Repo, token string) ([]byte, error) {
	if token == "" {
		return nil, nil
	}
	if strings.ContainsAny(token, " \r\n\t\x00") {
		return nil, invalid("The access token cannot contain spaces or line breaks.")
	}
	if !strings.HasPrefix(r.URL, "https://") {
		return nil, invalid("An access token is only sent over HTTPS. Use an https:// address.")
	}
	return s.seal([]byte(token), "token/"+r.Name)
}

// owner says whose settings are encrypted. A repository's name has no slash.
func owner(name, branch string) string {
	if branch == "" {
		return "settings/" + name
	}
	return "settings/" + name + "/" + branch
}

func (s *Service) sealSettings(owner string, list []Setting) ([]byte, error) {
	if len(list) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return nil, err
	}
	return s.seal(raw, owner)
}

func (s *Service) seal(plain []byte, owner string) ([]byte, error) {
	out, err := s.key.Seal(plain, owner)
	if errors.Is(err, secret.ErrNoKey) {
		return nil, Invalid{Msg: err.Error() + "."}
	}
	return out, err
}

// Settings returns the settings that all branches get, or those that only one
// branch gets, in the order they were added.
func (s *Service) Settings(ctx context.Context, name, branch string) ([]Setting, error) {
	r, err := s.store.Repo(ctx, name)
	if err != nil {
		return nil, err
	}
	sealed := r.Settings
	if branch != "" {
		if sealed, err = s.store.BranchSettings(ctx, name, branch); err != nil {
			return nil, err
		}
	}
	if sealed == nil {
		return nil, nil
	}
	raw, err := s.key.Open(sealed, owner(name, branch))
	if err != nil {
		return nil, err
	}
	var out []Setting
	return out, json.Unmarshal(raw, &out)
}

// EnvFile returns what a branch gets as the text of an .env file. Its own
// settings replace those of the repository.
func (s *Service) EnvFile(ctx context.Context, name, branch string) (string, error) {
	list, err := s.Settings(ctx, name, "")
	if err != nil {
		return "", err
	}
	own, err := s.Settings(ctx, name, branch)
	for _, x := range own {
		list = set(list, x)
	}
	var b strings.Builder
	for _, x := range list {
		b.WriteString(x.Name + "=" + x.Value + "\n")
	}
	return b.String(), err
}

// ChangeSettings removes the named settings, then adds or replaces those in
// text, which is written like an .env file. They are those of one branch, or
// with "" those of the repository.
func (s *Service) ChangeSettings(ctx context.Context, name, branch, text string, remove []string) error {
	changes, err := ParseSettings(text)
	if err != nil {
		return Invalid{Msg: err.Error()}
	}
	list, err := s.Settings(ctx, name, branch)
	if err != nil {
		return err
	}
	list = slices.DeleteFunc(list, func(o Setting) bool { return slices.Contains(remove, o.Name) })
	for _, c := range changes {
		list = set(list, c)
	}
	sealed, err := s.sealSettings(owner(name, branch), list)
	if err != nil {
		return err
	}
	if branch != "" {
		return s.store.SetBranchSettings(ctx, name, branch, sealed)
	}
	return s.store.SetSettings(ctx, name, sealed)
}

// ForgetBranch deletes the settings of a branch if the repository no longer has
// it. Until then they are kept for the next deployment.
func (s *Service) ForgetBranch(ctx context.Context, name, branch string) error {
	r, err := s.Get(ctx, name)
	if err != nil || r.Fetched.IsZero() {
		return err
	}
	list, err := s.Branches(ctx, r)
	if err != nil || slices.ContainsFunc(list, func(b Branch) bool { return b.Name == branch }) {
		return err
	}
	return s.store.SetBranchSettings(ctx, name, branch, nil)
}

// ChangeToken replaces the access token after checking it, or removes it if it
// is empty and the repository can be read without.
func (s *Service) ChangeToken(ctx context.Context, name, token string) error {
	r, err := s.store.Repo(ctx, name)
	if err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	sealed, err := s.sealToken(r, token)
	if err != nil {
		return err
	}
	if err := s.check(ctx, r.URL, token); err != nil {
		return err
	}
	if err := s.store.SetToken(ctx, name, sealed); err != nil {
		return err
	}
	s.Fetch(name)
	return nil
}

// Remove forgets a repository and deletes its copy.
func (s *Service) Remove(ctx context.Context, name string) error {
	if err := s.store.DeleteRepo(ctx, name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[name] != nil {
		return nil // the fetch deletes the copy when it ends
	}
	return os.RemoveAll(s.Path(name))
}

// Fetch updates the copy in the background, unless that is happening already.
func (s *Service) Fetch(name string) { s.start(name, false) }

// Update fetches and waits for the outcome, which is the problem if it failed.
func (s *Service) Update(ctx context.Context, name string) error {
	select {
	case <-s.start(name, true):
	case <-ctx.Done():
		return ctx.Err()
	}
	r, err := s.store.Repo(ctx, name)
	if err == nil && r.Problem != "" {
		err = Invalid{Msg: r.Problem}
	}
	return err
}

// start returns a channel that is closed when the fetch ends.
func (s *Service) start(name string, quiet bool) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.busy[name]; f != nil {
		f.quiet = f.quiet && quiet
		return f.done
	}
	done := make(chan struct{})
	if s.ctx.Err() != nil {
		close(done)
		return done
	}
	s.busy[name] = &fetching{done, quiet}
	s.wg.Go(func() {
		err := s.fetch(name)
		s.mu.Lock()
		defer s.mu.Unlock()
		if errors.Is(err, store.ErrNotFound) { // removed in the meantime
			err = os.RemoveAll(s.Path(name))
		}
		if err != nil && s.ctx.Err() == nil {
			log.Printf("fetch %s: %v", name, err)
		}
		delete(s.busy, name)
		close(done)
	})
	return done
}

func (s *Service) fetch(name string) error {
	r, err := s.store.Repo(s.ctx, name)
	if err != nil {
		return err
	}
	problem, token := "", []byte(nil)
	if r.Token != nil {
		if token, err = s.key.Open(r.Token, "token/"+name); err != nil {
			problem = err.Error() + "."
		}
	}
	if problem == "" {
		ctx, cancel := context.WithTimeout(s.ctx, fetchTimeout)
		defer cancel()
		if err := fetch(ctx, s.Path(name), r.URL, string(token)); err != nil {
			if s.ctx.Err() != nil {
				return s.ctx.Err() // BranchBox is stopping
			}
			problem = explain(err, token != nil)
		}
	}
	return s.store.SetFetched(s.ctx, name, time.Now(), problem)
}

// Branches lists the branches as of the last fetch.
func (s *Service) Branches(ctx context.Context, r *Repo) ([]Branch, error) {
	if r.Fetched.IsZero() {
		return nil, nil
	}
	return branches(ctx, s.Path(r.Name))
}
