// Package web is the server-rendered UI. It uses Go templates and one small
// stylesheet, so there is no JavaScript build; xterm.js is included as published.
package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"errors"
	"html/template"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/deploy"
	"github.com/ninoamine/branchbox/internal/repos"
	"github.com/ninoamine/branchbox/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

const (
	cookieName  = "branchbox_session"
	sessionLife = 7 * 24 * time.Hour
	minPassword = 10
	maxPassword = 72 // bytes; bcrypt takes no more
)

// UI serves the pages.
type UI struct {
	Store *store.Store
	// Checks tries what deploying a branch will need.
	Checks func(context.Context) []box.Check
	Repos  *repos.Service
	Jobs   *deploy.Service
	Server Server

	pages map[string]*template.Template
}

type userKey struct{}

// Handler returns the routes. The gateway only passes on requests for localhost.
func (u *UI) Handler() http.Handler {
	u.pages = map[string]*template.Template{}
	funcs := template.FuncMap{"ago": ago, "took": took}
	for _, p := range []string{"login", "setup", "home", "connect", "repo", "branch", "logs", "terminal", "account", "missing"} {
		u.pages[p] = template.Must(template.New("").Funcs(funcs).ParseFS(assets, "templates/base.html", "templates/"+p+".html"))
	}
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.FileServerFS(assets))
	mux.HandleFunc("GET /setup", u.setupPage)
	mux.HandleFunc("POST /setup", u.setup)
	mux.HandleFunc("GET /login", u.loginPage)
	mux.HandleFunc("POST /login", u.login)
	mux.HandleFunc("POST /logout", u.signedIn(u.logout))
	mux.HandleFunc("GET /account", u.signedIn(u.accountPage))
	mux.HandleFunc("POST /account", u.signedIn(u.changePassword))
	mux.HandleFunc("GET /{$}", u.signedIn(u.home))
	mux.HandleFunc("GET /connect", u.signedIn(u.connectPage))
	mux.HandleFunc("POST /connect", u.signedIn(u.connect))
	mux.HandleFunc("GET /repos/{name}", u.signedIn(u.repoPage))
	mux.HandleFunc("POST /repos/{name}/refresh", u.signedIn(u.refresh))
	mux.HandleFunc("POST /repos/{name}/settings", u.signedIn(u.repoAction(u.saveSettings)))
	mux.HandleFunc("POST /repos/{name}/token", u.signedIn(u.repoAction(u.saveToken)))
	mux.HandleFunc("POST /repos/{name}/remove", u.signedIn(u.removeRepo))
	mux.HandleFunc("GET /repos/{name}/branch", u.signedIn(u.branchPage))
	mux.HandleFunc("POST /repos/{name}/branch", u.signedIn(u.branchAction))
	mux.HandleFunc("GET /repos/{name}/dump", u.signedIn(u.dump))
	mux.HandleFunc("GET /repos/{name}/latest", u.signedIn(u.latestJob))
	mux.HandleFunc("GET /repos/{name}/logs", u.signedIn(u.logsPage))
	mux.HandleFunc("GET /repos/{name}/terminal", u.signedIn(u.terminalPage))
	mux.HandleFunc("GET /repos/{name}/terminal/connect", u.signedIn(u.terminal))
	mux.HandleFunc("GET /jobs/{id}/output", u.signedIn(u.jobOutput))
	// Branches run on <name>.localhost, which browsers may treat as the same
	// site. This refuses their form posts too, unlike a SameSite cookie.
	guarded := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; script-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		if !isUpload(r) {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<18)
		}
		guarded.ServeHTTP(w, r)
	})
}

type view struct {
	User     string
	Err      string
	Done     bool   // what was asked for is done
	Name     string // the username typed before
	Checks   []box.Check
	Repos    []*repos.Repo
	Repo     *repoView
	Input    repos.Input // typed into the connect form before
	NoKey    bool        // secrets cannot be stored
	Reload   bool        // something is still going on
	Branch   *branchView
	Logs     *logsView
	Terminal *terminalView
}

