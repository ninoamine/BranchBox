package repos

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Setting is one line of an .env file. The value is kept as it was written,
// quotes included, because Docker Compose is what reads it.
type Setting struct{ Name, Value string }

var settingName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseSettings reads the text of an .env file.
func ParseSettings(text string) ([]Setting, error) {
	var out []Setting
	n := 0
	for l := range strings.Lines(text) {
		n++
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		name, value, ok := strings.Cut(strings.TrimPrefix(l, "export "), "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || !settingName.MatchString(name) {
			return nil, fmt.Errorf("line %d of the settings is not in the form NAME=value", n)
		}
		if value != "" && strings.Contains(`"'`, value[:1]) && !closed(value) {
			return nil, fmt.Errorf("line %d of the settings (%s) has a quote that does not end on that line", n, name)
		}
		out = set(out, Setting{name, value})
	}
	return out, nil
}

// closed reports whether the quote that starts a value also ends in it.
func closed(value string) bool {
	quote := value[0]
	for i := 1; i < len(value); i++ {
		switch value[i] {
		case '\\':
			i++
		case quote:
			return true
		}
	}
	return false
}

func set(list []Setting, s Setting) []Setting {
	if i := slices.IndexFunc(list, func(o Setting) bool { return o.Name == s.Name }); i >= 0 {
		list[i] = s
		return list
	}
	return append(list, s)
}
