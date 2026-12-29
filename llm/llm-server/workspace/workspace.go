package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/security/egressfilter"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kube_labels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	kubernetes "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const imageAnnotationKey = "nudgebee.com/code-agent-image"
const workspaceSpecAnnotationKey = "nudgebee.com/workspace-spec-version"

// workspaceSpecVersion is bumped whenever an existing healthy workspace pod
// must be recreated to pick up a pod-spec-only change. CreateWorkspace checks
// it during recovery, while the leader sweep upgrades a bounded batch at a time.
const workspaceSpecVersion = "workspace-scm-forward-proxy-v1"

const workspaceSpecUpgradeBatchSize = 5

// workspaceStaleImageBatchSize caps how many pods one sweep moves to a new image, so an image update drains the
// fleet over a few sweeps instead of restarting every account's workspace at once.
const workspaceStaleImageBatchSize = 20

// ErrWorkspaceRunLost marks a workspace API failure that CONFIRMS — not merely
// suspects — that whatever the caller previously dispatched against this pod
// (an async analysis, a followup run) is gone: either the pod is in a terminal
// k8s phase (isPodInTerminalState), or a reachable pod answered with 404 for
// the specific resource, meaning the pod now serving this account has no
// memory of it. This is a stronger signal than an ordinary timeout/connection
// error, where the old pod may still be working and the caller should not
// assume it is safe to retry. See callWorkspaceAPIWithClient (#38994).
var ErrWorkspaceRunLost = stderrors.New("workspace: run is confirmed lost (pod replaced or terminal)")

const ENV_NB_LLM_SERVER_URL = "NB_LLM_SERVER_URL"
const ENV_NB_ACCOUNT_ID = "NB_ACCOUNT_ID"
const ENV_NB_CONVERSATION_ID = "NB_CONVERSATION_ID"
const ENV_NB_TOOL_CONFIG_NAME = "NB_TOOL_CONFIG_NAME"
const ENV_NB_WORKSPACE_TOKEN = "NB_WORKSPACE_TOKEN"

type WorkspaceTokenClaims struct {
	AccountId       string `json:"account_id"`
	TenantId        string `json:"tenant_id"`
	TargetAccountId string `json:"target_account_id,omitempty"`
	// ConversationId is set only on execution tokens: the conversation whose
	// command is running.
	ConversationId string `json:"conversation_id,omitempty"`
	// Grants is set only on execution tokens (audience AudienceWorkspaceExecute):
	// the authority of the user whose command is running.
	Grants *security.WorkspaceGrants `json:"grants,omitempty"`
	// ReadOnly is set on execution tokens of read-only runs
	// (security.IsReadOnlyRun): the proxy then sends only reads.
	ReadOnly bool `json:"read_only,omitempty"`
	// Scm binds the token to one GitHub/GitLab integration for llm-server's
	// SCM proxy; set only for gh/glab commands.
	Scm *ScmClaims `json:"scm,omitempty"`
	jwt.RegisteredClaims
}

// workspaceTokenLifetime bounds the token of a Docker workspace, which reuses
// its container's token while it stays valid. llm-server refuses this audience
// on every route, so the token only proves to the container that a call comes
// from llm-server.
const workspaceTokenLifetime = 365 * 24 * time.Hour

func signWorkspaceToken(accountID, tenantID string) (string, error) {
	claims := WorkspaceTokenClaims{
		AccountId: accountID,
		TenantId:  tenantID,
		RegisteredClaims: jwt.RegisteredClaims{
			Audience:  jwt.ClaimStrings{AudienceWorkspacePod},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(workspaceTokenLifetime)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    "llm-server",
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(config.Config.LlmServerJwtSecret))
	if err != nil {
		return "", fmt.Errorf("failed to sign workspace token: %w", err)
	}
	return signed, nil
}

type WorkspaceManager interface {
	CreateWorkspace(ctx *security.RequestContext, accountId string) error
	IsWorkspaceExists(ctx *security.RequestContext, accountId string) (bool, error)
	TerminateWorkspace(ctx *security.RequestContext, accountId string) error
	WaitForReady(ctx *security.RequestContext, accountId string) error
	ExecuteCommand(ctx *security.RequestContext, accountId string, conversationId string, command string, env map[string]string) (string, error)
	ExecuteOrLazyCreate(ctx *security.RequestContext, accountId string, conversationId string, command string, env map[string]string) (string, error)
	CallAPI(ctx *security.RequestContext, accountId string, method string, endpoint string, queryParams map[string]string, body any) ([]byte, error)
	CallAPIOrLazyCreate(ctx *security.RequestContext, accountId string, method string, endpoint string, queryParams map[string]string, body any) ([]byte, error)
	ListFiles(ctx *security.RequestContext, accountId string, conversationId string, path string) (any, error)
	ReadFile(ctx *security.RequestContext, accountId string, conversationId string, path string) ([]byte, error)
	ReadFileStream(ctx *security.RequestContext, accountId string, conversationId string, path string) (io.ReadCloser, error)
	BatchReadFile(ctx *security.RequestContext, accountId string, conversationId string, paths []string) (any, error)
	SaveFile(ctx *security.RequestContext, accountId string, conversationId string, path string, content string) error
	DeleteFile(ctx *security.RequestContext, accountId string, conversationId string, path string) error
}

type workspaceManager struct {
	httpClient *http.Client
}

func NewWorkspaceManager() WorkspaceManager {
	return NewWorkspaceManagerWithTimeout(config.WorkspaceHTTPClientTimeout)
}

func NewWorkspaceManagerWithTimeout(timeout time.Duration) WorkspaceManager {
	return &workspaceManager{
		httpClient: &http.Client{
			Timeout: timeout,
			Transport: otelhttp.NewTransport(&http.Transport{
				Proxy: http.ProxyFromEnvironment,
				DialContext: (&net.Dialer{
					Timeout:   5 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          100,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
			}),
		},
	}
}

func (w *workspaceManager) ExecuteOrLazyCreate(ctx *security.RequestContext, accountId string, conversationId string, command string, env map[string]string) (string, error) {
	if accountId == "" {
		ctx.GetLogger().Error("workspace: accountId is required for execution")
		return "", fmt.Errorf("workspace: accountId is required")
	}
	// 1. Optimistic Execution
	resp, err := w.ExecuteCommand(ctx, accountId, conversationId, command, env)
	if err == nil {
		return resp, nil
	}

	// 2. Filter errors: Only attempt recovery for infrastructure issues.
	// Return resp (not "") so partial stdout survives to the caller.
	if !w.isRecoverableError(err) {
		return resp, err
	}

	// 3. Fallback: Create and Wait
	logger := ctx.GetLogger()
	logger.Info("workspace: execution failed with recoverable error, attempting lazy creation/recovery", "account_id", accountId, "error", err)

	if err := w.CreateWorkspace(ctx, accountId); err != nil {
		return "", fmt.Errorf("failed to create workspace: %w", err)
	}

	if err := w.WaitForReady(ctx, accountId); err != nil {
		return "", fmt.Errorf("failed to wait for workspace readiness: %w", err)
	}

	// 4. Retry Execution
	return w.ExecuteCommand(ctx, accountId, conversationId, command, env)
}

func (w *workspaceManager) isRecoverableError(err error) bool {
	if err == nil {
		return false
	}

	// Workspace-reported command failures (LLM typos) must short-circuit
	// before the substring matcher below — kubectl/helm stderr routinely
	// contains "unknown", "eof", "not ready".
	if stderrors.Is(err, ErrWorkspaceCommandFailed) {
		return false
	}

	// Check for specific Kubernetes API errors
	if errors.IsNotFound(err) || errors.IsServiceUnavailable(err) || errors.IsTimeout(err) {
		return true
	}
	if stderrors.Is(err, errDockerWorkspaceNotFound) || stderrors.Is(err, errDockerWorkspaceTokenInvalid) {
		return true
	}

	// Check error string for connectivity issues or readiness failures
	errMsg := strings.ToLower(err.Error())
	recoverableKeywords := []string{
		"connection refused",
		"i/o timeout",
		"not ready",
		"eof",
		"no such host",
		"rejected our request",
		"unknown",
		"post pods",
	}

	for _, keyword := range recoverableKeywords {
		if strings.Contains(errMsg, keyword) {
			return true
		}
	}

	return false
}

func (w *workspaceManager) CallAPI(ctx *security.RequestContext, accountId string, method string, endpoint string, queryParams map[string]string, body any) ([]byte, error) {
	return w.callWorkspaceAPIWithClient(ctx, accountId, method, endpoint, queryParams, body, w.httpClient)
}

func (w *workspaceManager) CallAPIOrLazyCreate(ctx *security.RequestContext, accountId string, method string, endpoint string, queryParams map[string]string, body any) ([]byte, error) {
	if accountId == "" {
		ctx.GetLogger().Error("workspace: accountId is required for API call")
		return nil, fmt.Errorf("workspace: accountId is required")
	}

	// 1. Optimistic execution
	resp, err := w.CallAPI(ctx, accountId, method, endpoint, queryParams, body)
	if err == nil {
		return resp, nil
	}

	// 2. Filter errors: Only attempt recovery for infrastructure issues
	if !w.isRecoverableError(err) {
		return nil, err
	}

	// 3. Fallback: Create and Wait
	logger := ctx.GetLogger()
	logger.Info("workspace: API call failed with recoverable error, attempting lazy creation/recovery", "account_id", accountId, "error", err)

	if err := w.CreateWorkspace(ctx, accountId); err != nil {
		return nil, fmt.Errorf("failed to create workspace: %w", err)
	}

	if err := w.WaitForReady(ctx, accountId); err != nil {
		return nil, fmt.Errorf("failed to wait for workspace readiness: %w", err)
	}

	// 4. Retry
	return w.CallAPI(ctx, accountId, method, endpoint, queryParams, body)
}

func (w *workspaceManager) WaitForReady(ctx *security.RequestContext, accountId string) error {
	if accountId == "" {
		ctx.GetLogger().Error("workspace: accountId is required for wait")
		return fmt.Errorf("workspace: accountId is required")
	}

	if dockerMode() {
		deadline := time.Now().Add(300 * time.Second)
		if ctxDeadline, ok := ctx.GetContext().Deadline(); ok && ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}
		for time.Now().Before(deadline) {
			resp, healthErr := dockerAPIRequest(ctx.GetContext(), w.httpClient, accountId, http.MethodGet, "/health", nil, nil)
			if healthErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					return nil
				}
			}
			select {
			case <-ctx.GetContext().Done():
				return ctx.GetContext().Err()
			case <-time.After(2 * time.Second):
			}
		}
		return fmt.Errorf("timed out waiting for Docker workspace %s to be ready", dockerWorkspaceName(accountId))
	}

	clientset, err := getKubeClient(100, 200)
	if err != nil {
		return err
	}

	namespace := config.Config.LlmServerCodeAgentNamespace
	podName := fmt.Sprintf("workspace-%s", strings.ToLower(accountId))

	// Poll for readiness
	// Use context deadline if available, otherwise default to 5 minutes
	timeout := 300 * time.Second
	pollInterval := 2 * time.Second

	ctxDeadline, ok := ctx.GetContext().Deadline()
	if ok {
		timeout = time.Until(ctxDeadline)
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	timeoutTimer := time.NewTimer(timeout)
	defer timeoutTimer.Stop()

	logger := ctx.GetLogger()
	logger.Info("workspace: waiting for pod to be ready", "pod_name", podName, "timeout", timeout.String())

	lastProgressLog := time.Now()
	notFoundCount := 0
	const maxNotFoundRetries = 5

	for {
		select {
		case <-ctx.GetContext().Done():
			return ctx.GetContext().Err()
		case <-timeoutTimer.C:
			ctx.GetLogger().Error("workspace: timed out waiting for readiness", "pod_name", podName)
			return fmt.Errorf("timed out waiting for workspace %s to be ready", podName)
		case <-ticker.C:
			// Periodic progress log every 30 seconds
			if time.Since(lastProgressLog) > 30*time.Second {
				logger.Info("workspace: still waiting for pod readiness...", "pod_name", podName)
				lastProgressLog = time.Now()
			}

			pod, err := clientset.CoreV1().Pods(namespace).Get(ctx.GetContext(), podName, metav1.GetOptions{})
			if err != nil {
				if errors.IsNotFound(err) {
					notFoundCount++
					if notFoundCount >= maxNotFoundRetries {
						return fmt.Errorf("workspace pod %s not found after %d consecutive checks — pod was likely evicted", podName, notFoundCount)
					}
					continue
				}
				continue
			}
			notFoundCount = 0 // reset on successful get

			// Fail fast when the pod enters a terminal state (Failed, Succeeded,
			// CrashLoopBackOff) instead of polling until the full timeout.
			if terminal, reason := isPodInTerminalState(pod); terminal {
				return fmt.Errorf("workspace pod %s entered terminal state while waiting for readiness: %s", podName, reason)
			}

			for _, cond := range pod.Status.Conditions {
				if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
					logger.Info("workspace: pod is now ready and serving", "pod_name", podName)
					return nil
				}
			}
		}
	}
}

