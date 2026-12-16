package main

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
)

// Stays under the startup probe's 300s budget in the workflow-server chart.
const temporalStartupWait = 3 * time.Minute

// waitForTemporal dials until the client connects and ready passes, so a pod
// started alongside Temporal waits for it instead of exiting. The worker
// cannot start until its namespace exists, which is why ready checks it.
func waitForTemporal(wait, backoff time.Duration, dial func() (client.Client, error), ready func(context.Context, client.Client) error) (client.Client, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for attempt := 1; ; attempt++ {
		c, err := dial()
		if err == nil {
			checkCtx, checkCancel := context.WithTimeout(ctx, 10*time.Second)
			err = ready(checkCtx, c)
			checkCancel()
			if err == nil {
				return c, nil
			}
			c.Close()
		}
		slog.Warn("Temporal not ready, retrying", "attempt", attempt, "retry_in", backoff, "error", err)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

// namespaceReady waits only while the namespace is missing or Temporal is not
// serving yet; any other error, such as a key without describe rights, is left
// for the worker to report.
func namespaceReady(namespace string) func(context.Context, client.Client) error {
	namespace = cmp.Or(namespace, client.DefaultNamespace)
	return func(ctx context.Context, c client.Client) error {
		_, err := c.WorkflowService().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Namespace: namespace})
		if err == nil || !notReadyYet(err) {
			return nil
		}
		return err
	}
}

func notReadyYet(err error) bool {
	var (
		namespaceNotFound *serviceerror.NamespaceNotFound
		notFound          *serviceerror.NotFound
		unavailable       *serviceerror.Unavailable
		deadline          *serviceerror.DeadlineExceeded
	)
	return errors.As(err, &namespaceNotFound) || errors.As(err, &notFound) ||
		errors.As(err, &unavailable) || errors.As(err, &deadline) ||
		errors.Is(err, context.DeadlineExceeded)
}
