package sys

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// Env is the environment a command reads its inputs from and passes to the
// processes it starts. Set and empty are different, as ${X+set} tells them
// apart in bash.
type Env struct {
	vars map[string]string
}

// NewEnv makes an environment from KEY=value pairs.
func NewEnv(pairs ...string) *Env {
	e := &Env{vars: map[string]string{}}
	for _, kv := range pairs {
		if k, v, ok := strings.Cut(kv, "="); ok {
			e.vars[k] = v
		}
	}
	return e
}

// EnvFromOS is the process environment.
func EnvFromOS() *Env { return NewEnv(os.Environ()...) }

// Get is ${k}: empty when unset.
func (e *Env) Get(k string) string { return e.vars[k] }

// Lookup is the value and whether k is set at all.
func (e *Env) Lookup(k string) (string, bool) {
	v, ok := e.vars[k]
	return v, ok
}

// Default is ${k:-def}.
func (e *Env) Default(k, def string) string {
	if v := e.vars[k]; v != "" {
		return v
	}
	return def
}

// IsSet is [ -n "${k+set}" ].
func (e *Env) IsSet(k string) bool { _, ok := e.vars[k]; return ok }

// Set sets k for this command and every process it starts.
func (e *Env) Set(k, v string) { e.vars[k] = v }

// Unset removes k.
func (e *Env) Unset(k string) { delete(e.vars, k) }

// Environ is the environment as KEY=value pairs, sorted.
func (e *Env) Environ() []string {
	out := make([]string, 0, len(e.vars))
	for k, v := range e.vars {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// Clone is an independent copy.
func (e *Env) Clone() *Env { return NewEnv(e.Environ()...) }

// With is a copy of the environment with extra KEY=value pairs, for one child.
func (e *Env) With(pairs ...string) []string {
	c := e.Clone()
	for _, kv := range pairs {
		if k, v, ok := strings.Cut(kv, "="); ok {
			c.vars[k] = v
		}
	}
	return c.Environ()
}

// ParseEnvFile reads the assignments of a shell file that a script sources,
// such as node.conf or node.env. It accepts what those files hold: blank
// lines, comments, and NAME=value with value bare, 'single-quoted' or
// "double-quoted" with no expansion inside. Anything else is an error rather
// than a guess at what bash would do with it.
func ParseEnvFile(data string) ([][2]string, error) {
	var out [][2]string
	for i, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok || !isName(k) {
			return nil, fmt.Errorf("line %d: not an assignment: %s", i+1, line)
		}
		switch {
		case len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'':
			v = v[1 : len(v)-1]
		case len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"':
			v = v[1 : len(v)-1]
			if strings.ContainsAny(v, "$`\\\"") {
				return nil, fmt.Errorf("line %d: %s: expansion in a value is not supported", i+1, k)
			}
		default:
			if strings.ContainsAny(v, " \t'\"$`\\;&|<>()") {
				return nil, fmt.Errorf("line %d: %s: unsupported characters in a bare value", i+1, k)
			}
		}
		out = append(out, [2]string{k, v})
	}
	return out, nil
}

func isName(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		if c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}