func (w *workspaceManager) CreateWorkspace(ctx *security.RequestContext, accountId string) error {
	if accountId == "" {
		ctx.GetLogger().Error("workspace: accountId is required for creation")
		return fmt.Errorf("workspace: accountId is required")
	}

	storageLimit, err := workspaceStorageSizeLimit()
	if err != nil {
		ctx.GetLogger().Error("workspace: invalid ephemeral storage limit", "error", err)
		return fmt.Errorf("workspace: invalid ephemeral storage limit: %w", err)
	}

	logger := ctx.GetLogger()
	if dockerMode() {
		runtime, err := newDockerRuntime()
		if err != nil {
			return err
		}
		return runtime.create(ctx, accountId)
	}

	clientset, err := getKubeClient(100, 200)
	if err != nil {
		return err
	}

	namespace := config.Config.LlmServerCodeAgentNamespace
	image := config.Config.LlmServerCodeAgentImage
	podName := fmt.Sprintf("workspace-%s", strings.ToLower(accountId))

	// Check if pod already exists and is healthy
	existingPod, err := clientset.CoreV1().Pods(namespace).Get(ctx.GetContext(), podName, metav1.GetOptions{})
	if err == nil {
		// Pod exists — determine whether it needs to be replaced.
		needsReplace := false
		replaceReason := ""

		if terminal, reason := isPodInTerminalState(existingPod); terminal {
			needsReplace = true
			replaceReason = reason
		} else if podImage := existingPod.Annotations[imageAnnotationKey]; podImage != image {
			// Only replace on image mismatch when running in-cluster.
			// Locally, llm-server may be pointing at a shared cluster via
			// kubeconfig and must not stomp on pods owned by the real
			// in-cluster llm-server (e.g. if the developer's local
			// LLM_SERVER_CODE_AGENT_IMAGE differs from what's deployed).
			if config.IsInCluster() {
				needsReplace = true
				replaceReason = fmt.Sprintf("image mismatch (pod=%s, expected=%s)", podImage, image)
			} else {
				logger.Warn("workspace: skipping image-mismatch replacement (not running in-cluster), reusing existing pod",
					"pod_name", podName, "pod_image", podImage, "expected_image", image)
			}
		} else if !hasCurrentWorkspaceSpec(existingPod) {
			podSpecVersion := existingPod.Annotations[workspaceSpecAnnotationKey]
			// Apply pod-spec-only security changes lazily when the workspace is next
			// used. Local llm-server processes may point at a shared cluster and must
			// not replace pods owned by the in-cluster deployment.
			if config.IsInCluster() {
				needsReplace = true
				replaceReason = fmt.Sprintf("workspace spec mismatch (pod=%s, expected=%s)", podSpecVersion, workspaceSpecVersion)
			} else {
				logger.Warn("workspace: skipping spec-mismatch replacement (not running in-cluster), reusing existing pod",
					"pod_name", podName, "pod_spec_version", podSpecVersion, "expected_spec_version", workspaceSpecVersion)
			}
		}

		if needsReplace {
			logger.Info("workspace: existing pod needs replacement, deleting for recreation",
				"pod_name", podName, "phase", existingPod.Status.Phase,
				"reason", replaceReason,
				"terminating", existingPod.DeletionTimestamp != nil)
			// A pod still inside its shutdown grace period is draining the commands running in it; force-deleting
			// it would kill them, so wait for it instead. One stuck past its deadline is force-deleted as before.
			var deleteErr error
			if existingPod.DeletionTimestamp == nil || existingPod.DeletionTimestamp.Time.Before(time.Now()) {
				gracePeriod := int64(0)
				deleteErr = clientset.CoreV1().Pods(namespace).Delete(ctx.GetContext(), podName, metav1.DeleteOptions{
					GracePeriodSeconds: &gracePeriod,
				})
			}
			if deleteErr != nil && !errors.IsNotFound(deleteErr) {
				return fmt.Errorf("workspace: failed to delete pod for replacement: %w", deleteErr)
			}
			// Wait for the old pod to be fully removed before creating a new one,
			// otherwise the Create call may hit an AlreadyExists error on the
			// still-terminating pod. Skip if already gone (NotFound).
			if deleteErr == nil {
				if err := w.waitForPodDeletion(ctx.GetContext(), clientset, namespace, podName); err != nil {
					return fmt.Errorf("workspace: timed out waiting for old pod deletion: %w", err)
				}
			}
			// Fall through to create a new pod
		} else {
			logger.Info("workspace already exists", "account_id", accountId)
			return nil
		}
	} else if !errors.IsNotFound(err) {
		return fmt.Errorf("failed to check existing workspace pod: %w", err)
	}

	// The pod's token only proves to the pod that a call comes from
	// llm-server. It is random, not a JWT: llm-server accepts no credential
	// from the pod, so a copy read inside the pod grants nothing elsewhere,
	// and it dies with the pod.
	workspaceToken, err := newPodToken()
	if err != nil {
		logger.Error("workspace: failed to generate workspace token", "error", err)
		return fmt.Errorf("failed to generate workspace token: %w", err)
	}

	// Command to start server (no arguments usually starts server, based on main.go)
	args := []string{"/app/code-analysis-agent", "--server"}

	volumes, volumeMounts := workspaceWritableLayout(storageLimit)
	caVolume, caMount := workspaceProxyCAVolume()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: namespace,
			Labels: kube_labels.Set{
				"app":        "workspace",
				"account_id": strings.ToLower(accountId),
			},
			Annotations: map[string]string{
				imageAnnotationKey:         image,
				workspaceSpecAnnotationKey: workspaceSpecVersion,
			},
		},
		Spec: corev1.PodSpec{
			Volumes: append(volumes, caVolume),
			// GKE resolves metadata.google.internal to the real metadata IP
			// (169.254.169.254) inside pods, but the NetworkPolicy blackholes
			// that IP to prevent IMDS credential theft — silently dropping
			// packets instead of refusing the connection. Every cloud CLI
			// credential path that resolves this hostname before connecting
			// (not just the ones gated by gcloud's own CLOUDSDK_CORE_CHECK_GCE_METADATA
			// property) then hangs for ~15-18s per call waiting out its own
			// connect timeout/retries. Overriding it to loopback here makes
			// the connection fail instantly instead, matching how it already
			// behaves everywhere the hostname simply doesn't resolve (e.g. any
			// machine outside GCP). Nothing in this pod relies on reaching real
			// metadata — the NetworkPolicy already blocks it unconditionally.
			HostAliases: []corev1.HostAlias{
				{
					IP:        "127.0.0.1",
					Hostnames: []string{"metadata.google.internal"},
				},
			},
			Containers: []corev1.Container{
				{
					Name:            "workspace-server",
					Image:           image,
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         args,
					Ports: []corev1.ContainerPort{
						{
							ContainerPort: int32(config.Config.LlmServerWorkspacePort),
							Name:          "http",
						},
					},
					Resources:    buildWorkspaceResources(),
					VolumeMounts: append(volumeMounts, caMount),
					ReadinessProbe: &corev1.Probe{
						ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{
								Path: "/health",
								Port: intstr.FromInt(config.Config.LlmServerWorkspacePort),
							},
						},
						InitialDelaySeconds: 5,
						PeriodSeconds:       10,
					},
					Env: []corev1.EnvVar{
						{
							Name:  ENV_NB_LLM_SERVER_URL,
							Value: config.Config.LlmServerUrl,
						},
						{
							Name:  ENV_NB_ACCOUNT_ID,
							Value: accountId,
						},
						{
							Name:  ENV_NB_WORKSPACE_TOKEN,
							Value: workspaceToken,
						},
						{
							// Raises the in-pod command execution deadline (see
							// LlmServerWorkspaceCommandTimeout doc comment) from
							// code-analysis's hardcoded 30s fallback. Commands like
							// `gcloud logging read` over wide time windows routinely
							// need more than 30s and were getting SIGKILLed mid-flight.
							Name:  "SERVER_WRITE_TIMEOUT",
							Value: config.Config.LlmServerWorkspaceCommandTimeout,
						},
						{
							// The pod's ephemeral-storage budget, same value as the
							// workspace-storage emptyDir sizeLimit. code-analysis's
							// cache GC measures the workspace tree against this;
							// syscall.Statfs inside the pod would report the node
							// filesystem instead and never trip its threshold.
							Name:  "WORKSPACE_STORAGE_LIMIT_BYTES",
							Value: strconv.FormatInt(storageLimit.Value(), 10),
						},
						{
							// Every writable volume counts against that one budget,
							// not just the workspace tree, so the cache GC is told
							// all of them and measures the total the kubelet enforces.
							Name:  "WORKSPACE_STORAGE_PATHS",
							Value: workspaceStoragePaths(volumeMounts),
						},
					},
				},
			},
			RestartPolicy: corev1.RestartPolicyAlways, // Server should restart
		},
	}
	openShift, err := clusterPlatform.isOpenShift(clientset.Discovery())
	if err != nil {
		logger.Warn("workspace: could not check for OpenShift, using the fixed user id", "error", err)
	}
	applyWorkspaceSecurityDefaults(pod, openShift)

	// Pass only required secret keys as env vars instead of mounting the entire secret
	if config.Config.LlmServerCodeAgentSecret != "" {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, LLMSecretEnvVars(config.Config.LlmServerCodeAgentSecret)...)
	}

	// Operator-configured extra env (comma-separated KEY=VALUE) — the rollout
	// knob for code-analysis feature flags. Existing pods keep their env until
	// replaced; delete workspace pods after changing this to apply it.
	extraEnv := ParseExtraEnv(config.Config.LlmServerCodeAgentExtraEnv)
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, extraEnv...)
	if env, ok := goMemLimitEnv(config.Config.LlmServerWorkspaceResourceLimitMemory, extraEnv); ok {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, env)
	}

	if config.Config.LlmServerCodeAgentImagePullSecret != "" {
		pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{
			{Name: config.Config.LlmServerCodeAgentImagePullSecret},
		}
	}

	_, err = clientset.CoreV1().Pods(namespace).Create(ctx.GetContext(), pod, metav1.CreateOptions{})
	if err != nil {
		if errors.IsAlreadyExists(err) {
			logger.Info("workspace pod already exists", "pod_name", podName)
			return nil
		}
		logger.Error("workspace: failed to create workspace pod", "pod_name", podName, "error", err)
		return fmt.Errorf("failed to create workspace pod: %w", err)
	}
	logger.Info("workspace pod created", "pod_name", podName)
	return nil
}

