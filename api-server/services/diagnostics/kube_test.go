package diagnostics

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestCollectPodsAndLogs(t *testing.T) {
	now := metav1.NewTime(time.Now())
	kc := fake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "services-server-1", Namespace: "nb"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "example.com/api:1.2.3"}}},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: "api", Ready: false, RestartCount: 3,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
					LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						Reason: "OOMKilled", ExitCode: 137, FinishedAt: now,
					}},
				}},
			},
		},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other-ns-pod", Namespace: "default"}},
		&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "e1", Namespace: "nb"},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "services-server-1"},
			Type:           "Warning", Reason: "BackOff", Message: "Back-off restarting, token=abcdef123456", Count: 5, LastTimestamp: now,
		},
	)

	section, pods, err := collectPods(context.Background(), kc, "nb", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(section.Pods) != 1 || section.Pods[0].Name != "services-server-1" {
		t.Fatalf("pods = %+v", section.Pods)
	}
	c := section.Pods[0].Containers[0]
	if c.Image != "example.com/api:1.2.3" || c.State != "waiting" || c.StateReason != "CrashLoopBackOff" ||
		c.LastTerminateReason != "OOMKilled" || *c.LastExitCode != 137 {
		t.Errorf("container = %+v", c)
	}
	if len(section.Events) != 1 || section.Events[0].Message != "Back-off restarting, token=[REDACTED]" {
		t.Errorf("events = %+v", section.Events)
	}

	logs := collectLogs(context.Background(), kc, "nb", pods, logLimits{
		Window: time.Hour, MaxBytes: 1 << 20, TailLines: 10, MaxProblems: 10, Parallel: 2,
	})
	if len(logs.Containers) != 1 {
		t.Fatalf("logs = %+v", logs.Containers)
	}
	cl := logs.Containers[0]
	// The fake client serves "fake logs" for any request; restarts > 0 means
	// the previous instance is read too.
	if cl.Current == nil || cl.Previous == nil || cl.Error != "" {
		t.Errorf("container log = %+v", cl)
	}
}

func TestKeepNewest(t *testing.T) {
	b := []byte("old line 1\nold line 2\nnew line 3\n")
	if got := string(keepNewest(b, 15)); got != "new line 3\n" {
		t.Errorf("got %q", got)
	}
	if got := string(keepNewest(b, 1000)); got != string(b) {
		t.Errorf("got %q", got)
	}
}
