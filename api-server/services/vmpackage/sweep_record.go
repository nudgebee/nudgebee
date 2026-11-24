package vmpackage

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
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

// firstSweepMaxAddresses caps the scope the first-sweep job will sweep
// repeatedly: a /22. A wider scope takes longer than the sweep timeout at the
// default probe rate, so it would fail and be republished every run.
const firstSweepMaxAddresses = 1024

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

// cidrAddressCount returns how many addresses the CIDRs cover, saturating at
// max+1 so a huge scope cannot overflow. A bare address counts as one; an
// unparseable entry counts as over the limit.
func cidrAddressCount(cidrs []string, max int) int {
	total := 0
	for _, c := range cidrs {
		if addr, err := netip.ParseAddr(c); err == nil && addr.Is4() {
			total++
		} else if p, err := netip.ParsePrefix(c); err == nil && p.Addr().Is4() {
			hostBits := 32 - p.Bits()
			if hostBits >= 31 {
				return max + 1
			}
			total += 1 << hostBits
		} else {
			return max + 1
		}
		if total > max {
			return max + 1
		}
	}
	return total
}

// ListFirstSweepDatasources returns the discovery datasources that should be
// swept now rather than at the next daily scan: enabled, registered within the
// last 24 hours, scanning the agent's own account (no other discovery target),
// with an enabled ssh-access sibling, a scope no wider than a /22, and no
// vm-<ip> row yet under that account. Rows of any state count, so a host the
// operator decommissioned does not make the datasource look unswept.
//
// This closes the gap between connecting a forager and the next daily scan:
// without it a new agent shows an empty VM inventory for up to a day. Once the
// first sweep files a row the datasource drops out of this list; a network
// with no reachable SSH hosts is retried each run for at most the first day.
func ListFirstSweepDatasources(dbms *database.DatabaseManager) ([]DiscoveryDatasource, error) {
	var rows []struct {
		IntegrationID   string         `db:"integration_id"`
		TenantID        string         `db:"tenant_id"`
		AccountID       string         `db:"account_id"`
		TargetAccountID sql.NullString `db:"target_account_id"`
		Labels          string         `db:"labels"`
	}
	err := dbms.Db.Select(&rows, `
		SELECT i.id::text AS integration_id, i.tenant_id::varchar AS tenant_id,
		       own.cloud_account_id::varchar AS account_id,
		       target.cloud_account_id::varchar AS target_account_id,
		       COALESCE(i.labels::text, '') AS labels
		FROM integrations i
		JOIN integrations_cloud_accounts own ON own.integration_id = i.id AND own.link_role = 'own'
		JOIN cloud_accounts ca ON ca.id = own.cloud_account_id AND ca.status = 'active'
		JOIN integration_config_values dk ON dk.integration_id = i.id AND dk.name = 'datasource_key'
		LEFT JOIN (
			SELECT DISTINCT ON (integration_id) integration_id, cloud_account_id
			FROM integrations_cloud_accounts
			WHERE link_role = 'discovery_target'
			ORDER BY integration_id, id DESC
		) target ON target.integration_id = i.id
		WHERE i.type = 'discovery' AND i.status = 'enabled'
		  AND i.created_at > now() - interval '24 hours'
		  AND COALESCE(target.cloud_account_id, own.cloud_account_id) = own.cloud_account_id
		  AND EXISTS (
			SELECT 1 FROM integrations s
			JOIN integrations_cloud_accounts sa ON sa.integration_id = s.id AND sa.cloud_account_id = own.cloud_account_id
			JOIN integration_config_values sk ON sk.integration_id = s.id AND sk.name = 'datasource_key' AND sk.value = dk.value || ':ssh'
			WHERE s.type = 'ssh' AND s.status = 'enabled')
		  AND NOT EXISTS (
			SELECT 1 FROM cloud_resourses r
			WHERE r.tenant = i.tenant_id
			  AND r.account = own.cloud_account_id
			  AND r.resourse_id LIKE 'vm-%')`)
	if err != nil {
		return nil, fmt.Errorf("vmpackage: list first-sweep datasources: %w", err)
	}

	datasources := make([]DiscoveryDatasource, 0, len(rows))
	for _, r := range rows {
		labels, ok := eligibleDiscoveryLabels(r.Labels)
		if !ok {
			continue
		}
		if cidrAddressCount(labels.AllowedCIDRs, firstSweepMaxAddresses) > firstSweepMaxAddresses {
			continue
		}
		datasources = append(datasources, DiscoveryDatasource{
			IntegrationID:   r.IntegrationID,
			TenantID:        r.TenantID,
			AccountID:       r.AccountID,
			TargetAccountID: r.TargetAccountID.String,
			Labels:          labels,
		})
	}
	return datasources, nil
}
