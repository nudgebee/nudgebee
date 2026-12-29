package core

import (
	"database/sql"
	"errors"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// vmPlaceholderPrefix is the resourse_id prefix of a VM the inventory knows only by IP.
const vmPlaceholderPrefix = "vm-"

// instanceIDLabels carry the cloud instance id when the rule kept it
// (node_cloud_info exposes it as `instance_id`).
var instanceIDLabels = []string{"instance_id", "cloud_instance_id"}

// VMSubjectInput is the subset of an event the VM lookup needs.
type VMSubjectInput struct {
	Labels map[string]string
}

// VMSubject is the VM inventory row an alert is about.
type VMSubject struct {
	CloudResourceID string
	Name            string
}

// ResolveVMSubject finds the VM an alert is about in a VM account's inventory,
// by cloud instance id, or by the host of the `instance` label when the alert
// carries no instance id. An instance id that is not in inventory is a miss, not a
// reason to fall back to whichever VM now holds the scrape IP. ok is false for a
// non-VM account, a miss, or an alert carrying neither identifier.
//
// The node-agent `instance` label is the host's machine id (the same id as its
// `machine_id` and `system_uuid` labels), which is not an inventory identifier.
// When the instance id, placeholder and IP lookups all miss, the machine id is
// matched against the one vmpackage discovery recorded on the VM's row.
func ResolveVMSubject(sc *security.RequestContext, accountId string, in VMSubjectInput) (VMSubject, bool) {
	if sc == nil || sc.GetSecurityContext() == nil || accountId == "" {
		return VMSubject{}, false
	}
	instanceID := firstLabel(in.Labels, instanceIDLabels)
	host := instanceHost(in.Labels)
	if instanceID == "" && host == "" {
		return VMSubject{}, false
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return VMSubject{}, false
	}

	tenantId := sc.GetSecurityContext().GetTenantId()
	var row struct {
		ID   string `db:"id"`
		Name string `db:"name"`
	}
	err = dbms.Db.Get(&row, `
		SELECT cr.id::text AS id, cr.name
		FROM cloud_resourses cr
		JOIN cloud_accounts ca ON ca.id = cr.account
		WHERE cr.tenant = $1
		  AND cr.account = $2
		  AND ca.account_type = 'vm'
		  AND cr.is_active IS TRUE
		  AND cr.type IN ('VM', 'compute-instance', 'Microsoft.Compute/virtualMachines', 'compute.googleapis.com/Instance')
		  AND (CASE WHEN $3 <> ''
		            THEN cr.resourse_id = $3
		            ELSE cr.resourse_id = $4
		                 OR cr.meta->>'PrivateIpAddress' = $5
		                 OR cr.meta->>'PublicIpAddress' = $5
		                 OR cr.meta->>'private_ip' = $5
		                 OR cr.meta->>'public_ip' = $5
		       END)
		ORDER BY cr.last_seen DESC NULLS LAST
		LIMIT 1`, tenantId, accountId, instanceID, vmPlaceholderPrefix+host, host)
	if err != nil {
		// Only a clean miss falls through: a database error is not evidence the VM
		// is unknown, and an alert that names an instance id has already said
		// which VM it means.
		if errors.Is(err, sql.ErrNoRows) && instanceID == "" {
			if vm, ok := resolveVMByMachineID(sc, dbms, tenantId, accountId, machineIDFromLabels(in.Labels, host)); ok {
				common.MetricsSubjectResolution(sc.GetContext(), "prometheus", "vm_subject", "resolved", tenantId)
				return vm, true
			}
		}
		common.MetricsSubjectResolution(sc.GetContext(), "prometheus", "vm_subject", "unresolved", tenantId)
		return VMSubject{}, false
	}
	common.MetricsSubjectResolution(sc.GetContext(), "prometheus", "vm_subject", "resolved", tenantId)
	return VMSubject{CloudResourceID: row.ID, Name: row.Name}, true
}

// machineIDFromLabels is the first label value that reads as a machine id, in
// the node-agent's own order of preference. The `instance` host is last: it is
// the machine id on a push-based agent, but an IP or hostname on a scraped one,
// which NormalizeMachineID rejects.
func machineIDFromLabels(labels map[string]string, instanceHost string) string {
	for _, v := range []string{labels["machine_id"], labels["system_uuid"], instanceHost} {
		if id := common.NormalizeMachineID(v); id != "" {
			return id
		}
	}
	return ""
}

// resolveVMByMachineID finds the VM whose recorded machine id equals machineID.
// A machine id shared by more than one active VM in the account (cloned images
// keep /etc/machine-id) names no single VM, so it is a miss: attaching to
// whichever was seen last would put the alert on the wrong host.
func resolveVMByMachineID(sc *security.RequestContext, dbms *database.DatabaseManager, tenantId, accountId, machineID string) (VMSubject, bool) {
	if machineID == "" {
		return VMSubject{}, false
	}
	var rows []struct {
		ID   string `db:"id"`
		Name string `db:"name"`
	}
	err := dbms.Db.Select(&rows, `
		SELECT cr.id::text AS id, cr.name
		FROM cloud_resourses cr
		JOIN cloud_accounts ca ON ca.id = cr.account
		WHERE cr.tenant = $1
		  AND cr.account = $2
		  AND ca.account_type = 'vm'
		  AND cr.is_active IS TRUE
		  AND cr.type IN ('VM', 'compute-instance', 'Microsoft.Compute/virtualMachines', 'compute.googleapis.com/Instance')
		  AND cr.meta->>$3 = $4
		ORDER BY cr.last_seen DESC NULLS LAST
		LIMIT 2`, tenantId, accountId, common.VMMachineIDMetaKey, machineID)
	if err != nil || len(rows) == 0 {
		return VMSubject{}, false
	}
	if len(rows) > 1 {
		// The id itself stays out of the log: systemd treats /etc/machine-id as confidential.
		sc.GetLogger().Warn("vm_subject: machine id is recorded on more than one active VM, leaving the alert unattached",
			"account_id", accountId, "matches", len(rows))
		return VMSubject{}, false
	}
	return VMSubject{CloudResourceID: rows[0].ID, Name: rows[0].Name}, true
}

func firstLabel(labels map[string]string, keys []string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(labels[k]); v != "" {
			return v
		}
	}
	return ""
}

// VMServiceName names the systemd unit or container a VM alert is about, from the
// node-agent `container_id` label (`/system.slice/<unit>.service`, `/docker/<name>`).
// Empty for a host-level alert, and for login sessions, slices and scopes, which
// are not services (same rule as the service map).
func VMServiceName(labels map[string]string) string {
	id := strings.TrimSpace(labels["container_id"])
	switch {
	case strings.HasPrefix(id, "/system.slice/"):
		unit := strings.TrimPrefix(id, "/system.slice/")
		if strings.HasSuffix(unit, ".service") && !strings.Contains(unit, "/") {
			return unit
		}
	case strings.HasPrefix(id, "/docker/"):
		if name := strings.TrimPrefix(id, "/docker/"); name != "" && !strings.Contains(name, "/") {
			return name
		}
	}
	return ""
}
