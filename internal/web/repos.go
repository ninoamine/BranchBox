package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/ninoamine/branchbox/internal/repos"
	"github.com/ninoamine/branchbox/internal/secret"
	"github.com/ninoamine/branchbox/internal/store"
)

// maxBranches is how many branches a page shows.
const maxBranches = 100

type repoView struct {
	*repos.Repo
	Branches []repos.Branch
	Deployed []deployed
	More     int // branches that are not shown
	Settings []string
	Locked   string // why the settings cannot be read
	// What was typed into a form that was refused.
	NewSettings string
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return t.Format("2 Jan 2006")
}

func (u *UI) home(w http.ResponseWriter, r *http.Request) {
	list, err := u.Repos.List(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	v := view{Checks: u.Checks(r.Context()), Repos: list}
	for _, x := range list {
		v.Reload = v.Reload || x.Fetching
	}
	u.render(w, r, http.StatusOK, "home", v)
}

func (u *UI) connectPage(w http.ResponseWriter, r *http.Request) {
	u.render(w, r, http.StatusOK, "connect", view{NoKey: !u.Repos.CanKeepSecrets()})
}

func (u *UI) connect(w http.ResponseWriter, r *http.Request) {
	in := repos.Input{URL: r.FormValue("url"), Name: r.FormValue("name"), Token: r.FormValue("token"), Settings: r.FormValue("settings")}
	name, err := u.Repos.Connect(r.Context(), in)
	if bad := (repos.Invalid{}); errors.As(err, &bad) {
		u.render(w, r, http.StatusUnprocessableEntity, "connect", view{Err: bad.Error(), NoKey: !u.Repos.CanKeepSecrets(), Input: in})
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	http.Redirect(w, r, repoPath(name), http.StatusSeeOther)
}

func repoPath(name string) string { return "/repos/" + url.PathEscape(name) }

func (u *UI) repoPage(w http.ResponseWriter, r *http.Request) {
	u.showRepo(w, r, http.StatusOK, "", "")
}

func (u *UI) showRepo(w http.ResponseWriter, r *http.Request, status int, problem, typed string) {
	ctx := r.Context()
	x, err := u.Repos.Get(ctx, r.PathValue("name"))
	if err != nil {
		u.repoError(w, r, err)
		return
	}
	v := &repoView{Repo: x, NewSettings: typed}
	if v.Branches, err = u.Repos.Branches(ctx, x); err != nil {
		fail(w, err)
		return
	}
	if v.Deployed, err = u.deployed(ctx, x, v.Branches); err != nil {
		fail(w, err)
		return
	}
	if n := len(v.Branches); n > maxBranches {
		v.Branches, v.More = v.Branches[:maxBranches], n-maxBranches
	}
	if v.Settings, v.Locked, err = u.settingNames(ctx, x.Name, ""); err != nil {
		fail(w, err)
		return
	}
	// A page that reloads would lose what is being typed, so it only does
	// while there is nothing to see yet, or after "Update now".
	u.render(w, r, status, "repo", view{Err: problem, Repo: v, NoKey: !u.Repos.CanKeepSecrets(),
		Reload: x.Fetching && problem == "" && (x.Fetched.IsZero() || r.URL.Query().Has("updating"))})
}

// settingNames lists settings without their values, or says why they are locked.
func (u *UI) settingNames(ctx context.Context, repo, branch string) (names []string, locked string, err error) {
	list, err := u.Repos.Settings(ctx, repo, branch)
	if errors.Is(err, secret.ErrNoKey) || errors.Is(err, secret.ErrWrongKey) {
		return nil, err.Error(), nil
	}
	for _, s := range list {
		names = append(names, s.Name)
	}
	return names, "", err
}

func (u *UI) repoError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotFound) {
		u.render(w, r, http.StatusNotFound, "missing", view{})
		return
	}
	fail(w, err)
}

// repoAction wraps a change of one repository, after which its page is shown.
func (u *UI) repoAction(do func(ctx context.Context, name string, r *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		err := do(r.Context(), name, r)
		bad := repos.Invalid{}
		switch {
		case err == nil:
			http.Redirect(w, r, repoPath(name), http.StatusSeeOther)
		case errors.As(err, &bad):
			u.showRepo(w, r, http.StatusUnprocessableEntity, bad.Error(), r.FormValue("settings"))
		case errors.Is(err, secret.ErrNoKey) || errors.Is(err, secret.ErrWrongKey):
			u.showRepo(w, r, http.StatusConflict, err.Error()+".", r.FormValue("settings"))
		default:
			u.repoError(w, r, err)
		}
	}
}

func (u *UI) refresh(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := u.Repos.Get(r.Context(), name); err != nil {
		u.repoError(w, r, err)
		return
	}
	u.Repos.Fetch(name)
	http.Redirect(w, r, repoPath(name)+"?updating", http.StatusSeeOther)
}

func (u *UI) saveSettings(ctx context.Context, name string, r *http.Request) error {
	if err := r.ParseForm(); err != nil {
		return err
	}
	return u.Repos.ChangeSettings(ctx, name, "", r.PostFormValue("settings"), r.PostForm["remove"])
}

func (u *UI) saveToken(ctx context.Context, name string, r *http.Request) error {
	return u.Repos.ChangeToken(ctx, name, r.PostFormValue("token"))
}

func (u *UI) removeRepo(w http.ResponseWriter, r *http.Request) {
	err := u.Jobs.RemoveRepo(r.Context(), r.PathValue("name"))
	if bad := (repos.Invalid{}); errors.As(err, &bad) {
		u.showRepo(w, r, http.StatusConflict, bad.Error(), "")
		return
	}
	if err != nil {
		u.repoError(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
