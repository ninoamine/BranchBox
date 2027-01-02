package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/deploy"
	"github.com/ninoamine/branchbox/internal/repos"
	"github.com/ninoamine/branchbox/internal/secret"
	"github.com/ninoamine/branchbox/internal/store"
)

// logLines is how much of each service's output the page shows.
const logLines = 300

// Server is the part of box.Server that the pages read from.
type Server interface {
	Environments(ctx context.Context, gitDir string) ([]box.Environment, error)
	Tail(ctx context.Context, name, service string, n int) (string, error)
	Dump(ctx context.Context, name string, w io.Writer) error
	Terminal(ctx context.Context, name, service string, cols, rows uint16) (*box.Terminal, error)
}

// deployed is an environment and how it compares to the repository.
type deployed struct {
	box.Environment
	Busy bool
	Old  bool // the branch has newer commits
	Gone bool // the branch is no longer in the repository
	Auto bool // pushes update it
}

func (u *UI) deployed(ctx context.Context, x *repos.Repo, branches []repos.Branch) ([]deployed, error) {
	envs, err := u.Server.Environments(ctx, u.Repos.Path(x.Name))
	if err != nil {
		return nil, err
	}
	var out []deployed
	for _, e := range envs {
		d := deployed{Environment: e, Busy: u.Jobs.Busy(e.Name)}
		i := slices.IndexFunc(branches, func(b repos.Branch) bool { return b.Name == e.Branch })
		d.Gone = i < 0
		d.Old = i >= 0 && branches[i].Commit != e.Commit
		if d.Auto, err = u.Store.AutoDeploy(ctx, e.Name); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

type branchView struct {
	Repo, Name string
	Latest     *repos.Branch // nil if it is no longer in the repository
	Env        *deployed     // nil if it is not deployed
	Sources    []deployed    // whose data can be copied
	Jobs       []*store.Job
	Shown      *store.Job // the job whose output is on the page
	Output     *deploy.Output
	Busy       bool
	Settings   []string // of this branch only
	Shared     []string // of the repository
	Locked     string   // why they cannot be read
	// What was typed into a form that was refused.
	NewSettings string
}

type logsView struct {
	Repo, Name, Service, Text string
	Services                  []string
}

func took(j *store.Job) string { return j.Finished.Sub(j.Started).Round(time.Second).String() }

func branchPath(page, repo, branch string) string {
	return repoPath(repo) + "/" + page + "?" + url.Values{"b": {branch}}.Encode()
}

var errNoBranch = errors.New("no such branch")

func (u *UI) loadBranch(r *http.Request) (*branchView, error) {
	ctx := r.Context()
	x, err := u.Repos.Get(ctx, r.PathValue("name"))
	if err != nil {
		return nil, err
	}
	v := &branchView{Repo: x.Name, Name: r.FormValue("b")}
	branches, err := u.Repos.Branches(ctx, x)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(branches, func(b repos.Branch) bool { return b.Name == v.Name }); i >= 0 {
		v.Latest = &branches[i]
	}
	envs, err := u.deployed(ctx, x, branches)
	if err != nil {
		return nil, err
	}
	for i, e := range envs {
		if e.Branch == v.Name {
			v.Env = &envs[i]
		} else if e.Status == "running" {
			v.Sources = append(v.Sources, e)
		}
	}
	if v.Latest == nil && v.Env == nil {
		return nil, errNoBranch
	}
	return v, nil
}

func (u *UI) branchError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errNoBranch) {
		err = store.ErrNotFound
	}
	u.repoError(w, r, err)
}

func (u *UI) branchPage(w http.ResponseWriter, r *http.Request) {
	u.showBranch(w, r, http.StatusOK, "")
}

func (u *UI) showBranch(w http.ResponseWriter, r *http.Request, status int, problem string) {
	v, err := u.loadBranch(r)
	if errors.Is(err, errNoBranch) && status == http.StatusOK && r.FormValue("b") != "" {
		// Where a branch that was deleted here and at the Git host leads.
		http.Redirect(w, r, repoPath(r.PathValue("name")), http.StatusSeeOther)
		return
	}
	if err != nil {
		u.branchError(w, r, err)
		return
	}
	if v.Shared, v.Locked, err = u.settingNames(r.Context(), v.Repo, ""); err == nil && v.Locked == "" {
		v.Settings, v.Locked, err = u.settingNames(r.Context(), v.Repo, v.Name)
	}
	if err != nil {
		fail(w, err)
		return
	}
	if problem != "" {
		v.NewSettings = r.PostFormValue("settings")
	}
	env := box.EnvName(v.Repo, v.Name)
	if v.Jobs, err = u.Jobs.Jobs(r.Context(), env); err != nil {
		fail(w, err)
		return
	}
	if len(v.Jobs) > 0 {
		v.Shown = v.Jobs[0]
		if i := slices.IndexFunc(v.Jobs, func(j *store.Job) bool { return strconv.FormatInt(j.ID, 10) == r.FormValue("job") }); i >= 0 {
			v.Shown = v.Jobs[i]
		}
		v.Busy = v.Jobs[0].Status == store.Running
		v.Output, err = u.Jobs.Output(r.Context(), v.Shown.ID, -1)
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, store.ErrNotFound) {
			fail(w, err)
			return
		}
	}
	u.render(w, r, status, "branch", view{Err: problem, Branch: v, NoKey: !u.Repos.CanKeepSecrets()})
}

