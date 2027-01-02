// Command branchbox gives every Git branch its own disposable environment.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/ninoamine/branchbox/internal/box"
)

const usage = `BranchBox gives every Git branch its own disposable environment.

usage:
  branchbox up <branch> [options]   build and start the branch's latest local commit
  branchbox list                    show every environment
  branchbox logs <branch> [service] [options]
                                    show what the services print
  branchbox exec <branch> <service> <command> [arguments]
                                    run a command inside a running service
  branchbox down <branch>           remove the containers, keep the databases
  branchbox delete <branch>         remove everything, databases included
  branchbox serve                   run the web version, inside its own container
  branchbox reset-password          give the web version's account a new password

options of up:
  --data <file>   start the branch's new databases with this PostgreSQL dump
  --from <branch> start them with a copy of another running branch's PostgreSQL
  --fresh         wipe the branch's databases before starting; the data it was
                  given with --data or --from, if any, is loaded again

options of logs:
  -f, --follow    keep printing new lines, until Ctrl-C
  --tail <n>      only the last n lines of each service
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) == 2 {
		if do := map[string]func(context.Context) error{"serve": serve, "reset-password": resetPassword}[os.Args[1]]; do != nil {
			if err := do(ctx); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			return
		}
	}
	if err := run(ctx, os.Args[1:]); err != nil {
		if exit := (box.ExitError{}); errors.As(err, &exit) {
			os.Exit(exit.Code) // the command inside the service has said why
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// call is a parsed command line.
type call struct {
	cmd   string
	names []string // branch and service
	exec  []string // the command to run inside the service
	up    box.UpOptions
	logs  box.LogsOptions
}

func parse(args []string) (*call, error) {
	c := &call{cmd: args[0]}
	for i := 1; i < len(args); i++ {
		a := args[i]
		if c.cmd == "exec" && len(c.names) == 2 {
			// All that follows belongs to the command, its options included.
			if a == "--" {
				i++
			}
			c.exec = args[i:]
			break
		}
		name, value, hasValue := strings.Cut(a, "=")
		// next takes the value of an option from the next argument if needed.
		next := func(usage string) error {
			if !hasValue && i+1 < len(args) {
				i++
				value = args[i]
			}
			if value == "" || (!hasValue && strings.HasPrefix(value, "-")) {
				return errors.New(usage)
			}
			return nil
		}
		switch {
		case a == "-h" || a == "--help":
			c.cmd = "help"
		case a == "--fresh" && c.cmd == "up":
			c.up.Fresh = true
		case name == "--data" && c.cmd == "up":
			if err := next("--data needs a file: branchbox up <branch> --data <file>"); err != nil {
				return nil, err
			}
			c.up.Data = value
		case name == "--from" && c.cmd == "up":
			if err := next("--from needs a branch: branchbox up <branch> --from <other branch>"); err != nil {
				return nil, err
			}
			c.up.From = value
		case (a == "-f" || a == "--follow") && c.cmd == "logs":
			c.logs.Follow = true
		case name == "--tail" && c.cmd == "logs":
			const usage = "--tail needs a number of lines: branchbox logs <branch> --tail 50"
			if err := next(usage); err != nil {
				return nil, err
			}
			if _, err := strconv.ParseUint(value, 10, 31); err != nil {
				return nil, errors.New(usage)
			}
			c.logs.Tail = value
		case strings.HasPrefix(a, "-"):
			return nil, fmt.Errorf("unknown option %q for %s", a, c.cmd)
		default:
			c.names = append(c.names, a)
		}
	}
	n := len(c.names)
	switch c.cmd {
	case "help", "-h", "--help":
		c.cmd = "help"
	case "up", "down", "delete":
		if n != 1 {
			return nil, fmt.Errorf("usage: branchbox %s <branch>", c.cmd)
		}
	case "list":
		if n != 0 {
			return nil, errors.New("list takes no arguments")
		}
	case "logs":
		if n != 1 && n != 2 {
			return nil, errors.New("usage: branchbox logs <branch> [service] [--follow] [--tail <n>]")
		}
		if n == 2 {
			c.logs.Service = c.names[1]
		}
	case "exec":
		if len(c.exec) == 0 {
			return nil, errors.New("usage: branchbox exec <branch> <service> <command> [arguments]")
		}
	default:
		fmt.Fprint(os.Stderr, usage)
		return nil, fmt.Errorf("unknown command %q", c.cmd)
	}
	return c, nil
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("missing command")
	}
	c, err := parse(args)
	if err != nil {
		return err
	}
	if c.cmd == "help" {
		fmt.Print(usage)
		return nil
	}
	m, err := box.NewManager(os.Stdout, os.Stderr)
	if err != nil {
		return err
	}
	switch c.cmd {
	case "up":
		return m.Up(ctx, c.names[0], c.up)
	case "logs":
		return m.Logs(ctx, c.names[0], c.logs)
	case "exec":
		return m.Exec(ctx, c.names[0], c.names[1], os.Stdin, c.exec...)
	case "down":
		return m.Down(ctx, c.names[0])
	case "delete":
		return m.Delete(ctx, c.names[0])
	default:
		return m.List(ctx)
	}
}
