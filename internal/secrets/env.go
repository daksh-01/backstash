package secrets

import (
	"context"
	"os"
	"strings"
)

// Env reads secrets from the process environment, for pods that get them from a Kubernetes Secret
// through envFrom or secretKeyRef. The path is ignored: every variable is a candidate, and callers
// only ever Get the names they need.
type Env struct{}

// Read implements Source.
func (Env) Read(context.Context, string) (map[string]string, error) {
	out := map[string]string{}
	for _, kv := range os.Environ() {
		if name, val, ok := strings.Cut(kv, "="); ok {
			out[name] = val
		}
	}
	return out, nil
}
