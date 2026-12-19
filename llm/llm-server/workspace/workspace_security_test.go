package workspace

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
)

func TestApplyWorkspaceSecurityDefaults(t *testing.T) {
	t.Parallel()

	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "workspace-init"}},
			Containers:     []corev1.Container{{Name: "workspace-server"}},
		},
	}

	applyWorkspaceSecurityDefaults(pod, false)

	require.NotNil(t, pod.Spec.AutomountServiceAccountToken)
	require.False(t, *pod.Spec.AutomountServiceAccountToken)
	require.NotNil(t, pod.Spec.EnableServiceLinks)
	require.False(t, *pod.Spec.EnableServiceLinks)

	require.NotNil(t, pod.Spec.SecurityContext)
	require.Equal(t, int64(1000), *pod.Spec.SecurityContext.RunAsUser)
	require.Equal(t, int64(3000), *pod.Spec.SecurityContext.RunAsGroup)
	require.True(t, *pod.Spec.SecurityContext.RunAsNonRoot)
	require.NotNil(t, pod.Spec.SecurityContext.SeccompProfile)
	require.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, pod.Spec.SecurityContext.SeccompProfile.Type)

	require.Len(t, pod.Spec.Containers, 1)
	securityContext := pod.Spec.Containers[0].SecurityContext
	require.NotNil(t, securityContext)
	require.True(t, *securityContext.RunAsNonRoot)
	require.False(t, *securityContext.Privileged)
	require.False(t, *securityContext.AllowPrivilegeEscalation)
	require.Equal(t, []corev1.Capability{"ALL"}, securityContext.Capabilities.Drop)
	require.NotNil(t, securityContext.ReadOnlyRootFilesystem)
	require.True(t, *securityContext.ReadOnlyRootFilesystem)

	require.Len(t, pod.Spec.InitContainers, 1)
	initSecurityContext := pod.Spec.InitContainers[0].SecurityContext
	require.NotNil(t, initSecurityContext)
	require.True(t, *initSecurityContext.RunAsNonRoot)
	require.False(t, *initSecurityContext.Privileged)
	require.False(t, *initSecurityContext.AllowPrivilegeEscalation)
	require.Equal(t, []corev1.Capability{"ALL"}, initSecurityContext.Capabilities.Drop)
	require.NotNil(t, initSecurityContext.ReadOnlyRootFilesystem)
	require.True(t, *initSecurityContext.ReadOnlyRootFilesystem)
}

func TestApplyWorkspaceSecurityDefaultsOnOpenShift(t *testing.T) {
	t.Parallel()

	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "workspace-server"}}}}

	applyWorkspaceSecurityDefaults(pod, true)

	require.Nil(t, pod.Spec.SecurityContext.RunAsUser)
	require.Nil(t, pod.Spec.SecurityContext.RunAsGroup)
	require.True(t, *pod.Spec.SecurityContext.RunAsNonRoot)
	require.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, pod.Spec.SecurityContext.SeccompProfile.Type)
	require.Equal(t, []corev1.Capability{"ALL"}, pod.Spec.Containers[0].SecurityContext.Capabilities.Drop)
}

