package executors_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"nudgebee/runbook/config"
	"nudgebee/runbook/internal/tasks/scripting/executors"
	"nudgebee/runbook/internal/tasks/testutils"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// runAndCaptureJob runs Execute against a fake cluster that stops at Job
// creation and returns the captured Job. openShift marks the cluster as
// OpenShift by advertising its SecurityContextConstraints API in discovery.
func runAndCaptureJob(t *testing.T, openShift bool) *batchv1.Job {
	t.Helper()
	return captureJob(t, openShift, executors.ExecutionConfig{Script: "echo ok", Language: "bash"})
}

func captureJob(t *testing.T, openShift bool, cfg executors.ExecutionConfig) *batchv1.Job {
	t.Helper()
	client := fake.NewSimpleClientset()
	if openShift {
		client.Discovery().(*fakediscovery.FakeDiscovery).Resources = []*metav1.APIResourceList{{
			GroupVersion: "security.openshift.io/v1",
			APIResources: []metav1.APIResource{{Name: "securitycontextconstraints"}},
		}}
	}
	stop := errors.New("job spec captured")
	var job *batchv1.Job
	client.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
		job = action.(ktesting.CreateAction).GetObject().(*batchv1.Job)
		return true, nil, stop
	})
	executor := &executors.KubernetesExecutor{Client: client, Namespace: "nudgebee"}
	ctx := testutils.NewTestTaskContext("tenant", "account", "user", slog.Default())
	_, err := executor.Execute(ctx, cfg)
	require.ErrorIs(t, err, stop)
	require.NotNil(t, job)
	return job
}

// On vanilla Kubernetes the container pins the non-root UID 1000.
func TestKubernetesExecutorPinsRunAsUserOffOpenShift(t *testing.T) {
	sc := runAndCaptureJob(t, false).Spec.Template.Spec.Containers[0].SecurityContext
	require.NotNil(t, sc.RunAsUser)
	require.Equal(t, int64(1000), *sc.RunAsUser)
}

// On OpenShift the UID is left unset: restricted-v2 assigns one from the
// namespace range and rejects a pod that pins a UID outside it. The rest of the
// hardening must stay in place.
func TestKubernetesExecutorOmitsRunAsUserOnOpenShift(t *testing.T) {
	sc := runAndCaptureJob(t, true).Spec.Template.Spec.Containers[0].SecurityContext
	require.Nil(t, sc.RunAsUser)
	require.NotNil(t, sc.AllowPrivilegeEscalation)
	require.False(t, *sc.AllowPrivilegeEscalation)
	require.NotNil(t, sc.ReadOnlyRootFilesystem)
	require.True(t, *sc.ReadOnlyRootFilesystem)
	require.Contains(t, sc.Capabilities.Drop, corev1.Capability("ALL"))
}

func TestKubernetesExecutorImagePullSecret(t *testing.T) {
	original := config.Config.ScriptExecutorImagePullSecret
	t.Cleanup(func() { config.Config.ScriptExecutorImagePullSecret = original })

	config.Config.ScriptExecutorImagePullSecret = ""
	require.Empty(t, runAndCaptureJob(t, false).Spec.Template.Spec.ImagePullSecrets)

	config.Config.ScriptExecutorImagePullSecret = "nudgebee-registry-secret"
	require.Equal(t,
		[]corev1.LocalObjectReference{{Name: "nudgebee-registry-secret"}},
		runAndCaptureJob(t, false).Spec.Template.Spec.ImagePullSecrets)
}

// A container's Command replaces the image's ENTRYPOINT, so the runner's
// entrypoint has to be named in it. Other images do not have that file.
func TestKubernetesExecutorRunsThroughRunnerEntrypoint(t *testing.T) {
	original := config.Config.ScriptExecutorImage
	t.Cleanup(func() { config.Config.ScriptExecutorImage = original })
	config.Config.ScriptExecutorImage = "registry.example.com/nudgebee-debug:1"

	script := []string{"bash", "/workspace/script.sh"}
	viaEntrypoint := append([]string{"/usr/local/bin/entrypoint.sh"}, script...)
	for image, want := range map[string][]string{
		"":                                      viaEntrypoint,
		"registry.example.com/nudgebee-debug:1": viaEntrypoint,
		"registry.example.com/custom:1":         script,
	} {
		job := captureJob(t, false, executors.ExecutionConfig{Script: "echo ok", Language: "bash", K8sImage: image})
		require.Equal(t, want, job.Spec.Template.Spec.Containers[0].Command, "image %q", image)
	}
}

