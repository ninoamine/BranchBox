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
  branchbox up <branch> [options]   build and start the branch's latest local commit
  branchbox list                    show every environment
  branchbox down <branch>           remove the containers, keep the databases
  branchbox delete <branch>         remove everything, databases included
  branchbox serve                   run the web version, inside its own container

options of up:
  --data <file>   start the branch's new databases with this PostgreSQL dump
  --from <branch> start them with a copy of another running branch's PostgreSQL
  --fresh         wipe the branch's databases before starting; the data it was
                  given with --data or --from, if any, is loaded again
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) == 2 && os.Args[1] == "serve" {
		if err := serve(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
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
	cmd, names, opts := args[0], []string(nil), box.UpOptions{}
	for i := 1; i < len(args); i++ {
		a := args[i]
		name, value, hasValue := strings.Cut(a, "=")
		switch {
		case a == "-h" || a == "--help":
			cmd = "help"
		case a == "--fresh" && cmd == "up":
			opts.Fresh = true
		case (name == "--data" || name == "--from") && cmd == "up":
			if !hasValue && i+1 < len(args) {
				i++
				value = args[i]
			}
			if value == "" || (!hasValue && strings.HasPrefix(value, "-")) {
				if name == "--data" {
					return errors.New("--data needs a file: branchbox up <branch> --data <file>")
				}
				return errors.New("--from needs a branch: branchbox up <branch> --from <other branch>")
			}
			if name == "--data" {
				opts.Data = value
			} else {
				opts.From = value
			}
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
		return m.Up(ctx, names[0], opts)
	case "down":
		return m.Down(ctx, names[0])
	case "delete":
		return m.Delete(ctx, names[0])
	default:
		return m.List(ctx)
	}
}