func hasCurrentWorkspaceSpec(pod *corev1.Pod) bool {
	return pod != nil && pod.Annotations[workspaceSpecAnnotationKey] == workspaceSpecVersion
}

// applyWorkspaceSecurityDefaults establishes the portable baseline for every
// workspace container. Runtime writes are confined to the explicit emptyDir
// mounts returned by workspaceWritableLayout.
// On OpenShift the user and group are left unset: its restricted-v2 policy
// rejects ids outside the range it assigns to the namespace.
func applyWorkspaceSecurityDefaults(pod *corev1.Pod, openShift bool) {
	runAsUser := int64(1000)
	runAsGroup := int64(3000)
	runAsNonRoot := true
	disabled := false

	pod.Spec.AutomountServiceAccountToken = &disabled
	pod.Spec.EnableServiceLinks = &disabled
	if pod.Spec.SecurityContext == nil {
		pod.Spec.SecurityContext = &corev1.PodSecurityContext{}
	}
	if !openShift {
		pod.Spec.SecurityContext.RunAsUser = &runAsUser
		pod.Spec.SecurityContext.RunAsGroup = &runAsGroup
	}
	pod.Spec.SecurityContext.RunAsNonRoot = &runAsNonRoot
	pod.Spec.SecurityContext.SeccompProfile = &corev1.SeccompProfile{
		Type: corev1.SeccompProfileTypeRuntimeDefault,
	}

	applyContainerSecurityDefaults(pod.Spec.InitContainers)
	applyContainerSecurityDefaults(pod.Spec.Containers)
}

func applyContainerSecurityDefaults(containers []corev1.Container) {
	for i := range containers {
		containerRunAsNonRoot := true
		privileged := false
		allowPrivilegeEscalation := false
		readOnlyRootFilesystem := true
		if containers[i].SecurityContext == nil {
			containers[i].SecurityContext = &corev1.SecurityContext{}
		}
		securityContext := containers[i].SecurityContext
		securityContext.RunAsNonRoot = &containerRunAsNonRoot
		securityContext.Privileged = &privileged
		securityContext.AllowPrivilegeEscalation = &allowPrivilegeEscalation
		securityContext.ReadOnlyRootFilesystem = &readOnlyRootFilesystem
		securityContext.Capabilities = &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
		}
	}
}

// workspaceWritableLayout keeps runtime state writable without leaving the
// image layer mutable. /tmp is required by os.TempDir users and provider CLIs;
// HOME carries user-level Git/SSH/tool state. The nested workspace mount keeps
// repositories and shared build caches on their existing independently
// size-limited volume.
func workspaceWritableLayout(storageLimit *resource.Quantity) ([]corev1.Volume, []corev1.VolumeMount) {
	emptyDir := func() *corev1.EmptyDirVolumeSource {
		volume := &corev1.EmptyDirVolumeSource{}
		if storageLimit != nil {
			limit := storageLimit.DeepCopy()
			volume.SizeLimit = &limit
		}
		return volume
	}
	volumes := []corev1.Volume{
		{Name: "runtime-tmp", VolumeSource: corev1.VolumeSource{EmptyDir: emptyDir()}},
		{Name: "runtime-home", VolumeSource: corev1.VolumeSource{EmptyDir: emptyDir()}},
		{Name: "workspace-storage", VolumeSource: corev1.VolumeSource{EmptyDir: emptyDir()}},
	}
	mounts := []corev1.VolumeMount{
		{Name: "runtime-tmp", MountPath: "/tmp"},
		{Name: "runtime-home", MountPath: "/home/appuser"},
		{Name: "workspace-storage", MountPath: "/tmp/code-analysis"},
	}
	return volumes, mounts
}

// workspaceStoragePaths lists the mount paths of the pod's writable volumes in
// PATH-list form. They all draw on the pod's single ephemeral-storage budget.
func workspaceStoragePaths(mounts []corev1.VolumeMount) string {
	paths := make([]string, 0, len(mounts))
	for _, m := range mounts {
		paths = append(paths, m.MountPath)
	}
	return strings.Join(paths, ":")
}

