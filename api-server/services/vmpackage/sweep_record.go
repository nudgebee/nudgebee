package vmpackage

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
)

// vmSourceSweep marks a vm-<ip> row filed from a sweep alone, before any
// inventory ran on the host, so those rows can be told apart (and reaped)
// later without touching rows backed by a real inventory.
const (
	vmSourceInventory = "vmpackage"
	vmSourceSweep     = "sweep"
)

// defaultSSHPort is the port a forager ssh-access sibling dials when its
// labels carry none.
const defaultSSHPort = 22

// sshAccessPort reports whether the discovery datasource has an enabled
// ssh-access sibling (forager registers it as "<datasource_key>:ssh" when the
// discovery datasource sets ssh_access) and the port that sibling dials.
//
// The sibling is what makes a swept host usable without an inventory: the
// assistant's remote-command tool reaches a vm-<ip> row through it. Without
// one, a row filed from a sweep would be a host nothing can act on, so the
// caller files no rows at all.
func sshAccessPort(dbms *database.DatabaseManager, ownAccountID, datasourceKey string) (int, bool, error) {
	var labels string
	err := dbms.Db.Get(&labels, `
		SELECT COALESCE(i.labels::text, '')
		FROM integrations i
		JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id AND ica.cloud_account_id = $1
		JOIN integration_config_values k ON k.integration_id = i.id AND k.name = 'datasource_key' AND k.value = $2
		WHERE i.type = 'ssh' AND i.status = 'enabled'
		LIMIT 1`,
		ownAccountID, datasourceKey+":ssh")
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("vmpackage: look up ssh-access sibling: %w", err)
	}
	var parsed struct {
		Port int `json:"port"`
	}
	if labels != "" {
		_ = common.UnmarshalJson([]byte(labels), &parsed)
	}
	if parsed.Port <= 0 {
		parsed.Port = defaultSSHPort
	}
	return parsed.Port, true, nil
}

// recordSweptSSHHosts files a vm-<ip> row under the agent's own account for
// every swept host that answered on the ssh-access sibling's port and that
// resolveTargets did not already match to an existing resource. It runs before
// the inventory gate, so a datasource with no content pack, or one whose
// inventory batch fails, still lists its reachable hosts.
//
// Only hosts with the SSH port open are filed, and only when the sibling
// exists: printers and appliances that answer on 3389/5985, or any host on a
// datasource the server cannot SSH through, stay out of the VM inventory.
// Returns how many rows were filed or refreshed.
func recordSweptSSHHosts(logger *slog.Logger, dbms *database.DatabaseManager, ds DiscoveryDatasource, datasourceKey string, hosts []SweepHost, resolved map[string]resolvedTarget) int {
	port, ok, err := sshAccessPort(dbms, ds.AccountID, datasourceKey)
	if err != nil {
		logger.Warn("vmpackage: ssh-access sibling lookup failed, not recording swept hosts", "error", err)
		return 0
	}
	if !ok {
		return 0
	}

	recorded := 0
	for _, h := range hosts {
		if _, matched := resolved[h.IP]; matched {
			continue
		}
		if !slices.Contains(h.OpenPorts, port) {
			continue
		}
		id, err := findOrCreateVMResource(dbms, ds.TenantID, ds.AccountID, h.IP, vmSourceSweep)
		if err != nil {
			logger.Error("vmpackage: record swept host failed", "host", h.IP, "error", err)
			continue
		}
		active, err := markVMSeen(dbms, ds.TenantID, ds.AccountID, id)
		if err != nil {
			logger.Warn("vmpackage: stamp last_seen failed", "cloud_resource_id", id, "error", err)
		} else if !active {
			// Decommissioned by the operator: stamped, left retired, not counted.
			continue
		}
		recorded++
	}
	return recorded
}

// recentSweepWindow is how long after a sweep an agent reconnect does not
// trigger another one.
const recentSweepWindow = "5 minutes"

// RecentlySwept reports whether the account was swept or scanned within the
// last few minutes: a vm-<ip> row seen by a sweep, or a scan attempt started.
// The agent-connect trigger skips such an account, so reconnect loops and
// duplicate agents on one key cannot re-inventory the network every time.
func RecentlySwept(dbms *database.DatabaseManager, accountID string) (bool, error) {
	var recent bool
	err := dbms.Db.Get(&recent, `
		SELECT EXISTS (
			SELECT 1 FROM cloud_resourses
			WHERE account = $1 AND resourse_id LIKE 'vm-%' AND last_seen > now() - $2::interval
		) OR EXISTS (
			SELECT 1 FROM vm_scan_status
			WHERE cloud_account_id = $1 AND scanned_at > now() - $2::interval
		)`, accountID, recentSweepWindow)
	if err != nil {
		return false, fmt.Errorf("vmpackage: recent sweep check: %w", err)
	}
	return recent, nil
}
