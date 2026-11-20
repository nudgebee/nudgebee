package hpa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/relay"
	"nudgebee/services/security"
)

const (
	// ReplicaWriteAction is the agent action that sets a workload's replica count.
	ReplicaWriteAction = "replica_rightsizing"

	replicaLookupTimeoutSeconds = 10

	// unknownReplicas is a target that could not be read. It is handled as a non-zero
	// write, the case that is refused.
	unknownReplicas = -1

	lookupFailedMessage = "Couldn't confirm whether an HPA manages this workload, so the scale wasn't sent. Try again in a moment."
)

// Target is the object a replica write scales, as the write names it. An HPA's
// scaleTargetRef points at that object, which may be the owner of the row the write
// started from.
type Target struct {
	Namespace, Kind, Name string
}

// ReplicaWriteFromParams reads the target and replica count of a replica write.
// Params arrive as JSON from a client or as Go values from an event, where name and
// namespace are pointers and the count may be a string.
func ReplicaWriteFromParams(params map[string]any) (Target, int) {
	return Target{
		Namespace: paramString(params["namespace"]),
		Kind:      paramString(params["kind"]),
		Name:      paramString(params["name"]),
	}, ReplicaCount(params["replica_count"])
}

func paramString(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case *string:
		if v != nil {
			return *v
		}
	}
	return ""
}

// ReplicaCount reads a replica count, which callers send as a number or a numeric
// string. A value it can't read is treated as a non-zero write.
func ReplicaCount(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		if count, err := strconv.Atoi(strings.TrimSpace(paramString(value))); err == nil {
			return count
		}
		return unknownReplicas
	}
}

// fetchNamespaceHPAs is a var so tests can answer without a cluster.
var fetchNamespaceHPAs = func(ctx context.Context, accountId, namespace string) (map[string]any, error) {
	return relay.ExecuteContext(ctx, relay.RelayExecuteRequest{
		Body: relay.ActionExecuteBody{
			AccountID:  accountId,
			ActionName: "get_resource",
			ActionParams: map[string]any{
				"group":         "autoscaling",
				"version":       "v2",
				"resource_type": "horizontalpodautoscalers",
				"namespace":     namespace,
			},
			Origin: "services-server",
		},
		NoSinks:        true,
		Cache:          false,
		TimeoutSeconds: replicaLookupTimeoutSeconds,
		MaxAttempts:    1,
	})
}

type namespaceHPAs struct {
	hpas []agentHPA
	err  error
}

// listNamespaceHPAs asks the cluster, once per request: a precheck and the apply that
// follows it read the same answer. It is never kept longer, because a refusal that
// rests on an old answer is the thing this check exists to avoid.
func listNamespaceHPAs(ctx context.Context, accountId, namespace string) ([]agentHPA, error) {
	key := "hpa-list/" + accountId + "/" + namespace
	memo := security.RequestMemo(ctx)
	if memo != nil {
		if found, ok := memo.Load(key); ok {
			result := found.(namespaceHPAs)
			return result.hpas, result.err
		}
	}
	var result namespaceHPAs
	response, err := fetchNamespaceHPAs(ctx, accountId, namespace)
	var agentErr *relay.AgentError
	if err != nil && !errors.As(err, &agentErr) {
		result.err = err
	} else {
		// An agent failure comes with its envelope; parsing it tells an agent that
		// will never answer (too old, no RBAC) from one that failed this time.
		result.hpas, result.err = parseResponse(response)
	}
	if memo != nil {
		memo.Store(key, result)
	}
	return result.hpas, result.err
}