func (u *UI) branchAction(w http.ResponseWriter, r *http.Request) {
	data, invalid := "", repos.Invalid{}
	if isUpload(r) {
		var err error
		if data, err = u.readUpload(r); err != nil && !errors.As(err, &invalid) {
			log.Printf("upload: %v", err)
			invalid.Msg = "The file could not be saved. The upload was interrupted, or the disk is full."
		}
	}
	// Until a job takes the file over, it is deleted when this ends.
	defer func() { u.Jobs.DropDump(data) }()
	v, err := u.loadBranch(r)
	if err != nil {
		u.branchError(w, r, err)
		return
	}
	if invalid.Msg != "" {
		u.showBranch(w, r, http.StatusUnprocessableEntity, invalid.Msg)
		return
	}
	q := deploy.Request{Repo: v.Repo, Branch: v.Name, Action: r.PostFormValue("action")}
	switch q.Action {
	case "cancel":
		u.Jobs.Cancel(box.EnvName(v.Repo, v.Name))
	case "settings":
		err := u.Repos.ChangeSettings(r.Context(), v.Repo, v.Name, r.PostFormValue("settings"), r.PostForm["remove"])
		if bad := (repos.Invalid{}); errors.As(err, &bad) {
			u.showBranch(w, r, http.StatusUnprocessableEntity, bad.Error())
			return
		}
		if errors.Is(err, secret.ErrNoKey) || errors.Is(err, secret.ErrWrongKey) {
			u.showBranch(w, r, http.StatusConflict, err.Error()+".")
			return
		}
		if err != nil {
			u.repoError(w, r, err)
			return
		}
	case "auto":
		if v.Env == nil {
			break // deleted in the meantime
		}
		if err := u.Store.SetAutoDeploy(r.Context(), v.Env.Name, r.PostFormValue("on") != ""); err != nil {
			fail(w, err)
			return
		}
	case deploy.Stop, deploy.Delete, deploy.Deploy:
		if q.Action == deploy.Deploy {
			q.From, q.Fresh = r.PostFormValue("from"), r.PostFormValue("fresh") != ""
			if q.From == fromFile {
				if q.From, q.Data = "", data; data == "" {
					u.showBranch(w, r, http.StatusUnprocessableEntity, "Choose the dump file to start with.")
					return
				}
				data = ""
			}
			if v.Latest == nil {
				u.showBranch(w, r, http.StatusConflict, "This branch is no longer in the repository, so it cannot be deployed again.")
				return
			}
		}
		err := u.Jobs.Start(r.Context(), q)
		if bad := (repos.Invalid{}); errors.As(err, &bad) {
			u.showBranch(w, r, http.StatusConflict, bad.Error())
			return
		}
		if err != nil {
			u.repoError(w, r, err)
			return
		}
		if q.Action == deploy.Deploy && v.Env == nil {
			if err := u.Store.SetAutoDeploy(r.Context(), box.EnvName(v.Repo, v.Name), r.PostFormValue("on") != ""); err != nil {
				fail(w, err)
				return
			}
		}
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, branchPath("branch", v.Repo, v.Name), http.StatusSeeOther)
}

func (u *UI) logsPage(w http.ResponseWriter, r *http.Request) {
	b, err := u.loadBranch(r)
	if err != nil {
		u.branchError(w, r, err)
		return
	}
	v := &logsView{Repo: b.Repo, Name: b.Name, Service: r.FormValue("service")}
	problem := ""
	if b.Env != nil {
		v.Services = b.Env.Services
	}
	switch {
	case v.Service != "" && !slices.Contains(v.Services, v.Service):
		problem = "This branch has no container for that service."
	case len(v.Services) > 0:
		text, err := u.Server.Tail(r.Context(), b.Env.Name, v.Service, logLines)
		if err != nil {
			problem = err.Error()
		}
		v.Text = deploy.Plain(text)
	}
	u.render(w, r, http.StatusOK, "logs", view{Err: problem, Logs: v})
}

// latestJob lets the branch page notice what BranchBox does on its own.
func (u *UI) latestJob(w http.ResponseWriter, r *http.Request) {
	jobs, err := u.Jobs.Jobs(r.Context(), box.EnvName(r.PathValue("name"), r.FormValue("b")))
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if len(jobs) > 0 {
		_, _ = fmt.Fprint(w, jobs[0].ID)
	}
}

// jobOutput is what the script on the branch page asks for.
func (u *UI) jobOutput(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	from, ferr := strconv.ParseInt(r.FormValue("from"), 10, 64)
	if err != nil || ferr != nil || from < 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	o, err := u.Jobs.Output(r.Context(), id, from)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Next", strconv.FormatInt(o.Next, 10))
	h.Set("X-Done", fmt.Sprint(o.Done))
	_, _ = io.WriteString(w, o.Text)
}
