package web

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"strconv"

	"github.com/coder/websocket"
)

// terminalCSP lets xterm.js set the styles that it computes. Nothing on that
// page comes from a branch except what the terminal draws.
const terminalCSP = "default-src 'none'; style-src 'self' 'unsafe-inline'; img-src 'self'; script-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

type terminalView struct {
	Repo, Name, Service string
	Services            []string
}

func (u *UI) terminalPage(w http.ResponseWriter, r *http.Request) {
	b, err := u.loadBranch(r)
	if err != nil {
		u.branchError(w, r, err)
		return
	}
	v := &terminalView{Repo: b.Repo, Name: b.Name, Service: r.FormValue("service")}
	if b.Env != nil {
		v.Services = b.Env.Services
	}
	problem := ""
	if v.Service != "" && !slices.Contains(v.Services, v.Service) {
		problem, v.Service = "This branch has no container for that service.", ""
	}
	w.Header().Set("Content-Security-Policy", terminalCSP)
	u.render(w, r, http.StatusOK, "terminal", view{Err: problem, Terminal: v})
}

type size struct{ Cols, Rows uint16 }

func (s size) ok() bool { return s.Cols > 0 && s.Rows > 0 }

// terminal connects the page to a shell. The page sends what is typed as binary
// messages and its size as text. It gets back what the shell shows as binary
// messages, and as text why there is no shell.
func (u *UI) terminal(w http.ResponseWriter, r *http.Request) {
	b, err := u.loadBranch(r)
	if err != nil {
		u.branchError(w, r, err)
		return
	}
	service := r.FormValue("service")
	if b.Env == nil || !slices.Contains(b.Env.Services, service) {
		http.NotFound(w, r)
		return
	}
	cols, _ := strconv.ParseUint(r.FormValue("cols"), 10, 16)
	rows, _ := strconv.ParseUint(r.FormValue("rows"), 10, 16)
	room := size{uint16(cols), uint16(rows)}
	if !room.ok() {
		room = size{80, 24}
	}
	// This refuses pages from elsewhere, such as those of the branches. The
	// protection of the forms does not cover it.
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // it has answered
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	t, err := u.Server.Terminal(ctx, b.Env.Name, service, room.Cols, room.Rows)
	if err != nil {
		_ = conn.Write(ctx, websocket.MessageText, []byte("BranchBox could not open a terminal: "+err.Error()+"."))
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return
	}
	defer t.Close()

	go func() {
		defer cancel() // ends the reading below
		buf := make([]byte, 32<<10)
		for {
			n, err := t.Read(buf)
			if n > 0 && conn.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
				return
			}
			if err != nil { // the shell has ended
				_ = conn.Close(websocket.StatusNormalClosure, "")
				return
			}
		}
	}()
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if kind == websocket.MessageBinary {
			_, err = t.Write(data)
		} else if err = json.Unmarshal(data, &room); err == nil && room.ok() {
			err = t.Resize(room.Cols, room.Rows)
		}
		if err != nil {
			log.Printf("terminal of %s: %v", b.Env.Name, err)
			return
		}
	}
}