// CheckReplicaWrite returns the refusal for setting target to replicas, or nil when
// the write can go ahead. It asks the cluster live: the write happens now, so an
// hour-old snapshot isn't good enough.
//
// A failed lookup refuses, except for a target of 0, which works today with the relay
// down and which a plain HPA leaves alone. An agent that will never answer, being too
// old or lacking RBAC, is not a failed lookup: refusing would block every scale on
// that account for good, so the write goes ahead as it does today.
func CheckReplicaWrite(ctx context.Context, logger *slog.Logger, accountId string, target Target, replicas int) error {
	if target.Namespace == "" || target.Kind == "" || target.Name == "" {
		return lookupFailure(logger, accountId, target, replicas, errors.New("the write names no complete target"))
	}
	hpas, err := listNamespaceHPAs(ctx, accountId, target.Namespace)
	if err != nil {
		var unsupported *unsupportedError
		if errors.As(err, &unsupported) {
			logger.Info("replica write not checked against HPAs", "account_id", accountId, "reason", unsupported.reason)
			return nil
		}
		return lookupFailure(logger, accountId, target, replicas, err)
	}
	return replicaRefusal(hpas, target, replicas)
}

func lookupFailure(logger *slog.Logger, accountId string, target Target, replicas int, err error) error {
	logger.Warn("HPA lookup for a replica write failed", "account_id", accountId, "namespace", target.Namespace,
		"kind", target.Kind, "name", target.Name, "error", err)
	if replicas == 0 {
		return nil
	}
	return common.ErrorBadRequest(lookupFailedMessage)
}

// replicaRefusal decides a write against the namespace's HPAs. The HPA controller
// leaves a target at 0 replicas alone and resumes once it is above 0, so writes to and
// from 0 stick. Two autoscalers break that: an HPA with minReplicas 0, and one KEDA
// owns, both of which scale to and from 0 themselves. Every other write to an
// HPA-managed workload is reverted within one sync.
func replicaRefusal(hpas []agentHPA, target Target, replicas int) error {
	h := targetingHPA(hpas, target)
	if h == nil {
		return nil
	}
	if replicas == 0 {
		if owner := zeroScaler(h); owner != "" {
			return common.ErrorBadRequest(fmt.Sprintf("Scaled to zero by %s itself; a manual scale to 0 would be undone.", owner))
		}
		return nil
	}
	if targetAtZero(h) {
		return nil
	}
	minReplicas := 1
	if h.Spec.MinReplicas != nil {
		minReplicas = *h.Spec.MinReplicas
	}
	return common.ErrorBadRequest(fmt.Sprintf("Managed by HPA %s (min %d, max %d). Scaling here would be reverted by the HPA; change its min/max instead.",
		h.Metadata.Name, minReplicas, h.Spec.MaxReplicas))
}

// targetAtZero reports whether the HPA's target is at 0 replicas. Kubernetes omits
// currentReplicas at 0, and also before an HPA's first sync, so the field alone can't
// tell a stopped workload from a running one. ScalingDisabled is set only for the
// first.
func targetAtZero(h *agentHPA) bool {
	if h.Status.CurrentReplicas != 0 {
		return false
	}
	for _, condition := range h.Status.Conditions {
		if condition.Type == "ScalingActive" && condition.Reason == "ScalingDisabled" {
			return true
		}
	}
	return false
}

// targetingHPA finds the HPA on target, the first by name when there are several, as
// the sync does.
func targetingHPA(hpas []agentHPA, target Target) *agentHPA {
	var found *agentHPA
	for i := range hpas {
		h := &hpas[i]
		ref := h.Spec.ScaleTargetRef
		if h.Metadata.Namespace != target.Namespace || ref.Name != target.Name || !strings.EqualFold(ref.Kind, target.Kind) {
			continue
		}
		if found == nil || h.Metadata.Name < found.Metadata.Name {
			found = h
		}
	}
	return found
}

// zeroScaler names what scales this workload to 0 on its own, or returns "".
func zeroScaler(h *agentHPA) string {
	for _, owner := range h.Metadata.OwnerReferences {
		if owner.Kind == "ScaledObject" {
			return "KEDA ScaledObject " + owner.Name
		}
	}
	if h.Metadata.Labels["app.kubernetes.io/managed-by"] == "keda-operator" {
		return "KEDA ScaledObject " + h.Metadata.Name
	}
	if h.Spec.MinReplicas != nil && *h.Spec.MinReplicas == 0 {
		return "HPA " + h.Metadata.Name
	}
	return ""
}