// extraEnvKeyRe matches valid env var names. Anything else is skipped: an
// invalid name would make the API server reject the entire pod (422), which is
// exactly the failure mode skipping is meant to prevent.
var extraEnvKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseExtraEnv parses a comma-separated KEY=VALUE list into pod env vars.
// Values may themselves contain '=' (split on the first one); keys and values
// are whitespace-trimmed; entries with missing or invalid keys are skipped
// rather than failing pod creation.
func ParseExtraEnv(s string) []corev1.EnvVar {
	var envs []corev1.EnvVar
	for _, kv := range strings.Split(s, ",") {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		k, v, ok := strings.Cut(kv, "=")
		k = strings.TrimSpace(k)
		if !ok || !extraEnvKeyRe.MatchString(k) {
			continue
		}
		envs = append(envs, corev1.EnvVar{Name: k, Value: strings.TrimSpace(v)})
	}
	return envs
}

// LLMSecretEnvVars returns the minimal LLM configuration keys a code-analysis
// pod may read from the shared secret. It intentionally excludes application
// infrastructure credentials and the encryption master key.
func LLMSecretEnvVars(secretName string) []corev1.EnvVar {
	optional := true
	ref := func(key string) corev1.EnvVar {
		return corev1.EnvVar{Name: key, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
			Key:                  key,
			Optional:             &optional,
		}}}
	}
	return []corev1.EnvVar{
		ref("LLM_PROVIDER"), ref("LLM_MODEL_NAME"),
		ref("LLM_PROVIDER_API_ENDPOINT"), ref("LLM_PROVIDER_REGION"),
		ref("LLM_PROVIDER_API_VERSION"), ref("LLM_PROVIDER_API_TYPE"),
		ref("LLM_PROVIDER_MAX_RETRIES"), ref("BASE_URL"),
	}
}

// defaultWorkspaceStorageLimit caps workspace ephemeral storage when the
// operator has not configured a value. A nil SizeLimit would leave the emptyDir
// unbounded, letting one workspace pod fill the node disk and evict unrelated
// pods, so we always return a concrete limit.
const defaultWorkspaceStorageLimit = "5Gi"

func workspaceStorageSizeLimit() (*resource.Quantity, error) {
	raw := config.Config.LlmServerWorkspaceResourceLimitStorage
	if raw == "" {
		raw = defaultWorkspaceStorageLimit
	}
	limit, err := resource.ParseQuantity(raw)
	if err != nil {
		return nil, err
	}
	return &limit, nil
}

// goMemLimitEnv returns GOMEMLIMIT at 90% of the workspace memory limit. Go does
// not read the cgroup cap, so without it the agent's heap grows until the pod is
// OOMKilled instead of collecting harder near the limit. A GOMEMLIMIT in the
// operator's extra env wins, and no memory limit means none is set.
func goMemLimitEnv(memoryLimit string, extraEnv []corev1.EnvVar) (corev1.EnvVar, bool) {
	for _, e := range extraEnv {
		if e.Name == "GOMEMLIMIT" {
			return corev1.EnvVar{}, false
		}
	}
	if memoryLimit == "" {
		return corev1.EnvVar{}, false
	}
	limit, err := resource.ParseQuantity(memoryLimit)
	if err != nil || limit.Value() <= 0 {
		return corev1.EnvVar{}, false
	}
	return corev1.EnvVar{Name: "GOMEMLIMIT", Value: strconv.FormatInt(limit.Value()/10*9, 10)}, true
}

func buildWorkspaceResources() corev1.ResourceRequirements {
	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(config.Config.LlmServerWorkspaceResourceRequestCpu),
			corev1.ResourceMemory: resource.MustParse(config.Config.LlmServerWorkspaceResourceRequestMemory),
		},
	}
	resources.Limits = corev1.ResourceList{}
	if config.Config.LlmServerWorkspaceResourceLimitCpu != "" {
		resources.Limits[corev1.ResourceCPU] = resource.MustParse(config.Config.LlmServerWorkspaceResourceLimitCpu)
	}
	if config.Config.LlmServerWorkspaceResourceLimitMemory != "" {
		resources.Limits[corev1.ResourceMemory] = resource.MustParse(config.Config.LlmServerWorkspaceResourceLimitMemory)
	}
	if storageLimit, err := workspaceStorageSizeLimit(); err == nil && storageLimit != nil {
		resources.Requests[corev1.ResourceEphemeralStorage] = storageLimit.DeepCopy()
		resources.Limits[corev1.ResourceEphemeralStorage] = *storageLimit
	}
	return resources
}

func (w *workspaceManager) IsWorkspaceExists(ctx *security.RequestContext, accountId string) (bool, error) {
	if accountId == "" {
		ctx.GetLogger().Error("workspace: accountId is required for exists check")
		return false, fmt.Errorf("workspace: accountId is required")
	}

	if dockerMode() {
		runtime, err := newDockerRuntime()
		if err != nil {
			return false, err
		}
		container, err := runtime.inspect(ctx.GetContext(), accountId)
		if err != nil {
			if stderrors.Is(err, errDockerWorkspaceNotFound) {
				return false, nil
			}
			return false, err
		}
		return container.Config.Labels[dockerManagedLabel] == "true", nil
	}

	clientset, err := getKubeClient(100, 200)
	if err != nil {
		return false, err
	}

	namespace := config.Config.LlmServerCodeAgentNamespace
	podName := fmt.Sprintf("workspace-%s", strings.ToLower(accountId))

	_, err = clientset.CoreV1().Pods(namespace).Get(ctx.GetContext(), podName, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get pod: %w", err)
	}

	return true, nil
}

func isPodInCrashLoop(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" {
			return true
		}
	}
	return false
}

// isPodInTerminalState returns true when the pod is not capable of serving
// requests — it has completed, failed, is being deleted, or is stuck in a
// crash loop.  Callers should treat the returned error as recoverable so that
// lazy-create can spin up a replacement.
func isPodInTerminalState(pod *corev1.Pod) (bool, string) {
	// pod.Status.Reason/Message carry the kubelet's own explanation for a
	// Failed pod (e.g. Reason="Evicted", Message="...node had condition:
	// [DiskPressure]..."). Appended below so a poller's error names the
	// actual cause instead of just the phase — previously only visible by
	// querying the DB and cross-referencing a stale k8s event (#38994).
	detail := ""
	if pod.Status.Reason != "" {
		detail = ": " + pod.Status.Reason
		if pod.Status.Message != "" {
			detail += " (" + pod.Status.Message + ")"
		}
	}
	if pod.DeletionTimestamp != nil {
		return true, "pod is terminating" + detail
	}
	if pod.Status.Phase == corev1.PodSucceeded {
		return true, "pod has completed (Succeeded phase)" + detail
	}
	if pod.Status.Phase == corev1.PodFailed {
		return true, "pod has failed (Failed phase)" + detail
	}
	if isPodInCrashLoop(pod) {
		return true, "pod is in CrashLoopBackOff" + detail
	}
	// Check if the container exited but hasn't restarted yet (brief window
	// between termination and kubelet restart with RestartPolicy=Always).
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Terminated != nil && cs.State.Terminated.Reason == "Completed" {
			return true, "container has terminated (Completed)" + detail
		}
	}
	return false, ""
}

// waitForPodDeletion polls until the named pod no longer exists.
// It gives up after 60 seconds to avoid blocking callers indefinitely.
func (w *workspaceManager) waitForPodDeletion(ctx context.Context, clientset *kubernetes.Clientset, namespace, podName string) error {
	timeout := 60 * time.Second
	pollInterval := 1 * time.Second
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("pod %s still exists after %s", podName, timeout)
		case <-ticker.C:
			_, err := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
			if errors.IsNotFound(err) {
				return nil
			}
		}
	}
}

func (w *workspaceManager) TerminateWorkspace(ctx *security.RequestContext, accountId string) error {
	if accountId == "" {
		ctx.GetLogger().Error("workspace: accountId is required for termination")
		return fmt.Errorf("workspace: accountId is required")
	}

	if dockerMode() {
		runtime, err := newDockerRuntime()
		if err != nil {
			return err
		}
		container, inspectErr := runtime.inspect(ctx.GetContext(), accountId)
		if stderrors.Is(inspectErr, errDockerWorkspaceNotFound) {
			return nil
		}
		if inspectErr != nil {
			return inspectErr
		}
		if err := validateDockerWorkspaceOwnership(container, accountId); err != nil {
			return err
		}
		return runtime.delete(ctx.GetContext(), accountId)
	}

	clientset, err := getKubeClient(100, 200)
	if err != nil {
		return err
	}

	namespace := config.Config.LlmServerCodeAgentNamespace
	podName := fmt.Sprintf("workspace-%s", strings.ToLower(accountId))

	gracePeriod := int64(0)
	err = clientset.CoreV1().Pods(namespace).Delete(ctx.GetContext(), podName, metav1.DeleteOptions{
		GracePeriodSeconds: &gracePeriod,
	})
	if err != nil {
		if errors.IsNotFound(err) {
			return nil // Already deleted
		}
		return fmt.Errorf("failed to delete workspace pod: %w", err)
	}
	return nil
}

