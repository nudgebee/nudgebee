package system

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"go.temporal.io/sdk/workflow"
)

const (
	JobActivityName = "SystemJobActivity"
	// jobSchedulePrefix names the schedules of registered jobs, so ones no longer
	// registered are deleted like retired cron triggers.
	jobSchedulePrefix = "system-job-"
)

// Job is a schedule an extension adds to the system queue: Run is called on
// every tick of Cron, within Timeout, on one worker. It returns how many items
// it handled, shown as the workflow result.
type Job struct {
	Name    string
	Cron    string
	Timeout time.Duration
	Run     func(ctx context.Context) (int, error)
}

var (
	jobsMu sync.RWMutex
	jobs   = map[string]Job{}
)

// RegisterJob adds a job. Call it from an init function; EnsureSchedules
// creates its schedule.
func RegisterJob(j Job) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	jobs[j.Name] = j
}

func registeredJobs() []Job {
	jobsMu.RLock()
	defer jobsMu.RUnlock()
	out := make([]Job, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}

func jobScheduleID(name string) string { return jobSchedulePrefix + name }

// SystemJobWorkflow runs a registered job once.
func SystemJobWorkflow(ctx workflow.Context, name string, timeout time.Duration) (int, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: timeout})
	var handled int
	err := workflow.ExecuteActivity(ctx, JobActivityName, name).Get(ctx, &handled)
	return handled, err
}

// SystemJobActivity runs the job registered under name.
func (a *SystemActivities) SystemJobActivity(ctx context.Context, name string) (int, error) {
	jobsMu.RLock()
	j, ok := jobs[name]
	jobsMu.RUnlock()
	if !ok {
		return 0, fmt.Errorf("system job %q is not registered on this server", name)
	}
	return j.Run(ctx)
}
