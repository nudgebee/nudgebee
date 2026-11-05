package diagnostics

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// kubeClient builds an in-cluster client. Reading pods, logs and events needs
// the namespaced Role the services-server chart ships; without it every call
// returns a 403 that the section reports instead of failing the bundle.
//
// Outside a cluster (a developer running the server locally) KUBECONFIG is
// used when set; DIAGNOSTICS_NAMESPACE then names the install to read.
func kubeClient() (kubernetes.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		path := os.Getenv("KUBECONFIG")
		if path == "" {
			return nil, fmt.Errorf("not running in a Kubernetes cluster: %w", err)
		}
		if cfg, err = clientcmd.BuildConfigFromFlags("", path); err != nil {
			return nil, fmt.Errorf("load KUBECONFIG: %w", err)
		}
	}
	return kubernetes.NewForConfig(cfg)
}

// installNamespace is the namespace the server runs in, which is where the
// rest of the install runs too.
func installNamespace(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	b, err := os.ReadFile(serviceAccountNamespaceFile)
	if err != nil {
		return "", fmt.Errorf("cannot determine install namespace: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

type ContainerStatus struct {
	Name                string     `json:"name"`
	Image               string     `json:"image"`
	Ready               bool       `json:"ready"`
	RestartCount        int32      `json:"restart_count"`
	State               string     `json:"state"`
	StateReason         string     `json:"state_reason,omitempty"`
	LastTerminatedAt    *time.Time `json:"last_terminated_at,omitempty"`
	LastTerminateReason string     `json:"last_terminate_reason,omitempty"`
	LastExitCode        *int32     `json:"last_exit_code,omitempty"`
}

type PodStatus struct {
	Name       string            `json:"name"`
	Phase      string            `json:"phase"`
	Node       string            `json:"node,omitempty"`
	StartedAt  *time.Time        `json:"started_at,omitempty"`
	Containers []ContainerStatus `json:"containers"`
}

type EventRecord struct {
	Type     string    `json:"type"`
	Reason   string    `json:"reason"`
	Object   string    `json:"object"`
	Message  string    `json:"message"`
	Count    int32     `json:"count"`
	LastSeen time.Time `json:"last_seen"`
}

type PodsSection struct {
	Namespace string        `json:"namespace"`
	Pods      []PodStatus   `json:"pods"`
	Events    []EventRecord `json:"events"`
	// Kubernetes keeps events for about an hour by default.
	EventsNote string `json:"events_note"`
}

func containerState(s corev1.ContainerState) (string, string) {
	switch {
	case s.Running != nil:
		return "running", ""
	case s.Waiting != nil:
		return "waiting", s.Waiting.Reason
	case s.Terminated != nil:
		return "terminated", s.Terminated.Reason
	}
	return "unknown", ""
}

func toPodStatus(p corev1.Pod) PodStatus {
	ps := PodStatus{Name: p.Name, Phase: string(p.Status.Phase), Node: p.Spec.NodeName, Containers: []ContainerStatus{}}
	if p.Status.StartTime != nil {
		t := p.Status.StartTime.Time
		ps.StartedAt = &t
	}
	images := map[string]string{}
	for _, c := range p.Spec.Containers {
		images[c.Name] = c.Image
	}
	for _, cs := range p.Status.ContainerStatuses {
		state, reason := containerState(cs.State)
		c := ContainerStatus{
			Name: cs.Name, Image: images[cs.Name], Ready: cs.Ready, RestartCount: cs.RestartCount,
			State: state, StateReason: reason,
		}
		if t := cs.LastTerminationState.Terminated; t != nil {
			at := t.FinishedAt.Time
			code := t.ExitCode
			c.LastTerminatedAt, c.LastTerminateReason, c.LastExitCode = &at, t.Reason, &code
		}
		ps.Containers = append(ps.Containers, c)
	}
	return ps
}

func collectPods(ctx context.Context, kc kubernetes.Interface, ns string, maxEvents int) (*PodsSection, []corev1.Pod, error) {
	pods, err := kc.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("list pods: %w", err)
	}
	out := &PodsSection{Namespace: ns, Pods: []PodStatus{}, Events: []EventRecord{},
		EventsNote: "Kubernetes keeps events for about one hour by default; older causes are not here."}
	for _, p := range pods.Items {
		out.Pods = append(out.Pods, toPodStatus(p))
	}
	sort.Slice(out.Pods, func(i, j int) bool { return out.Pods[i].Name < out.Pods[j].Name })

	events, err := kc.CoreV1().Events(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		// Pods are still useful without events.
		out.EventsNote = "events unavailable: " + Redact(err.Error())
		return out, pods.Items, nil
	}
	for _, e := range events.Items {
		last := e.LastTimestamp.Time
		if last.IsZero() {
			last = e.EventTime.Time
		}
		out.Events = append(out.Events, EventRecord{
			Type: e.Type, Reason: e.Reason, Object: e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name,
			Message: Redact(e.Message), Count: e.Count, LastSeen: last,
		})
	}
	sort.Slice(out.Events, func(i, j int) bool { return out.Events[i].LastSeen.After(out.Events[j].LastSeen) })
	if len(out.Events) > maxEvents {
		out.Events = out.Events[:maxEvents]
	}
	return out, pods.Items, nil
}

type ContainerLog struct {
	Pod       string       `json:"pod"`
	Container string       `json:"container"`
	Current   *FilteredLog `json:"current,omitempty"`
	// Previous is the log of the last terminated instance. A crashlooping
	// container's current log is near-empty, so this is where the cause is.
	Previous *FilteredLog `json:"previous,omitempty"`
	Error    string       `json:"error,omitempty"`
}

type LogsSection struct {
	WindowHours int            `json:"window_hours"`
	Containers  []ContainerLog `json:"containers"`
}

type logLimits struct {
	Window      time.Duration
	MaxBytes    int64
	TailLines   int
	MaxProblems int
	Parallel    int
}

// maxLogLines bounds what the API returns per container.
const maxLogLines = 10000

func readLog(ctx context.Context, kc kubernetes.Interface, ns, pod, container string, previous bool, l logLimits) (string, error) {
	// LimitBytes would keep the oldest bytes of the window; the newest are
	// what matters, so read the last lines and trim from the front instead.
	tail := int64(maxLogLines)
	opts := &corev1.PodLogOptions{Container: container, Previous: previous, TailLines: &tail}
	if !previous {
		since := int64(l.Window.Seconds())
		opts.SinceSeconds = &since
	}
	stream, err := kc.CoreV1().Pods(ns).GetLogs(pod, opts).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = stream.Close() }()
	// A hard ceiling in case lines are very long; the newest part is kept.
	b, err := io.ReadAll(io.LimitReader(stream, 4*l.MaxBytes))
	return string(keepNewest(b, l.MaxBytes)), err
}

// keepNewest returns the last max bytes of b, starting at a line boundary.
func keepNewest(b []byte, max int64) []byte {
	if int64(len(b)) <= max {
		return b
	}
	b = b[int64(len(b))-max:]
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		b = b[i+1:]
	}
	return b
}