// CleanupStaleWorkspaces deletes workspace pods running an outdated image or
// pod spec. Both are bounded per sweep to avoid restarting the whole fleet at
// once, and each pod gets its grace period to finish the commands it is running.
// Called on startup AND on a periodic leader schedule: the lazy-create path is
// optimistic (a healthy pod's image is never re-checked), so without the
// periodic sweep a long-lived pod keeps serving a stale image until its first
// API failure — observed to delay code-analysis fixes by nearly two weeks.
// Deleted pods are recreated lazily by CreateWorkspace on next use.
func CleanupStaleWorkspaces(ctx context.Context) {
	if dockerMode() {
		cleanupDockerWorkspaces(ctx)
		return
	}
	// Skip cleanup when running outside K8s (local development).
	// Only treat rest.ErrNotInCluster as "not in K8s"; log other errors as warnings.
	if _, err := rest.InClusterConfig(); err != nil {
		if stderrors.Is(err, rest.ErrNotInCluster) {
			slog.Debug("workspace: skipping stale workspace cleanup (not running in-cluster)")
		} else {
			slog.Warn("workspace: skipping stale workspace cleanup due to config error", "error", err)
		}
		return
	}

	clientset, err := getKubeClient(100, 200)
	if err != nil {
		slog.Warn("workspace: failed to get kube client for cleanup", "error", err)
		return
	}

	namespace := config.Config.LlmServerCodeAgentNamespace
	currentImage := config.Config.LlmServerCodeAgentImage

	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=workspace",
	})
	if err != nil {
		slog.Warn("workspace: failed to list workspace pods for cleanup", "error", err)
		return
	}

	// No grace override on these deletes: the pod's default 30s lets code-analysis finish the commands still running
	// in it (it drains in-flight requests on SIGTERM) instead of killing them.
	for _, pod := range selectStaleImagePods(pods.Items, currentImage, workspaceStaleImageBatchSize) {
		podImage := pod.Annotations[imageAnnotationKey]
		slog.Info("workspace: deleting stale workspace pod", "pod", pod.Name, "pod_image", podImage, "current_image", currentImage)
		if err := clientset.CoreV1().Pods(namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil && !errors.IsNotFound(err) {
			slog.Warn("workspace: failed to delete stale workspace pod; it keeps serving the old image until the next sweep",
				"pod", pod.Name, "error", err)
		}
	}

	for _, pod := range selectWorkspaceSpecUpgrades(pods.Items, currentImage, workspaceSpecUpgradeBatchSize) {
		slog.Info("workspace: deleting workspace pod with outdated spec",
			"pod", pod.Name,
			"pod_spec_version", pod.Annotations[workspaceSpecAnnotationKey],
			"current_spec_version", workspaceSpecVersion)
		if err := clientset.CoreV1().Pods(namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil && !errors.IsNotFound(err) {
			slog.Warn("workspace: failed to delete workspace pod with outdated spec; it will be retried on the next sweep",
				"pod", pod.Name, "error", err)
		}
	}
}

// selectStaleImagePods picks up to limit pods running an image other than currentImage, skipping pods already
// shutting down so a sweep never cuts short a drain the previous one started.
func selectStaleImagePods(pods []corev1.Pod, currentImage string, limit int) []*corev1.Pod {
	selected := make([]*corev1.Pod, 0, min(limit, len(pods)))
	for i := range pods {
		if len(selected) == limit {
			break
		}
		podImage := pods[i].Annotations[imageAnnotationKey]
		if pods[i].DeletionTimestamp != nil || (podImage != "" && podImage == currentImage) {
			continue
		}
		selected = append(selected, &pods[i])
	}
	return selected
}

func selectWorkspaceSpecUpgrades(pods []corev1.Pod, currentImage string, limit int) []*corev1.Pod {
	if limit <= 0 {
		return nil
	}

	selected := make([]*corev1.Pod, 0, min(limit, len(pods)))
	for i := range pods {
		if pods[i].DeletionTimestamp != nil || pods[i].Annotations[imageAnnotationKey] != currentImage || hasCurrentWorkspaceSpec(&pods[i]) {
			continue
		}
		selected = append(selected, &pods[i])
		if len(selected) == limit {
			break
		}
	}
	return selected
}

type executePayload struct {
	Command        string            `json:"command"`
	ConversationId string            `json:"conversation_id"`
	Env            map[string]string `json:"env"`
}

type executeResponse struct {
	CommandStatus  string `json:"command_status"`
	Response       string `json:"response"`
	ConversationId string `json:"conversation_id"`
	Error          string `json:"error,omitempty"`
}

// ErrWorkspaceCommandFailed wraps every workspace-reported command
// failure so callers can errors.Is-discriminate them from transport
// failures.
var ErrWorkspaceCommandFailed = stderrors.New("workspace command failed")

// CommandFailure carries the structured failure shape reported by the
// workspace agent (status + raw stderr). It satisfies errors.Is for
// ErrWorkspaceCommandFailed so existing call-site discrimination keeps
// working, and lets callers errors.As to inspect Status / StdErr
// (e.g. to detect "exit status 1" from grep/find/jq for which empty
// output is a normal result, not a failure).
type CommandFailure struct {
	Status string // agent-reported status, typically "failed"
	StdErr string // raw error string from the workspace agent
}

func (e *CommandFailure) Error() string {
	return fmt.Sprintf("%s: status=%q error=%q", ErrWorkspaceCommandFailed,
		e.Status, e.StdErr)
}

func (e *CommandFailure) Is(target error) bool {
	return target == ErrWorkspaceCommandFailed
}

// stderrExitStatus1 is the verbatim form the workspace agent reports
// when a process exited with code 1. Centralised here so callers
// that need to discriminate that exact case (e.g. reclassifying
// grep-family no-match exits) do not sprinkle the literal across
// the codebase; if the agent ever changes the format, this is the
// single update site.
const stderrExitStatus1 = "exit status 1"

// exitStatusRe matches the agent's report of a process that actually
// ran. It is the only failure shape the agent produces from cmd.Run();
// every other command_status:"failed" is a pre-execution rejection
// (empty command, bad workspace path, security validation), where
// nothing ran and there is no exit code to speak of. The trailing
// remainder is optional because "exit status 1: something" is a shape
// callers already treat as reachable.
var exitStatusRe = regexp.MustCompile(`^exit status (\d+)(?::.*)?$`)

// ExitCodeFromFailure returns the process exit code the agent reported,
// and whether err carried one at all. A false second return means the
// command did not run (or did not fail through the agent), so callers
// must not present an exit code for it -- reporting a flat 1 there
// states a specific wrong number instead of an honest unknown.
//
// Lives here beside stderrExitStatus1 for the reason that constant
// gives: one update site if the agent's format ever changes.
func ExitCodeFromFailure(err error) (int, bool) {
	var cf *CommandFailure
	if !stderrors.As(err, &cf) {
		return 0, false
	}
	m := exitStatusRe.FindStringSubmatch(strings.TrimSpace(cf.StdErr))
	if m == nil {
		return 0, false
	}
	code, convErr := strconv.Atoi(m[1])
	if convErr != nil {
		return 0, false
	}
	return code, true
}

// IsExitStatus1Failure reports whether err is a *CommandFailure whose
// stderr is exactly "exit status 1" (after trimming surrounding
// whitespace). Used by the shell tool to distinguish the grep-family
// no-match exit from richer command failures without exposing the
// literal string to every caller.
//
// Deliberately stricter than ExitCodeFromFailure: it stays an exact
// match on stderrExitStatus1, because "exit status 1: something" is a
// richer failure that must NOT be reclassified as a grep no-match.
func IsExitStatus1Failure(err error) bool {
	var cf *CommandFailure
	if !stderrors.As(err, &cf) {
		return false
	}
	return strings.TrimSpace(cf.StdErr) == stderrExitStatus1
}

// classifyExecuteResponse returns a *CommandFailure (wrapping
// ErrWorkspaceCommandFailed) when the workspace agent reports a failure.
// Empty status + empty error stays success for backward-compat with
// legacy / minimal agents.
func classifyExecuteResponse(result executeResponse) error {
	if result.Error == "" && (result.CommandStatus == "" || result.CommandStatus == "success") {
		return nil
	}
	return &CommandFailure{Status: result.CommandStatus, StdErr: result.Error}
}

// isAgentContractViolation flags status="success" + non-empty Error —
// the agent contradicting itself. The only failure shape that warrants Warn.
func isAgentContractViolation(result executeResponse) bool {
	return result.CommandStatus == "success" && result.Error != ""
}

func (w *workspaceManager) ExecuteCommand(ctx *security.RequestContext, accountId string, conversationId string, command string, env map[string]string) (out string, err error) {
	if accountId == "" {
		ctx.GetLogger().Error("workspace: accountId is required for direct execution")
		return "", fmt.Errorf("workspace: accountId is required")
	}

	logger := ctx.GetLogger()
	cmdLog := egressfilter.RedactForLogPrefix(command, 100)
	if len(command) > 100 {
		cmdLog += "..."
	}
	logger.Info("workspace: executing command", "command_preview", cmdLog, "account_id", accountId, "conversation_id", conversationId)

	command = scopedCommand(ctx.GetContext(), command)

	reportNbctl := config.Config.LlmServerWorkspaceNbctlEnabled && env[ENV_NB_NBCTL_REPORT] != ""
	env, err = w.commandEnv(ctx, accountId, conversationId, env)
	if err != nil {
		return "", err
	}
	token := env[ENV_NB_WORKSPACE_TOKEN]
	defer func() {
		if reportNbctl && token != "" {
			out = appendNbctlReport(ctx, out, token)
		}
		out = scrubToken(out, token)
		if err != nil && token != "" && strings.Contains(err.Error(), token) {
			err = fmt.Errorf("%s", scrubToken(err.Error(), token))
		}
	}()
	payload := executePayload{
		Command:        command,
		ConversationId: conversationId,
		Env:            env,
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed to marshal payload: %w", err)
	}
	if dockerMode() {
		resp, err := dockerAPIRequest(ctx.GetContext(), w.httpClient, accountId, http.MethodPost, "/execute", nil, jsonData)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		resultRaw, readErr := readDockerWorkspaceBody(resp.Body, dockerCommandBodyLimit)
		if readErr != nil {
			return "", fmt.Errorf("read Docker workspace response: %w", readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("docker workspace returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(resultRaw)))
		}
		var result executeResponse
		if err := json.Unmarshal(resultRaw, &result); err != nil {
			return string(resultRaw), fmt.Errorf("failed to decode response: %w", err)
		}
		if cmdErr := classifyExecuteResponse(result); cmdErr != nil {
			return result.Response, cmdErr
		}
		return result.Response, nil
	}

	clientset, err := getKubeClient(100, 200)
	if err != nil {
		return "", err
	}

	namespace := config.Config.LlmServerCodeAgentNamespace
	podName := fmt.Sprintf("workspace-%s", strings.ToLower(accountId))

	// 1. Get Pod Info to find IP
	pod, err := clientset.CoreV1().Pods(namespace).Get(ctx.GetContext(), podName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get pod info: %w", err)
	}

	// Bail early when the pod cannot serve requests so that callers like
	// ExecuteOrLazyCreate can treat the error as recoverable and recreate.
	if terminal, reason := isPodInTerminalState(pod); terminal {
		return "", fmt.Errorf("workspace pod is not ready: %s", reason)
	}

	podIP := pod.Status.PodIP
	if podIP == "" {
		return "", fmt.Errorf("workspace pod is not ready: pod IP is not assigned yet")
	}

	workspaceToken := ""
	for _, envVar := range pod.Spec.Containers[0].Env {
		if envVar.Name == ENV_NB_WORKSPACE_TOKEN {
			workspaceToken = envVar.Value
			break
		}
	}

	// 2. Try Direct IP Execution (Fastest, works in-cluster)
	// Skip direct execution if in testing mode to avoid timeout
	isTestMode := config.Config.Env == "testing" || config.Config.Env == "local-test"
	if !isTestMode {
		// Also check if running via go test
		for _, arg := range os.Args {
			if strings.HasPrefix(arg, "-test.") {
				isTestMode = true
				break
			}
		}
	}

	if !isTestMode {
		directUrl := fmt.Sprintf("http://%s:%d/execute", podIP, config.Config.LlmServerWorkspacePort)
		resp, directErr := w.executeDirect(ctx, directUrl, jsonData, workspaceToken, podName)
		if directErr == nil {
			logger.Info("workspace: command execution successful via direct IP", "pod_name", podName)
			return resp, nil
		}
		// Skip proxy fallback for command failures — proxy retry would
		// just re-run the same command and surface the same failure.
		if stderrors.Is(directErr, ErrWorkspaceCommandFailed) {
			return resp, directErr
		}
		logger.Info("workspace: direct IP execution failed, falling back to proxy", "pod_name", podName, "error", directErr)
	} else {
		logger.Info("workspace: skipping direct IP execution in test mode", "env", config.Config.Env)
	}

	// 3. Fallback: Execute via K8s Proxy (works locally and in-cluster)
	logger.Info("workspace: executing command via k8s proxy", "pod_name", podName)
	resultRaw, err := clientset.CoreV1().RESTClient().Post().
		Namespace(namespace).
		Resource("pods").
		Name(fmt.Sprintf("%s:%d", podName, config.Config.LlmServerWorkspacePort)).
		SubResource("proxy").
		Suffix("execute").
		Body(jsonData).
		SetHeader("Content-Type", "application/json").
		SetHeader("X-Workspace-Token", workspaceToken).
		Do(ctx.GetContext()).
		Raw()

	if err != nil {
		logger.Error("workspace: failed to execute command via proxy", "pod_name", podName, "error", err)
		return "", fmt.Errorf("failed to execute command via proxy: %w", err)
	}

	return handleProxyResult(resultRaw, logger, podName)
}

// handleProxyResult decodes & classifies a k8s-proxy /execute payload; split
// out so tests can feed raw bytes (the proxy RESTClient can't target httptest).
func handleProxyResult(resultRaw []byte, logger *slog.Logger, podName string) (string, error) {
	var result executeResponse
	if err := json.Unmarshal(resultRaw, &result); err != nil {
		return string(resultRaw), fmt.Errorf("failed to decode response: %w", err)
	}

	resp, err := classifyAndLogResult(result, logger, podName, "proxy")
	if err == nil {
		logger.Info("workspace: command execution successful via proxy", "pod_name", podName)
	}
	return resp, err
}

// classifyAndLogResult is the post-decode step shared by direct IP & proxy.
// Info for routine failures, Warn only on agent contract violations.
// result.Response is never logged: may carry creds / SELECT rows; tool layer scrubs.
func classifyAndLogResult(result executeResponse, logger *slog.Logger, podName string, route string) (string, error) {
	cmdErr := classifyExecuteResponse(result)
	if cmdErr == nil {
		return result.Response, nil
	}
	logFn := logger.Info
	msg := "workspace: command reported failure via " + route
	if isAgentContractViolation(result) {
		logFn = logger.Warn
		msg = "workspace: command reported success but with error via " + route + " (agent contract violation)"
	}
	logFn(msg,
		"pod_name", podName,
		"command_status", result.CommandStatus,
		"command_error", result.Error,
	)
	return result.Response, cmdErr
}

// workspaceFileAPIClient is the direct-to-pod client for the file API (list,
// read, stream, save, delete). It fails fast only when the pod cannot be
// reached (the dial), so a caller outside the cluster still falls back to the
// k8s proxy quickly, but gives a reachable pod time to answer and send the
// file. With a 200 ms header / 500 ms total limit, a pod slow on a session's
// first request, or a large file, fell through to the proxy, which fails on
// clusters that do not allow pods/proxy: on dev, 74 of 1153 saves in a week,
// every one of them lost.
//
// It is shared, so idle connections are pooled like the manager's own client
// (idle ones closed after 90 s): workspace pods come and go, and an unbounded
// idle pool would keep connections to every old pod IP.
var workspaceFileAPIClient = &http.Client{
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
	},
	Timeout: 30 * time.Second,
}

func (w *workspaceManager) callWorkspaceAPI(ctx *security.RequestContext, accountId string, method string, endpoint string, queryParams map[string]string, body any) ([]byte, error) {
	if accountId == "" {
		return nil, fmt.Errorf("workspace: accountId is required")
	}

	logger := ctx.GetLogger()
	logger.Debug("workspace: calling API", "method", method, "endpoint", endpoint, "account_id", accountId)
	if dockerMode() {
		return w.callWorkspaceAPIWithClient(ctx, accountId, method, endpoint, queryParams, body, w.httpClient)
	}

	clientset, err := getKubeClient(100, 200)
	if err != nil {
		return nil, err
	}

	namespace := config.Config.LlmServerCodeAgentNamespace
	podName := fmt.Sprintf("workspace-%s", strings.ToLower(accountId))

	// 1. Get Pod Info
	pod, err := clientset.CoreV1().Pods(namespace).Get(ctx.GetContext(), podName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get pod info: %w", err)
	}

	if terminal, reason := isPodInTerminalState(pod); terminal {
		return nil, fmt.Errorf("workspace pod is not ready: %s", reason)
	}

	podIP := pod.Status.PodIP
	if podIP == "" {
		return nil, fmt.Errorf("workspace pod is not ready: pod IP is not assigned yet")
	}

	workspaceToken := ""
	for _, envVar := range pod.Spec.Containers[0].Env {
		if envVar.Name == ENV_NB_WORKSPACE_TOKEN {
			workspaceToken = envVar.Value
			break
		}
	}

	// Prepare request body
	var bodyBytes []byte
	if body != nil {
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal body: %w", err)
		}
	}

	// Helper to build URL with query params
	buildURL := func(baseURL string) string {
		if len(queryParams) == 0 {
			return baseURL
		}
		u, err := url.Parse(baseURL)
		if err != nil {
			return baseURL
		}
		q := u.Query()
		for k, v := range queryParams {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
		return u.String()
	}

	// 2. Try Direct IP Execution
	// Note: method is GET, POST, DELETE etc.
	directUrl := buildURL(fmt.Sprintf("http://%s:%d%s", podIP, config.Config.LlmServerWorkspacePort, endpoint))

	httpClient := workspaceFileAPIClient
	req, err := http.NewRequestWithContext(ctx.GetContext(), method, directUrl, bytes.NewBuffer(bodyBytes))
	if err == nil {
		req.Header.Set("Content-Type", "application/json")
		if workspaceToken != "" {
			req.Header.Set("X-Workspace-Token", workspaceToken)
		}
		resp, directErr := httpClient.Do(req)
		if directErr == nil {
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				logger.Debug("workspace: API call successful via direct IP", "method", method, "endpoint", endpoint, "status", resp.StatusCode)
				return io.ReadAll(resp.Body)
			}
			errBody, _ := io.ReadAll(resp.Body)
			logger.Warn("workspace: direct API call returned non-2xx status", "status", resp.StatusCode, "body", string(errBody))
			return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(errBody))
		}
		logger.Info("workspace: direct API call failed, falling back to proxy", "error", directErr, "endpoint", endpoint)
	}

	// 3. Fallback: K8s Proxy
	logger.Debug("workspace: calling API via k8s proxy", "method", method, "endpoint", endpoint)
	reqProxy := clientset.CoreV1().RESTClient().Verb(method).
		RequestURI(fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%d/proxy%s", namespace, podName, config.Config.LlmServerWorkspacePort, endpoint))

	for k, v := range queryParams {
		reqProxy.Param(k, v)
	}

	if bodyBytes != nil {
		reqProxy.Body(bodyBytes)
		reqProxy.SetHeader("Content-Type", "application/json")
	}
	reqProxy.SetHeader("X-Workspace-Token", workspaceToken)

	resultRaw, err := reqProxy.Do(ctx.GetContext()).Raw()
	if err != nil {
		logger.Error("workspace: proxy API call failed", "method", method, "endpoint", endpoint, "error", err)
		return nil, fmt.Errorf("proxy call failed: %w", err)
	}

	logger.Debug("workspace: API call successful via proxy", "method", method, "endpoint", endpoint)
	return resultRaw, nil
}

// callWorkspaceAPIWithClient is like callWorkspaceAPI but uses the provided HTTP client
// for direct IP calls, allowing callers to control the timeout for long-running operations.
func (w *workspaceManager) callWorkspaceAPIWithClient(ctx *security.RequestContext, accountId string, method string, endpoint string, queryParams map[string]string, body any, httpClient *http.Client) ([]byte, error) {
	if accountId == "" {
		return nil, fmt.Errorf("workspace: accountId is required")
	}

	logger := ctx.GetLogger()
	logger.Debug("workspace: calling API with custom client", "method", method, "endpoint", endpoint, "account_id", accountId)

	var bodyBytes []byte
	var bodyReader io.ReadSeeker
	contentType := "application/json"
	if stream, ok := body.(io.ReadSeeker); ok {
		bodyReader = stream
		contentType = "application/octet-stream"
	} else if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal body: %w", err)
		}
		bodyReader = bytes.NewReader(bodyBytes)
	}
	rewind := func() (io.Reader, error) {
		if bodyReader == nil {
			return nil, nil
		}
		if _, err := bodyReader.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("rewind workspace upload: %w", err)
		}
		if contentType == "application/json" {
			return bodyReader, nil
		}
		return io.NopCloser(bodyReader), nil
	}

	buildURL := func(baseURL string) string {
		if len(queryParams) == 0 {
			return baseURL
		}
		u, err := url.Parse(baseURL)
		if err != nil {
			return baseURL
		}
		q := u.Query()
		for k, v := range queryParams {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
		return u.String()
	}

	if dockerMode() {
		resp, err := dockerAPIRequest(ctx.GetContext(), httpClient, accountId, method, endpoint, queryParams, bodyBytes)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		respBody, readErr := readDockerWorkspaceBody(resp.Body, dockerWorkspaceAPIBodyLimit())
		if readErr != nil {
			return nil, fmt.Errorf("read Docker workspace response: %w", readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("docker workspace returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
		}
		return respBody, nil
	}

	// Local mode: bypass K8s entirely, call a local code-analysis server directly
	if localURL := config.Config.LlmServerWorkspaceLocalUrl; localURL != "" {
		directUrl := buildURL(fmt.Sprintf("%s%s", strings.TrimRight(localURL, "/"), endpoint))
		logger.Debug("workspace: using local URL", "url", directUrl)
		reader, rewindErr := rewind()
		if rewindErr != nil {
			return nil, rewindErr
		}
		req, reqErr := http.NewRequestWithContext(ctx.GetContext(), method, directUrl, reader)
		if reqErr != nil {
			return nil, fmt.Errorf("failed to build local request: %w", reqErr)
		}
		req.Header.Set("Content-Type", contentType)
		if localToken := config.Config.LlmServerWorkspaceLocalToken; localToken != "" {
			req.Header.Set("X-Workspace-Token", localToken)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("local workspace call failed: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		respBody, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			logger.Debug("workspace: API call successful via local URL", "method", method, "endpoint", endpoint, "status", resp.StatusCode)
			return respBody, nil
		}
		return nil, fmt.Errorf("local workspace returned status %d: %s", resp.StatusCode, string(respBody))
	}

	clientset, err := getKubeClient(100, 200)
	if err != nil {
		return nil, err
	}

	namespace := config.Config.LlmServerCodeAgentNamespace
	podName := fmt.Sprintf("workspace-%s", strings.ToLower(accountId))

	pod, err := clientset.CoreV1().Pods(namespace).Get(ctx.GetContext(), podName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get pod info: %w", err)
	}

	if terminal, reason := isPodInTerminalState(pod); terminal {
		// The k8s API confirms the pod backing this account is gone — not
		// merely unreachable — so a caller polling a previously dispatched
		// async run can treat this as proof there is nothing left running to
		// collide with (#38994).
		return nil, fmt.Errorf("%w: workspace pod is not ready: %s", ErrWorkspaceRunLost, reason)
	}

	podIP := pod.Status.PodIP
	if podIP == "" {
		return nil, fmt.Errorf("workspace pod is not ready: pod IP is not assigned yet")
	}

	workspaceToken := ""
	for _, envVar := range pod.Spec.Containers[0].Env {
		if envVar.Name == ENV_NB_WORKSPACE_TOKEN {
			workspaceToken = envVar.Value
			break
		}
	}

	// Try Direct IP Execution using the provided httpClient
	isTestMode := config.Config.Env == "testing" || config.Config.Env == "local-test"
	if !isTestMode {
		for _, arg := range os.Args {
			if strings.HasPrefix(arg, "-test.") {
				isTestMode = true
				break
			}
		}
	}

	if !isTestMode {
		directUrl := buildURL(fmt.Sprintf("http://%s:%d%s", podIP, config.Config.LlmServerWorkspacePort, endpoint))
		reader, rewindErr := rewind()
		if rewindErr != nil {
			return nil, rewindErr
		}
		req, reqErr := http.NewRequestWithContext(ctx.GetContext(), method, directUrl, reader)
		if reqErr == nil {
			req.Header.Set("Content-Type", contentType)
			if workspaceToken != "" {
				req.Header.Set("X-Workspace-Token", workspaceToken)
			}
			resp, directErr := httpClient.Do(req)
			if directErr == nil {
				defer func() { _ = resp.Body.Close() }()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					logger.Debug("workspace: API call successful via direct IP", "method", method, "endpoint", endpoint, "status", resp.StatusCode)
					return io.ReadAll(resp.Body)
				}
				errBody, _ := io.ReadAll(resp.Body)
				logger.Warn("workspace: direct API call returned non-2xx status", "status", resp.StatusCode, "body", string(errBody))
				if resp.StatusCode == http.StatusNotFound {
					// A reachable pod that doesn't recognise the requested
					// resource (an analysis id, a followup run) is the
					// signature of a pod that was replaced since the caller
					// dispatched it — as certain a "this run is gone" signal
					// as isPodInTerminalState above, just discovered a step
					// later once the pod itself answers (#38994).
					return nil, fmt.Errorf("%w: status %d: %s", ErrWorkspaceRunLost, resp.StatusCode, string(errBody))
				}
				return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(errBody))
			}
			logger.Info("workspace: direct API call failed, falling back to proxy", "error", directErr, "endpoint", endpoint)
		}
	}

	// Fallback: K8s Proxy
	logger.Debug("workspace: calling API via k8s proxy", "method", method, "endpoint", endpoint)
	reqProxy := clientset.CoreV1().RESTClient().Verb(method).
		RequestURI(fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%d/proxy%s", namespace, podName, config.Config.LlmServerWorkspacePort, endpoint))

	for k, v := range queryParams {
		reqProxy.Param(k, v)
	}

	if bodyReader != nil {
		reader, err := rewind()
		if err != nil {
			return nil, err
		}
		reqProxy.Body(reader)
		reqProxy.SetHeader("Content-Type", contentType)
	}
	reqProxy.SetHeader("X-Workspace-Token", workspaceToken)

	resultRaw, err := reqProxy.Do(ctx.GetContext()).Raw()
	if err != nil {
		logger.Error("workspace: proxy API call failed", "method", method, "endpoint", endpoint, "error", err)
		return nil, fmt.Errorf("proxy call failed: %w", err)
	}

	logger.Debug("workspace: API call successful via proxy", "method", method, "endpoint", endpoint)
	return resultRaw, nil
}

func (w *workspaceManager) callWorkspaceAPIStream(ctx *security.RequestContext, accountId string, method string, endpoint string, queryParams map[string]string, body any) (io.ReadCloser, error) {
	if accountId == "" {
		return nil, fmt.Errorf("workspace: accountId is required")
	}

	// Prepare request body
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal body: %w", err)
		}
	}

	// Helper to build URL with query params
	buildURL := func(baseURL string) string {
		if len(queryParams) == 0 {
			return baseURL
		}
		u, err := url.Parse(baseURL)
		if err != nil {
			return baseURL
		}
		q := u.Query()
		for k, v := range queryParams {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
		return u.String()
	}

	if dockerMode() {
		resp, err := dockerAPIRequest(ctx.GetContext(), common.HttpClient(), accountId, method, endpoint, queryParams, bodyBytes)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, dockerResponseBodyLimit))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("docker workspace returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
		}
		return resp.Body, nil
	}

	// Local mode: bypass K8s entirely
	if localURL := config.Config.LlmServerWorkspaceLocalUrl; localURL != "" {
		directUrl := buildURL(fmt.Sprintf("%s%s", strings.TrimRight(localURL, "/"), endpoint))
		req, err := http.NewRequestWithContext(ctx.GetContext(), method, directUrl, bytes.NewBuffer(bodyBytes))
		if err != nil {
			return nil, fmt.Errorf("failed to build local stream request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if localToken := config.Config.LlmServerWorkspaceLocalToken; localToken != "" {
			req.Header.Set("X-Workspace-Token", localToken)
		}
		localClient := &http.Client{}
		resp, err := localClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("local workspace stream call failed: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			defer func() { _ = resp.Body.Close() }()
			errBody, _ := io.ReadAll(resp.Body)
			return nil, fmt.Errorf("local workspace stream returned status %d: %s", resp.StatusCode, string(errBody))
		}
		return resp.Body, nil
	}

	clientset, err := getKubeClient(100, 200)
	if err != nil {
		return nil, err
	}

	namespace := config.Config.LlmServerCodeAgentNamespace
	podName := fmt.Sprintf("workspace-%s", strings.ToLower(accountId))

	// 1. Get Pod Info
	pod, err := clientset.CoreV1().Pods(namespace).Get(ctx.GetContext(), podName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get pod info: %w", err)
	}

	if terminal, reason := isPodInTerminalState(pod); terminal {
		return nil, fmt.Errorf("workspace pod is not ready: %s", reason)
	}

	podIP := pod.Status.PodIP
	if podIP == "" {
		return nil, fmt.Errorf("workspace pod is not ready: pod IP is not assigned yet")
	}

	workspaceToken := ""
	for _, envVar := range pod.Spec.Containers[0].Env {
		if envVar.Name == ENV_NB_WORKSPACE_TOKEN {
			workspaceToken = envVar.Value
			break
		}
	}

	// 2. Try Direct IP Execution
	directUrl := buildURL(fmt.Sprintf("http://%s:%d%s", podIP, config.Config.LlmServerWorkspacePort, endpoint))

	httpClient := workspaceFileAPIClient
	req, err := http.NewRequestWithContext(ctx.GetContext(), method, directUrl, bytes.NewBuffer(bodyBytes))
	if err == nil {
		req.Header.Set("Content-Type", "application/json")
		if workspaceToken != "" {
			req.Header.Set("X-Workspace-Token", workspaceToken)
		}
		resp, directErr := httpClient.Do(req)
		if directErr == nil {
			if resp.StatusCode == http.StatusOK {
				return resp.Body, nil
			}
			defer func() { _ = resp.Body.Close() }()
			errBody, _ := io.ReadAll(resp.Body)
			return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(errBody))
		}
		ctx.GetLogger().Info("workspace: direct API stream call failed, falling back to proxy", "error", directErr)
	}

	// 3. Fallback: K8s Proxy
	reqProxy := clientset.CoreV1().RESTClient().Verb(method).
		RequestURI(fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%d/proxy%s", namespace, podName, config.Config.LlmServerWorkspacePort, endpoint))

	for k, v := range queryParams {
		reqProxy.Param(k, v)
	}

	if bodyBytes != nil {
		reqProxy.Body(bodyBytes)
		reqProxy.SetHeader("Content-Type", "application/json")
	}
	reqProxy.SetHeader("X-Workspace-Token", workspaceToken)

	stream, err := reqProxy.Stream(ctx.GetContext())

	if err != nil {
		return nil, fmt.Errorf("proxy stream failed: %w", err)
	}

	return stream, nil
}

