package target

import (
	"context"
	"fmt"
	"strings"
	"time"

	"backstash/internal/config"
	"backstash/internal/execx"
)

const waitRetryEvery = 5 * time.Second

// WaitPod blocks until the Postgres pod is Ready or timeout passes. On a fresh cluster the pod may
// not exist yet (kubectl wait fails at once with NotFound), so that case is retried until the deadline.
func (deps Deps) WaitPod(ctx context.Context, pg *config.PostgresTarget, timeout time.Duration) error {
	sleep := deps.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	deadline := deps.now().Add(timeout)
	for {
		remaining := max(deadline.Sub(deps.now()), time.Second)
		args := []string{"wait", "--for=condition=Ready", "pod/" + pg.Pod, "-n", pg.Namespace,
			fmt.Sprintf("--timeout=%ds", int(remaining.Seconds()))}
		if pg.Kubeconfig != "" {
			args = append([]string{"--kubeconfig", pg.Kubeconfig}, args...)
		}
		err := deps.Run.Run(ctx, execx.Cmd{Name: "kubectl", Args: args})
		if err == nil {
			return nil
		}
		if !strings.Contains(err.Error(), "NotFound") && !strings.Contains(err.Error(), "not found") || !deps.now().Before(deadline) {
			return fmt.Errorf("pod %s/%s is not ready: %w", pg.Namespace, pg.Pod, err)
		}
		sleep(waitRetryEvery)
	}
}