func collectLogs(ctx context.Context, kc kubernetes.Interface, ns string, pods []corev1.Pod, l logLimits) *LogsSection {
	out := &LogsSection{WindowHours: int(l.Window.Hours()), Containers: []ContainerLog{}}

	type job struct {
		pod       string
		container string
		restarts  int32
	}
	var jobs []job
	for _, p := range pods {
		restarts := map[string]int32{}
		for _, cs := range p.Status.ContainerStatuses {
			restarts[cs.Name] = cs.RestartCount
		}
		for _, c := range p.Spec.Containers {
			jobs = append(jobs, job{pod: p.Name, container: c.Name, restarts: restarts[c.Name]})
		}
	}

	results := make([]ContainerLog, len(jobs))
	sem := make(chan struct{}, l.Parallel)
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func(i int, j job) {
			defer wg.Done()
			cl := ContainerLog{Pod: j.pod, Container: j.container}
			// Queued reads give up as soon as the section times out.
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				cl.Error = ctx.Err().Error()
				results[i] = cl
				return
			}
			raw, err := readLog(ctx, kc, ns, j.pod, j.container, false, l)
			if err != nil {
				cl.Error = Redact(err.Error())
			} else {
				f := FilterLog(raw, l.TailLines, l.MaxProblems)
				cl.Current = &f
			}
			if j.restarts > 0 {
				if prev, err := readLog(ctx, kc, ns, j.pod, j.container, true, l); err == nil {
					f := FilterLog(prev, l.TailLines, l.MaxProblems)
					cl.Previous = &f
				}
			}
			results[i] = cl
		}(i, j)
	}
	wg.Wait()
	out.Containers = append(out.Containers, results...)
	return out
}