func (u *UI) render(w http.ResponseWriter, r *http.Request, status int, page string, v view) {
	if usr, ok := r.Context().Value(userKey{}).(*store.User); ok {
		v.User = usr.Name
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := u.pages[page].ExecuteTemplate(w, "base", v); err != nil {
		log.Printf("render %s: %v", page, err)
	}
}

func fail(w http.ResponseWriter, err error) {
	log.Print(err)
	http.Error(w, "BranchBox could not read or write its records; see its logs.", http.StatusInternalServerError)
}

func hashToken(t string) []byte { h := sha256.Sum256([]byte(t)); return h[:] }

func (u *UI) startSession(w http.ResponseWriter, r *http.Request, userID int64) {
	token, expires := rand.Text(), time.Now().Add(sessionLife)
	if err := u.Store.CreateSession(r.Context(), hashToken(token), userID, expires); err != nil {
		fail(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", Expires: expires,
		HttpOnly: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// signedIn sends everybody else to the page where they can sign in.
func (u *UI) signedIn(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(cookieName); err == nil {
			usr, err := u.Store.SessionUser(r.Context(), hashToken(c.Value))
			if err == nil {
				next(w, r.WithContext(context.WithValue(r.Context(), userKey{}, usr)))
				return
			}
			if !errors.Is(err, store.ErrNotFound) {
				fail(w, err)
				return
			}
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}
}

func (u *UI) loginPage(w http.ResponseWriter, r *http.Request) {
	has, err := u.Store.HasUser(r.Context())
	switch {
	case err != nil:
		fail(w, err)
	case !has:
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
	default:
		u.render(w, r, http.StatusOK, "login", view{})
	}
}

// dummyHash is compared against when the user does not exist, so that both
// cases take the same time.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("branchbox"), bcrypt.DefaultCost)

func (u *UI) login(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("username"))
	usr, err := u.Store.UserByName(r.Context(), name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		fail(w, err)
		return
	}
	hash := dummyHash
	if err == nil {
		hash = []byte(usr.Hash)
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(r.FormValue("password"))) != nil || err != nil {
		u.render(w, r, http.StatusUnauthorized, "login", view{Err: "Wrong username or password.", Name: name})
		return
	}
	u.startSession(w, r, usr.ID)
}

func (u *UI) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		if err := u.Store.DeleteSession(r.Context(), hashToken(c.Value)); err != nil {
			fail(w, err)
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1, HttpOnly: true})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func badPassword(pass, confirm string) string {
	switch {
	case utf8.RuneCountInString(pass) < minPassword:
		return "The password needs at least 10 characters."
	case len(pass) > maxPassword:
		return "The password is too long; 72 characters is the most."
	case pass != confirm:
		return "The two passwords differ."
	}
	return ""
}

// ResetPassword gives the account a new random password, for somebody who
// forgot theirs but can run commands on the machine.
func ResetPassword(ctx context.Context, s *store.Store) (name, pass string, err error) {
	usr, err := s.OnlyUser(ctx)
	if err != nil {
		return "", "", err
	}
	pass = strings.ToLower(rand.Text())
	hash, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		return "", "", err
	}
	return usr.Name, pass, s.SetPassword(ctx, usr.ID, string(hash), nil)
}

func (u *UI) accountPage(w http.ResponseWriter, r *http.Request) {
	u.render(w, r, http.StatusOK, "account", view{Done: r.URL.Query().Has("changed")})
}

func (u *UI) changePassword(w http.ResponseWriter, r *http.Request) {
	usr := r.Context().Value(userKey{}).(*store.User)
	pass := r.PostFormValue("password")
	problem := ""
	if bcrypt.CompareHashAndPassword([]byte(usr.Hash), []byte(r.PostFormValue("current"))) != nil {
		problem = "The current password is wrong."
	} else {
		problem = badPassword(pass, r.PostFormValue("confirm"))
	}
	if problem != "" {
		u.render(w, r, http.StatusUnprocessableEntity, "account", view{Err: problem})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		fail(w, err)
		return
	}
	c, err := r.Cookie(cookieName)
	if err == nil {
		err = u.Store.SetPassword(r.Context(), usr.ID, string(hash), hashToken(c.Value))
	}
	if err != nil {
		fail(w, err)
		return
	}
	http.Redirect(w, r, "/account?changed", http.StatusSeeOther)
}

func (u *UI) setupPage(w http.ResponseWriter, r *http.Request) {
	has, err := u.Store.HasUser(r.Context())
	switch {
	case err != nil:
		fail(w, err)
	case has:
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	default:
		u.render(w, r, http.StatusOK, "setup", view{})
	}
}

func (u *UI) setup(w http.ResponseWriter, r *http.Request) {
	name, pass := strings.TrimSpace(r.FormValue("username")), r.FormValue("password")
	problem := ""
	switch {
	case name == "" || len(name) > 64:
		problem = "Choose a username of up to 64 characters."
	default:
		problem = badPassword(pass, r.FormValue("confirm"))
	}
	if problem != "" {
		u.render(w, r, http.StatusUnprocessableEntity, "setup", view{Err: problem, Name: name})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		fail(w, err)
		return
	}
	id, err := u.Store.CreateFirstUser(r.Context(), name, string(hash))
	if errors.Is(err, store.ErrExists) {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	u.startSession(w, r, id)
}
