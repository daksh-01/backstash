// Package execx runs external tools (pg_dump, docker, redis-cli, tar). Targets depend on the
// Runner interface so their command lines can be tested without any of those installed.
package execx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// Cmd is one process to run. Env holds extra KEY=VALUE pairs on top of our own environment,
// which is how passwords reach tools without ever appearing in argv.
type Cmd struct {
	Name string
	Args []string
	Env  []string
	// Secret holds KEY=VALUE pairs that InPod delivers over stdin instead of argv. Values must not
	// contain a newline. Other runners ignore it, so only set it for commands that go through InPod.
	Secret []string
	Stdin  io.Reader
	Stdout io.Writer
}

// InContainer rewrites c to run inside a container through `docker exec`. Every variable in c.Env
// is forwarded by name (`-e NAME`), so values reach the container without ever appearing in argv.
// `-i` is added only when c has stdin.
func InContainer(container string, cmd Cmd) Cmd {
	args := []string{"exec"}
	if cmd.Stdin != nil {
		args = append(args, "-i")
	}
	for _, kv := range cmd.Env {
		name, _, _ := strings.Cut(kv, "=")
		args = append(args, "-e", name)
	}
	args = append(args, container, cmd.Name)
	return Cmd{Name: "docker", Args: append(args, cmd.Args...), Env: cmd.Env, Stdin: cmd.Stdin, Stdout: cmd.Stdout}
}

// InPod rewrites c to run inside a Kubernetes pod through `kubectl exec`. kubectl cannot forward
// the caller's environment, so c.Env is passed through `env NAME=VALUE` in argv, where it is visible
// to `ps` on this host: callers must not put secrets in c.Env. Put them in c.Secret instead: they are
// written as the first lines of stdin and a small `sh` wrapper reads them into the environment, so
// the pod needs `sh` and the values never reach argv. `-i` is added when c has stdin or secrets.
// container and kubeconfig may be empty; with no kubeconfig kubectl uses the pod's ServiceAccount.
func InPod(namespace, pod, container, kubeconfig string, cmd Cmd) Cmd {
	var args []string
	if kubeconfig != "" {
		args = append(args, "--kubeconfig", kubeconfig)
	}
	args = append(args, "exec")
	stdin := cmd.Stdin
	if len(cmd.Secret) > 0 {
		var lines strings.Builder
		for _, kv := range cmd.Secret {
			lines.WriteString(strings.SplitN(kv, "=", 2)[1] + "\n")
		}
		if stdin != nil {
			stdin = io.MultiReader(strings.NewReader(lines.String()), stdin)
		} else {
			stdin = strings.NewReader(lines.String())
		}
	}
	if stdin != nil {
		args = append(args, "-i")
	}
	args = append(args, "-n", namespace)
	if container != "" {
		args = append(args, "-c", container)
	}
	args = append(args, pod, "--")
	if len(cmd.Env) > 0 {
		args = append(args, "env")
		args = append(args, cmd.Env...)
	}
	if len(cmd.Secret) > 0 {
		var script strings.Builder
		for _, kv := range cmd.Secret {
			name, _, _ := strings.Cut(kv, "=")
			script.WriteString("IFS= read -r " + name + "; export " + name + "; ")
		}
		script.WriteString(`exec "$@"`)
		args = append(args, "sh", "-c", script.String(), "sh")
	}
	args = append(args, cmd.Name)
	return Cmd{Name: "kubectl", Args: append(args, cmd.Args...), Stdin: stdin, Stdout: cmd.Stdout}
}

// Runner runs a Cmd. A non-nil error already carries the tool's stderr.
type Runner interface {
	Run(ctx context.Context, cmd Cmd) error
}

// Exec is the real Runner.
type Exec struct{}

const maxStderrBytes = 16 << 10

func (Exec) Run(ctx context.Context, cmd Cmd) error {
	proc := exec.CommandContext(ctx, cmd.Name, cmd.Args...)
	proc.Env = append(os.Environ(), cmd.Env...)
	proc.Stdin, proc.Stdout = cmd.Stdin, cmd.Stdout
	stderr := &capped{max: maxStderrBytes}
	proc.Stderr = stderr

	err := proc.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exitErr):
		return fmt.Errorf("%s failed (exit %d): %s", cmd.Name, exitErr.ExitCode(), strings.TrimSpace(stderr.String()))
	default:
		return fmt.Errorf("could not run %s (is it installed?): %w", cmd.Name, err)
	}
}

// capped collects up to max bytes from stderr and silently discards the rest.
// It is used to capture tool error output without letting a runaway process
// exhaust memory.
type capped struct {
	buf bytes.Buffer
	max int
}

func (limiter *capped) Write(payload []byte) (int, error) {
	remaining := limiter.max - limiter.buf.Len()
	if remaining > 0 {
		if len(payload) > remaining {
			payload = payload[:remaining]
		}
		limiter.buf.Write(payload)
	}
	return len(payload), nil
}

func (limiter *capped) String() string { return limiter.buf.String() }

// Fake records every call and lets a test script the result.
type Fake struct {
	Calls   []Cmd
	Handler func(Cmd) error // may write to c.Stdout; nil means succeed silently
}

func (fake *Fake) Run(_ context.Context, cmd Cmd) error {
	fake.Calls = append(fake.Calls, cmd)
	if fake.Handler != nil {
		return fake.Handler(cmd)
	}
	return nil
}