func TestKubernetesExecutorJobHasNoAmbientCredentials(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopAtJob := errors.New("job spec captured")
	var job *batchv1.Job
	client.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
		job = action.(ktesting.CreateAction).GetObject().(*batchv1.Job)
		return true, nil, stopAtJob
	})

	executor := &executors.KubernetesExecutor{Client: client, Namespace: "nudgebee"}
	ctx := testutils.NewTestTaskContext("tenant", "account", "user", slog.Default())
	_, err := executor.Execute(ctx, executors.ExecutionConfig{
		Script:   "echo ok",
		Language: "bash",
		Env:      map[string]string{"AWS_EC2_METADATA_DISABLED": "false"},
	})
	require.ErrorIs(t, err, stopAtJob)
	require.NotNil(t, job)
	require.Equal(t, "workflow-script", job.Labels["nudgebee.io/workload"])
	require.Equal(t, "workflow-script", job.Spec.Template.Labels["nudgebee.io/workload"])

	pod := job.Spec.Template.Spec
	require.NotNil(t, pod.AutomountServiceAccountToken)
	require.False(t, *pod.AutomountServiceAccountToken)
	require.NotNil(t, pod.EnableServiceLinks)
	require.False(t, *pod.EnableServiceLinks)
	require.False(t, pod.HostNetwork)
	require.False(t, pod.HostPID)
	require.False(t, pod.HostIPC)
	require.Len(t, pod.Containers, 1)
	var metadataDisabled string
	for _, env := range pod.Containers[0].Env {
		if env.Name == "AWS_EC2_METADATA_DISABLED" {
			metadataDisabled = env.Value
		}
	}
	require.Equal(t, "true", metadataDisabled)
	require.NotEmpty(t, pod.Containers[0].EnvFrom)
	require.NotNil(t, pod.Containers[0].EnvFrom[0].SecretRef)
	require.NotEmpty(t, pod.Containers[0].EnvFrom[0].SecretRef.Name)
}

var errStopAtJob = errors.New("stopped at job creation")

// envSizeRun runs Execute with env against a fake cluster that stops at Job
// creation, and reports whether any ConfigMap or Secret was created.
func envSizeRun(t *testing.T, env map[string]string) (bool, error) {
	t.Helper()
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errStopAtJob
	})
	executor := &executors.KubernetesExecutor{Client: client, Namespace: "nudgebee"}
	ctx := testutils.NewTestTaskContext("tenant", "account", "user", slog.Default())
	_, err := executor.Execute(ctx, executors.ExecutionConfig{Script: "echo ok", Language: "bash", Env: env})

	cms, listErr := client.CoreV1().ConfigMaps("nudgebee").List(ctx.GetContext(), metav1.ListOptions{})
	require.NoError(t, listErr)
	secrets, listErr := client.CoreV1().Secrets("nudgebee").List(ctx.GetContext(), metav1.ListOptions{})
	require.NoError(t, listErr)
	return len(cms.Items) > 0 || len(secrets.Items) > 0, err
}

func TestKubernetesExecutorEnvVarSizeLimit(t *testing.T) {
	const limit = 128 * 1024 // MAX_ARG_STRLEN, counting "KEY=VALUE" and its NUL
	key := "BIG_VAR"
	atLimit := strings.Repeat("a", limit-len(key)-2)

	// Exactly at the limit: the run proceeds to Job creation.
	_, err := envSizeRun(t, map[string]string{key: atLimit})
	require.ErrorIs(t, err, errStopAtJob)

	// One byte over: refused before anything is created, naming the variable.
	created, err := envSizeRun(t, map[string]string{key: atLimit + "a"})
	require.Error(t, err)
	require.NotErrorIs(t, err, errStopAtJob)
	require.Contains(t, err.Error(), `"BIG_VAR"`)
	require.Contains(t, err.Error(), "131073 bytes")
	require.False(t, created, "no ConfigMap or Secret is created for a refused run")
}

func TestKubernetesExecutorEnvTotalSizeLimit(t *testing.T) {
	// Each variable fits, but together they exceed a Secret's 1 MiB.
	env := map[string]string{}
	for i := 0; i < 9; i++ {
		env[fmt.Sprintf("VAR_%d", i)] = strings.Repeat("a", 120*1024)
	}
	created, err := envSizeRun(t, env)
	require.Error(t, err)
	require.NotErrorIs(t, err, errStopAtJob)
	require.Contains(t, err.Error(), "environment variables total")
	require.False(t, created)
}

// OpenShift refuses an owner reference that sets blockOwnerDeletion unless the
// caller may update the owner's finalizers, which the chart's role may not.
func TestKubernetesExecutorOwnerReferenceNeedsNoFinalizerRights(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "jobs", func(action ktesting.Action) (bool, runtime.Object, error) {
		job := action.(ktesting.CreateAction).GetObject().(*batchv1.Job)
		job.UID = "job-uid"
		return true, job, nil
	})
	owners := map[string][]metav1.OwnerReference{}
	client.PrependReactor("patch", "*", func(action ktesting.Action) (bool, runtime.Object, error) {
		patch := action.(ktesting.PatchAction)
		var body metav1.PartialObjectMetadata
		require.NoError(t, json.Unmarshal(patch.GetPatch(), &body))
		owners[patch.GetResource().Resource] = body.OwnerReferences
		if len(owners) == 2 {
			cancel()
		}
		return false, nil, nil
	})

	executor := &executors.KubernetesExecutor{Client: client, Namespace: "nudgebee"}
	taskCtx := testutils.NewTestTaskContextWithContext(ctx, "tenant", "account", "user", slog.Default())
	_, err := executor.Execute(taskCtx, executors.ExecutionConfig{Script: "echo ok", Language: "bash"})
	require.ErrorIs(t, err, context.Canceled)

	for _, resource := range []string{"secrets", "configmaps"} {
		require.Len(t, owners[resource], 1, resource)
		owner := owners[resource][0]
		require.Equal(t, "Job", owner.Kind)
		require.EqualValues(t, "job-uid", owner.UID)
		require.Nil(t, owner.BlockOwnerDeletion, resource)
	}
}
