package box

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// command builds a child process that is interrupted, not killed, on Ctrl-C.
func command(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, name, args...)
	c.Dir = dir
	c.Cancel = func() error { return c.Process.Signal(os.Interrupt) }
	c.WaitDelay = 15 * time.Second
	return c
}

// output runs a command and returns its standard output. The error carries
// what the command wrote to standard error.
func output(ctx context.Context, dir, name string, args ...string) (string, error) {
	return outputIn(ctx, nil, dir, name, args...)
}

func outputIn(ctx context.Context, in io.Reader, dir, name string, args ...string) (string, error) {
	c := command(ctx, dir, name, args...)
	var out, errb bytes.Buffer
	c.Stdin, c.Stdout, c.Stderr = in, &out, &errb
	if err := c.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", fmt.Errorf("%s is not installed or not in PATH", name)
		}
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return "", errors.New(msg)
		}
		return "", fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return strings.TrimSpace(out.String()), nil
}

func docker(ctx context.Context, args ...string) (string, error) {
	return output(ctx, "", "docker", args...)
}

// lines lists the non-empty lines of a docker command's output.
func lines(ctx context.Context, args ...string) ([]string, error) {
	out, err := docker(ctx, args...)
	return strings.Fields(out), err
}