func (w *workspaceManager) ListFiles(ctx *security.RequestContext, accountId string, conversationId string, path string) (any, error) {
	ctx.GetLogger().Info("workspace: listing files", "path", path, "account_id", accountId, "conversation_id", conversationId)
	queryParams := map[string]string{
		"path": path,
	}
	if conversationId != "" {
		queryParams["conversation_id"] = conversationId
	}
	// Pod expects GET /api/v1/files
	resp, err := w.callWorkspaceAPI(ctx, accountId, "GET", "/api/v1/files", queryParams, nil)
	if err != nil {
		return nil, err
	}

	var result map[string]any
	if err := json.Unmarshal(resp, &result); err != nil {
		return nil, err
	}
	return result["files"], nil
}

func (w *workspaceManager) ReadFile(ctx *security.RequestContext, accountId string, conversationId string, path string) ([]byte, error) {
	path = scopedPath(ctx.GetContext(), path)
	ctx.GetLogger().Info("workspace: reading file", "path", path, "account_id", accountId, "conversation_id", conversationId)
	queryParams := map[string]string{
		"path": path,
	}
	if conversationId != "" {
		queryParams["conversation_id"] = conversationId
	}
	// Pod expects GET /api/v1/files/content
	return w.callWorkspaceAPI(ctx, accountId, "GET", "/api/v1/files/content", queryParams, nil)
}

