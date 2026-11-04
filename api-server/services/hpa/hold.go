package hpa

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"nudgebee/services/internal/database"

	"github.com/jmoiron/sqlx"
)

const statusPresent = "present"

// Hold is what an apply needs to know about one workload: which resources its HPA
// holds, and what the workload runs with now. Nothing is held when the status reads
// unknown or absent, but the current values are still there.
type Hold struct {
	spec       *storedHPA
	containers map[string]containerResources
}

// containerResources is the part of a container in k8s_workloads.meta an apply
// reads back. Values stay as discovery stored them.
type containerResources struct {
	Name      string `json:"name"`
	Resources struct {
		Requests map[string]any `json:"requests"`
		Limits   map[string]any `json:"limits"`
	} `json:"resources"`
}

// LoadHold reads the Hold of the workload with this cloud resource id. The id is
// the row's own key: meta.controller and meta.controllerKind name the workload's
// owner when it has one, so they would miss the row a Rollout or operator manages.
func LoadHold(ctx context.Context, tenantId, accountId, resourceId string) (Hold, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return Hold{}, err
	}
	return loadHold(ctx, dbms.Db, tenantId, accountId, resourceId)
}

func loadHold(ctx context.Context, db *sqlx.DB, tenantId, accountId, resourceId string) (Hold, error) {
	var row struct {
		Status     string `db:"status"`
		HPA        []byte `db:"hpa"`
		Containers []byte `db:"containers"`
	}
	err := db.GetContext(ctx, &row, `
		SELECT w.hpa, w.meta->'config'->'containers' AS containers,
		       fn_k8s_workload_hpa_status(w.hpa, w.created_at, (
		           SELECT a.connection_status FROM agent a
		           WHERE a.cloud_account_id = w.cloud_account_id AND a.type = 'k8s' LIMIT 1
		       )) AS status
		FROM k8s_workloads w
		WHERE w.tenant_id = $1 AND w.cloud_account_id = $2 AND w.cloud_resource_id = $3`,
		tenantId, accountId, resourceId)
	if errors.Is(err, sql.ErrNoRows) {
		return Hold{}, nil
	}
	if err != nil {
		return Hold{}, fmt.Errorf("read workload HPA: %w", err)
	}
	if row.Status != statusPresent {
		row.HPA = nil
	}
	return NewHold(row.HPA, row.Containers)
}

// NewHold builds a Hold from a k8s_workloads.hpa value, empty when nothing is held,
// and the workload's meta.config.containers.
func NewHold(storedSpec, workloadContainers []byte) (Hold, error) {
	var spec *storedHPA
	if len(storedSpec) > 0 {
		if err := json.Unmarshal(storedSpec, &spec); err != nil {
			return Hold{}, fmt.Errorf("read stored HPA: %w", err)
		}
	}
	var containers []containerResources
	if len(workloadContainers) > 0 {
		if err := json.Unmarshal(workloadContainers, &containers); err != nil {
			return Hold{}, fmt.Errorf("read workload containers: %w", err)
		}
	}
	byName := make(map[string]containerResources, len(containers))
	for _, c := range containers {
		byName[c.Name] = c
	}
	return Hold{spec: spec, containers: byName}, nil
}

// HPAName is the name of the HPA behind this hold.
func (h Hold) HPAName() string {
	if h.spec == nil {
		return ""
	}
	return h.spec.Name
}

// Held reports whether the HPA's scaling depends on this resource's request on this
// container. Only a Utilization target does, being a percentage of the request: a
// Resource metric sums every container's request, a ContainerResource metric reads
// one. Absolute targets and custom metrics hold nothing. Keep in sync with
// hpa_data_for_container in ml-k8s-server vertical_rightsizing/models/objects.py.
func (h Hold) Held(container, resource string) bool {
	if h.spec == nil {
		return false
	}
	for _, m := range h.spec.Metrics {
		if m.TargetType != "Utilization" || m.Resource != resource {
			continue
		}
		if m.Type == "Resource" || (m.Type == "ContainerResource" && m.Container == container) {
			return true
		}
	}
	return false
}

// Current returns the request and limit the workload runs with today, as discovery
// last saw them, and false when the container is not on the row.
func (h Hold) Current(container, resource string) (request, limit any, ok bool) {
	c, ok := h.containers[container]
	if !ok {
		return nil, nil, false
	}
	return c.Resources.Requests[resource], c.Resources.Limits[resource], true
}
