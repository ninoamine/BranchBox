// Command branchbox gives every Git branch its own disposable environment.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/ninoamine/branchbox/internal/box"
)

const usage = `BranchBox gives every Git branch its own disposable environment.

usage:
  branchbox up <branch> [--fresh]   build and start the branch's latest local commit
  branchbox list                    show every environment
  branchbox down <branch>           remove the containers, keep the databases
  branchbox delete <branch>         remove everything, databases included
  branchbox data load <file>        start new branches with a copy of this PostgreSQL dump
  branchbox data remove             start new branches empty again

--fresh wipes the branch's databases before starting, and loads the data again.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("missing command")
	}
	cmd, names, fresh := args[0], []string(nil), false
	for _, a := range args[1:] {
		switch {
		case a == "-h" || a == "--help":
			cmd = "help"
		case a == "--fresh" && cmd == "up":
			fresh = true
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("unknown option %q for %s", a, cmd)
		default:
			names = append(names, a)
		}
	}
	want := map[string]int{"up": 1, "down": 1, "delete": 1, "list": 0}
	switch cmd {
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	case "up", "down", "delete", "list":
		if len(names) != want[cmd] {
			if want[cmd] == 1 {
				return fmt.Errorf("usage: branchbox %s <branch>", cmd)
			}
			return fmt.Errorf("%s takes no arguments", cmd)
		}
	case "data":
		load := len(names) == 2 && names[0] == "load"
		if !load && !(len(names) == 1 && names[0] == "remove") {
			return errors.New("usage: branchbox data load <file>, or: branchbox data remove")
		}
	default:
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("unknown command %q", cmd)
	}

	m, err := box.NewManager(os.Stdout, os.Stderr)
	if err != nil {
		return err
	}
	switch cmd {
	case "up":
		return m.Up(ctx, names[0], fresh)
	case "down":
		return m.Down(ctx, names[0])
	case "delete":
		return m.Delete(ctx, names[0])
	case "data":
		if names[0] == "load" {
			return m.LoadData(ctx, names[1])
		}
		return m.RemoveData(ctx)
	default:
		return m.List(ctx)
	}
}
