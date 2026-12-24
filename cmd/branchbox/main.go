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

options of up:
  --data <file>   start the branch's new databases with this PostgreSQL dump
  --fresh         wipe the branch's databases before starting; the branch's dump,
                  if it has one, is loaded again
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
	cmd, names, fresh, data := args[0], []string(nil), false, ""
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-h" || a == "--help":
			cmd = "help"
		case a == "--fresh" && cmd == "up":
			fresh = true
		case (a == "--data" || strings.HasPrefix(a, "--data=")) && cmd == "up":
			_, file, ok := strings.Cut(a, "=")
			if !ok && i+1 < len(args) {
				i++
				file = args[i]
			}
			if file == "" || (!ok && strings.HasPrefix(file, "-")) {
				return errors.New("--data needs a file: branchbox up <branch> --data <file>")
			}
			data = file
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
		return m.Up(ctx, names[0], fresh, data)
	case "down":
		return m.Down(ctx, names[0])
	case "delete":
		return m.Delete(ctx, names[0])
	default:
		return m.List(ctx)
	}
}
