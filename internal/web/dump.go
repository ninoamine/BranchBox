package web

import (
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ninoamine/branchbox/internal/deploy"
)

// fromFile is what the form sends to start with an uploaded dump. No branch's
// environment can have that name.
const fromFile = "@file"

// isUpload reports whether a request may be large. Its handler checks the
// session before it reads the body.
func isUpload(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/") && strings.HasSuffix(r.URL.Path, "/branch") &&
		strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data")
}

// readUpload reads a form with a dump, which it saves. The standard library
// would keep a second copy, outside BranchBox's own volume.
func (u *UI) readUpload(r *http.Request) (data string, err error) {
	r.Form, r.PostForm = url.Values{}, url.Values{} // so that nothing else reads the body
	parts, err := r.MultipartReader()
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			u.Jobs.DropDump(data)
			data = ""
		}
	}()
	var problem error
	for range 20 { // the form has fewer fields
		var p *multipart.Part
		if p, err = parts.NextPart(); err == io.EOF {
			return data, problem
		}
		if err != nil {
			return data, err
		}
		if p.FileName() != "" && data == "" && problem == nil {
			// The other fields are still read, to show the page of the branch.
			data, problem = u.Jobs.SaveDump(p.FileName(), p)
			continue
		}
		value, err := io.ReadAll(io.LimitReader(p, 1<<12))
		if err != nil {
			return data, err
		}
		if p.FileName() == "" {
			r.Form.Add(p.FormName(), string(value))
			r.PostForm.Add(p.FormName(), string(value))
		}
	}
	return data, fmt.Errorf("the form has too many fields")
}

// attachment starts the download with the first bytes, so that a problem before
// them can still be shown on a page.
type attachment struct {
	http.ResponseWriter
	name    string
	started bool
}

func (a *attachment) Write(b []byte) (int, error) {
	if !a.started {
		a.started = true
		h := a.Header()
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", `attachment; filename="`+a.name+`"`) // a slug and a date
		h.Set("Cache-Control", "no-store")
	}
	return a.ResponseWriter.Write(b)
}

// dump downloads the PostgreSQL database of a branch.
func (u *UI) dump(w http.ResponseWriter, r *http.Request) {
	b, err := u.loadBranch(r)
	if err != nil {
		u.branchError(w, r, err)
		return
	}
	if b.Env == nil {
		http.NotFound(w, r)
		return
	}
	a := &attachment{ResponseWriter: w, name: b.Env.Name + time.Now().Format("-2006-01-02-1504") + ".dump"}
	err = u.Server.Dump(r.Context(), b.Env.Name, a)
	switch {
	case err == nil:
	case a.started:
		log.Printf("dump of %s: %v", b.Env.Name, err)
		panic(http.ErrAbortHandler) // the browser reports a failed download
	default:
		u.showBranch(w, r, http.StatusConflict, "The database could not be downloaded: "+deploy.Plain(err.Error()))
	}
}