func TestIsOpenShift(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		body    string
		want    bool
		wantErr bool
	}{
		{"openshift", http.StatusOK, `{"kind":"APIResourceList","groupVersion":"security.openshift.io/v1","resources":[{"name":"securitycontextconstraints","kind":"SecurityContextConstraints"}]}`, true, false},
		{"api group without the policy", http.StatusOK, `{"kind":"APIResourceList","groupVersion":"security.openshift.io/v1","resources":[{"name":"rangeallocations","kind":"RangeAllocation"}]}`, false, false},
		{"kubernetes", http.StatusNotFound, `{"kind":"Status","status":"Failure","reason":"NotFound","code":404}`, false, false},
		{"discovery denied", http.StatusForbidden, `{"kind":"Status","status":"Failure","reason":"Forbidden","code":403}`, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/apis/security.openshift.io/v1", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			detector := &platformDetector{}
			got, err := detector.isOpenShift(discovery.NewDiscoveryClientForConfigOrDie(&rest.Config{Host: server.URL}))

			require.Equal(t, tt.wantErr, err != nil)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestPlatformDetectorRetriesOnlyAfterAFailure(t *testing.T) {
	t.Parallel()

	lookups := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		lookups++
		w.Header().Set("Content-Type", "application/json")
		if lookups == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"kind":"Status","status":"Failure","reason":"Forbidden","code":403}`))
			return
		}
		_, _ = w.Write([]byte(`{"kind":"APIResourceList","groupVersion":"security.openshift.io/v1","resources":[{"name":"securitycontextconstraints","kind":"SecurityContextConstraints"}]}`))
	}))
	defer server.Close()
	client := discovery.NewDiscoveryClientForConfigOrDie(&rest.Config{Host: server.URL})
	detector := &platformDetector{}

	_, err := detector.isOpenShift(client)
	require.Error(t, err)
	for range 3 {
		openShift, err := detector.isOpenShift(client)
		require.NoError(t, err)
		require.True(t, openShift)
	}
	require.Equal(t, 2, lookups)
}

func TestWorkspaceWritableLayout(t *testing.T) {
	t.Parallel()

	limit := resource.MustParse("5Gi")
	volumes, mounts := workspaceWritableLayout(&limit)

	require.Len(t, volumes, 3)
	for _, volume := range volumes {
		require.NotNil(t, volume.EmptyDir)
		require.NotNil(t, volume.EmptyDir.SizeLimit)
		require.Zero(t, volume.EmptyDir.SizeLimit.Cmp(limit))
	}
	require.Equal(t, []corev1.VolumeMount{
		{Name: "runtime-tmp", MountPath: "/tmp"},
		{Name: "runtime-home", MountPath: "/home/appuser"},
		{Name: "workspace-storage", MountPath: "/tmp/code-analysis"},
	}, mounts)
	// All three share the pod's one storage budget; the pod is told so it can
	// measure them together.
	require.Equal(t, "/tmp:/home/appuser:/tmp/code-analysis", workspaceStoragePaths(mounts))
}

func TestApplyWorkspaceSecurityDefaultsPreservesUnrelatedContainerSettings(t *testing.T) {
	t.Parallel()

	readOnlyRootFilesystem := true
	customRunAsUser := int64(2000)
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "workspace-server",
		SecurityContext: &corev1.SecurityContext{
			ReadOnlyRootFilesystem: &readOnlyRootFilesystem,
			RunAsUser:              &customRunAsUser,
		},
	}}}}

	applyWorkspaceSecurityDefaults(pod, false)

	securityContext := pod.Spec.Containers[0].SecurityContext
	require.True(t, *securityContext.ReadOnlyRootFilesystem)
	require.Equal(t, int64(2000), *securityContext.RunAsUser)
	require.True(t, *securityContext.RunAsNonRoot)
	require.False(t, *securityContext.Privileged)
	require.False(t, *securityContext.AllowPrivilegeEscalation)
	require.Equal(t, []corev1.Capability{"ALL"}, securityContext.Capabilities.Drop)
}

func TestApplyWorkspaceSecurityDefaultsPreservesUnrelatedPodSettings(t *testing.T) {
	t.Parallel()

	fsGroup := int64(4000)
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{
			FSGroup:            &fsGroup,
			SupplementalGroups: []int64{5000},
		},
		Containers: []corev1.Container{{Name: "workspace-server"}},
	}}

	applyWorkspaceSecurityDefaults(pod, false)

	require.Equal(t, int64(4000), *pod.Spec.SecurityContext.FSGroup)
	require.Equal(t, []int64{5000}, pod.Spec.SecurityContext.SupplementalGroups)
	require.Equal(t, int64(1000), *pod.Spec.SecurityContext.RunAsUser)
	require.Equal(t, int64(3000), *pod.Spec.SecurityContext.RunAsGroup)
	require.True(t, *pod.Spec.SecurityContext.RunAsNonRoot)
	require.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, pod.Spec.SecurityContext.SeccompProfile.Type)
}

func TestWorkspaceSpecVersionAnnotation(t *testing.T) {
	t.Parallel()

	current := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		workspaceSpecAnnotationKey: workspaceSpecVersion,
	}}}
	old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		workspaceSpecAnnotationKey: "old-version",
	}}}

	require.True(t, hasCurrentWorkspaceSpec(current))
	require.False(t, hasCurrentWorkspaceSpec(old))
	require.False(t, hasCurrentWorkspaceSpec(&corev1.Pod{}))
	require.False(t, hasCurrentWorkspaceSpec(nil))
}

func TestSelectWorkspaceSpecUpgrades(t *testing.T) {
	t.Parallel()

	pod := func(name, image, specVersion string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
			imageAnnotationKey:         image,
			workspaceSpecAnnotationKey: specVersion,
		}}}
	}
	terminating := pod("terminating-old-spec", "image:v1", "")
	now := metav1.Now()
	terminating.DeletionTimestamp = &now

	pods := []corev1.Pod{
		pod("current", "image:v1", workspaceSpecVersion),
		terminating,
		pod("old-spec-1", "image:v1", ""),
		pod("old-image", "image:v0", ""),
		pod("old-spec-2", "image:v1", "old-version"),
		pod("old-spec-3", "image:v1", "old-version"),
	}

	selected := selectWorkspaceSpecUpgrades(pods, "image:v1", 2)
	require.Len(t, selected, 2)
	require.Equal(t, []string{"old-spec-1", "old-spec-2"}, []string{selected[0].Name, selected[1].Name})
	require.Nil(t, selectWorkspaceSpecUpgrades(pods, "image:v1", 0))
}

func TestSelectStaleImagePods(t *testing.T) {
	t.Parallel()

	pod := func(name, image string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{imageAnnotationKey: image}}}
	}
	draining := pod("draining", "image:v0")
	now := metav1.Now()
	draining.DeletionTimestamp = &now

	pods := []corev1.Pod{
		pod("current", "image:v1"),
		draining,
		pod("old-1", "image:v0"),
		pod("unannotated", ""),
		pod("old-2", "image:v0"),
	}

	selected := selectStaleImagePods(pods, "image:v1", 2)
	require.Equal(t, []string{"old-1", "unannotated"}, []string{selected[0].Name, selected[1].Name})
	require.Len(t, selected, 2, "one sweep moves at most limit pods")
	require.Len(t, selectStaleImagePods(pods, "image:v1", 10), 3, "a pod already draining is left to finish")
}
