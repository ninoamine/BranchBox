package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/ninoamine/branchbox/internal/box"
	"github.com/ninoamine/branchbox/internal/store"
	"github.com/ninoamine/branchbox/internal/web"
)

// serve runs the web version until ctx ends. The port is fixed: which one the
// Docker host publishes is set in the Compose file.
func serve(ctx context.Context) error {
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
	ui.Store, ui.Checks = records, s.Checks
	if err := s.Connect(ctx); err != nil {
		// The UI is still useful, for example to delete the branch in question.
		log.Printf("could not reconnect to the running branches: %v", err)
	}

	srv := &http.Server{Addr: ":8080", Handler: s.Gateway, ReadHeaderTimeout: 10 * time.Second}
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
