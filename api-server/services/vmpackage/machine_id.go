package vmpackage

import (
	"fmt"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
)

// machineIDCollector is the discovery_inventory collector that returns the
// host's /etc/machine-id.
const machineIDCollector = "machine-id"

// recordMachineID stores the host's normalized machine id on its inventory row,
// which is what lets an alert labelled only with the node-agent's machine id
// find its VM (integrations/core ResolveVMSubject reads it back).
//
// It merges the single key into meta rather than replacing meta, and skips the
// write when the stored value already matches, so a rescan of an unchanged host
// is a no-op. A host that returned no usable id is left as it was: an absent
// collector (an older content pack) must not erase an id recorded earlier.
//
// Reports whether a usable id was present, so the caller can log the miss.
func recordMachineID(tenantID, accountID, cloudResourceID string, collectors map[string]string) (bool, error) {
	id := common.NormalizeMachineID(collectors[machineIDCollector])
	if id == "" {
		return false, nil
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return true, fmt.Errorf("vmpackage: record machine id: %w", err)
	}
	_, err = dbms.Db.Exec(`
		UPDATE cloud_resourses
		SET meta = COALESCE(meta, '{}'::jsonb) || jsonb_build_object($1::text, $2::text)
		WHERE id = $3 AND account = $4 AND tenant = $5
		  AND meta->>$1 IS DISTINCT FROM $2`,
		common.VMMachineIDMetaKey, id, cloudResourceID, accountID, tenantID)
	if err != nil {
		return true, fmt.Errorf("vmpackage: record machine id: %w", err)
	}
	return true, nil
}
