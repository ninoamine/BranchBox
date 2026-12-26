package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ninoamine/branchbox/internal/box"
)

func TestParse(t *testing.T) {
	for line, want := range map[string]call{
		"up b --data=x --fresh":       {cmd: "up", names: []string{"b"}, up: box.UpOptions{Data: "x", Fresh: true}},
		"up --from a b":               {cmd: "up", names: []string{"b"}, up: box.UpOptions{From: "a"}},
		"logs b":                      {cmd: "logs", names: []string{"b"}},
		"logs b db -f --tail 5":       {cmd: "logs", names: []string{"b", "db"}, logs: box.LogsOptions{Service: "db", Follow: true, Tail: "5"}},
		"exec b db psql -h x --fresh": {cmd: "exec", names: []string{"b", "db"}, exec: []string{"psql", "-h", "x", "--fresh"}},
		"exec b db -- ls -- -f":       {cmd: "exec", names: []string{"b", "db"}, exec: []string{"ls", "--", "-f"}},
		"exec --help":                 {cmd: "help"},
	} {
		got, err := parse(strings.Fields(line))
		if err != nil || !reflect.DeepEqual(*got, want) {
			t.Errorf("%s: got %+v, %v", line, got, err)
		}
	}
	for _, line := range []string{
		"up", "up b --data", "up b --from --fresh", "up b -f", "list b",
		"logs", "logs b db x", "logs b --tail", "logs b --tail x", "logs b --tail -1", "logs b --fresh",
		"exec b", "exec b db", "exec b db --", "exec -f b db ls",
	} {
		if got, err := parse(strings.Fields(line)); err == nil {
			t.Errorf("%s: accepted as %+v", line, got)
		}
	}
}
