package common

import "strings"

// VMMachineIDMetaKey is the cloud_resourses.meta key that holds a VM's
// normalized machine id. vmpackage discovery writes it from forager's
// `machine-id` collector; the VM-subject resolver reads it to attach an alert
// whose only identity is the node-agent's machine id.
const VMMachineIDMetaKey = "machine_id"

// NormalizeMachineID reduces a machine id to one comparable form: 32 lowercase
// hex characters. /etc/machine-id is written that way, while the node-agent
// reports the same 128 bits as a dashed UUID in its `instance`, `machine_id`
// and `system_uuid` labels. Anything that is not a machine id (an IP, a
// hostname, an empty or truncated value) returns "" so it can never match.
func NormalizeMachineID(raw string) string {
	id := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "-", ""))
	if len(id) != 32 {
		return ""
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return id
}