func (w *workspaceManager) ReadFileStream(ctx *security.RequestContext, accountId string, conversationId string, path string) (io.ReadCloser, error) {
	path = scopedPath(ctx.GetContext(), path)
	ctx.GetLogger().Info("workspace: reading file stream", "path", path, "account_id", accountId, "conversation_id", conversationId)
	queryParams := map[string]string{
		"path": path,
	}
	if conversationId != "" {
		queryParams["conversation_id"] = conversationId
	}
	// Pod expects GET /api/v1/files/content
	return w.callWorkspaceAPIStream(ctx, accountId, "GET", "/api/v1/files/content", queryParams, nil)
}

func (w *workspaceManager) BatchReadFile(ctx *security.RequestContext, accountId string, conversationId string, paths []string) (any, error) {
	scoped := make([]string, 0, len(paths))
	for _, p := range paths {
		scoped = append(scoped, scopedPath(ctx.GetContext(), p))
	}
	paths = scoped
	ctx.GetLogger().Info("workspace: batch reading files", "paths", paths, "account_id", accountId, "conversation_id", conversationId)
	body := map[string]any{
		"paths": paths,
	}
	if conversationId != "" {
		body["conversation_id"] = conversationId
	}

	resp, err := w.callWorkspaceAPI(ctx, accountId, "POST", "/api/v1/files/read-batch", nil, body)
	if err != nil {
		return nil, err
	}

	var result map[string]any
	if err := json.Unmarshal(resp, &result); err != nil {
		return nil, err
	}
	return result["files"], nil
}

