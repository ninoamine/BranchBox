package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/deploy"
	"github.com/ninoamine/branchbox/internal/repos"
	"github.com/ninoamine/branchbox/internal/secret"
	"github.com/ninoamine/branchbox/internal/store"
	"github.com/ninoamine/branchbox/internal/web"
)

// resetPassword runs next to the server, in its container.
func resetPassword(ctx context.Context) error {
	file := filepath.Join(os.Getenv("BRANCHBOX_HOME"), "branchbox.db")
	if _, err := os.Stat(file); err != nil {
		return errors.New("run this in the container of the web version: docker compose exec branchbox branchbox reset-password")
	}
	records, err := store.Open(ctx, file)
	if err != nil {
		return err
	}
	defer records.Close()
	name, pass, err := web.ResetPassword(ctx, records)
	if errors.Is(err, store.ErrNotFound) {
		return errors.New("there is no account yet; open BranchBox in the browser to create it")
	}
	if err != nil {
		return err
	}
	fmt.Printf("Username: %s\nNew password: %s\n\nSign in with it, then click your name to choose your own.\n", name, pass)
	return nil
}

// watchEvery is how often repositories are checked for pushes.
const watchEvery = time.Minute

// serve runs the web version until ctx ends. The port is fixed: which one the
// Docker host publishes is set in the Compose file.
func serve(ctx context.Context) error {
	passphrase := os.Getenv("BRANCHBOX_SECRET_KEY")
	// Programs started from here must not see it: a branch's Compose file could
	// ask Docker Compose to fill it in.
	os.Unsetenv("BRANCHBOX_SECRET_KEY")
	ui := &web.UI{}
	s, err := box.NewServer(ctx, os.Stderr, ui.Handler())
	if err != nil {
		return err
	}
	records, err := store.Open(ctx, filepath.Join(s.Home(), "branchbox.db"))
	if err != nil {
		return err
	}
	defer records.Close()
	stored, err := records.HasSecrets(ctx)
	if err != nil {
		return err
	}
	key, err := secret.Load(passphrase, filepath.Join(s.Home(), "secret.key"), stored)
	if err != nil {
		return err
	}
	background, stop := context.WithCancel(ctx)
	connected, err := repos.New(background, records, key, filepath.Join(s.Home(), "repos"))
	if err != nil {
		stop()
		return err
	}
	defer func() { stop(); connected.Wait() }() // before the records close
	jobs, err := deploy.New(background, records, connected, s, filepath.Join(s.Home(), "jobs"))
	if err != nil {
		return err
	}
	defer func() { stop(); jobs.Wait() }()
	ui.Store, ui.Checks, ui.Repos, ui.Jobs, ui.Server = records, s.Checks, connected, jobs, s
	if err := s.Connect(ctx); err != nil {
		// The UI is still useful, for example to delete the branch in question.
		log.Printf("could not reconnect to the running branches: %v", err)
	}
	if err := jobs.ResumeAll(ctx); err != nil {
		log.Printf("could not start the branches that were running before: %v", err)
	}
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		jobs.Watch(background, watchEvery)
	}()
	defer func() { stop(); <-watching }()

	srv := &http.Server{Addr: ":8080", Handler: s.Gateway, ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return background }}
	defer func() { stop(); s.WaitTerminals() }()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(grace)
	}()
	log.Print("BranchBox is ready")
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-stopped
	return nil
}