func (w *workspaceManager) SaveFile(ctx *security.RequestContext, accountId string, conversationId string, path string, content string) error {
	path = scopedPath(ctx.GetContext(), path)
	ctx.GetLogger().Info("workspace: saving file", "path", path, "account_id", accountId, "conversation_id", conversationId, "size", len(content))
	body := map[string]string{
		"path":    path,
		"content": content,
	}
	if conversationId != "" {
		body["conversation_id"] = conversationId
	}
	_, err := w.callWorkspaceAPI(ctx, accountId, "POST", "/api/v1/files/save", nil, body)
	return err
}

func (w *workspaceManager) DeleteFile(ctx *security.RequestContext, accountId string, conversationId string, path string) error {
	ctx.GetLogger().Info("workspace: deleting file", "path", path, "account_id", accountId, "conversation_id", conversationId)
	queryParams := map[string]string{
		"path": path,
	}
	if conversationId != "" {
		queryParams["conversation_id"] = conversationId
	}
	_, err := w.callWorkspaceAPI(ctx, accountId, "DELETE", "/api/v1/files/delete", queryParams, nil)
	return err
}

func (w *workspaceManager) executeDirect(ctx *security.RequestContext, url string, data []byte, token string, podName string) (string, error) {
	req, err := http.NewRequestWithContext(ctx.GetContext(), "POST", url, bytes.NewBuffer(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Workspace-Token", token)
	}

	resp, err := w.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("direct execution returned status: %d", resp.StatusCode)
	}

	var result executeResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	return classifyAndLogResult(result, ctx.GetLogger(), podName, "direct IP")
}

// Helpers

func getKubeClient(qps float32, burst int) (*kubernetes.Clientset, error) {
	var (
		restCfg *rest.Config
		err     error
	)

	// Explicit override: load from a kubeconfig file (and optional context). This
	// takes precedence over in-cluster config so llm-server can target a remote
	// cluster for workspace pod operations even when running inside a pod.
	if override := config.Config.LlmServerWorkspaceKubeconfigPath; override != "" {
		loadingRules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: override}
		overrides := &clientcmd.ConfigOverrides{
			CurrentContext: config.Config.LlmServerWorkspaceKubeContext,
		}
		restCfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides).ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("failed to load workspace kubeconfig %q: %w", override, err)
		}
	} else {
		// Try in-cluster config first, then fall back to default kubeconfig discovery.
		restCfg, err = rest.InClusterConfig()
		if err != nil {
			kubeconfig := os.Getenv("KUBECONFIG")
			if kubeconfig == "" {
				kubeconfig = clientcmd.RecommendedHomeFile
			}
			if ctxName := config.Config.LlmServerWorkspaceKubeContext; ctxName != "" {
				loadingRules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig}
				overrides := &clientcmd.ConfigOverrides{CurrentContext: ctxName}
				restCfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides).ClientConfig()
			} else {
				restCfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
			}
			if err != nil {
				return nil, fmt.Errorf("failed to create kubernetes config: %w", err)
			}
		}
	}

	restCfg.QPS = qps
	restCfg.Burst = burst

	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}
	return clientset, nil
}
