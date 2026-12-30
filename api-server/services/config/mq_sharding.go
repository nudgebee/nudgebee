package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// MqShardingEventEnrich is the MQ_SHARDING key for the event enrichment queue.
// It names the logical queue, so it does not change with
// RABBIT_MQ_EVENT_ENRICH_QUEUE.
const MqShardingEventEnrich = "event_enrich"

// MqShardSpec splits one queue by tenant: some tenants get their own queue, the
// rest are hashed over Shards shared queues. See
// docs/ee/tenant-sharded-alert-queues-spec.md.
type MqShardSpec struct {
	// Shards is the number of hashed shared queues.
	Shards int `json:"shards"`
	// Dedicated tenants each get their own queue.
	Dedicated []string `json:"dedicated"`
	// DedicatedWorkers is the worker count per pod on each dedicated queue.
	DedicatedWorkers int `json:"dedicated_workers"`
	// SharedWorkers is the worker count per pod on each hashed queue.
	SharedWorkers int `json:"shared_workers"`
	// RetiredShards is the old shard count after a decrease. Shards
	// Shards..RetiredShards-1 are drained, then deleted.
	RetiredShards int `json:"retired_shards"`
	// RetiredDedicated are former dedicated tenants whose queues are drained,
	// then deleted.
	RetiredDedicated []string `json:"retired_dedicated"`
}

// mqShardingQueues are the queues MQ_SHARDING may configure.
var mqShardingQueues = []string{MqShardingEventEnrich}

// ParseMqSharding parses MQ_SHARDING. An empty value means no queue is sharded.
// defaultWorkers gives each queue's worker count when the spec leaves one out.
//
// Any error must stop the pod: falling back to unsharded would quietly put a
// dedicated tenant's bursts back in front of everyone else.
func ParseMqSharding(raw string, defaultWorkers map[string]int) (map[string]MqShardSpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]MqShardSpec{}, nil
	}
	var specs map[string]MqShardSpec
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&specs); err != nil {
		return nil, fmt.Errorf("MQ_SHARDING: %w", err)
	}
	for queue, spec := range specs {
		if !slices.Contains(mqShardingQueues, queue) {
			return nil, fmt.Errorf("MQ_SHARDING: unknown queue %q (valid: %v)", queue, mqShardingQueues)
		}
		if spec.Shards == 0 {
			spec.Shards = 1
		}
		if spec.DedicatedWorkers == 0 {
			spec.DedicatedWorkers = defaultWorkers[queue]
		}
		if spec.SharedWorkers == 0 {
			// Today's workers split across the shards, so turning sharding on
			// doesn't multiply them: ceil(concurrency / shards).
			spec.SharedWorkers = max(1, (defaultWorkers[queue]+spec.Shards-1)/max(spec.Shards, 1))
		}
		if err := validateMqShardSpec(spec); err != nil {
			return nil, fmt.Errorf("MQ_SHARDING[%s]: %w", queue, err)
		}
		specs[queue] = spec
	}
	return specs, nil
}

// MqShardWorkers is the number of workers one pod runs for a sharded queue:
// the legacy queue at legacyWorkers, every active queue at its own count, and
// one per retired queue.
func MqShardWorkers(spec MqShardSpec, legacyWorkers int) int {
	return legacyWorkers +
		spec.Shards*spec.SharedWorkers +
		len(spec.Dedicated)*spec.DedicatedWorkers +
		max(spec.RetiredShards-spec.Shards, 0) +
		len(spec.RetiredDedicated)
}

// CheckMqShardWorkers rejects a config whose workers per pod reach the database
// pool size: every busy enrichment worker holds a connection, and the pool is
// shared with the API and every other consumer.
func CheckMqShardWorkers(specs map[string]MqShardSpec, legacyWorkers map[string]int, dbPool int) error {
	if dbPool <= 0 {
		return nil
	}
	for queue, spec := range specs {
		if total := MqShardWorkers(spec, legacyWorkers[queue]); total >= dbPool {
			return fmt.Errorf("MQ_SHARDING[%s]: %d workers per pod would use the whole database pool (%d); lower the worker counts", queue, total, dbPool)
		}
	}
	return nil
}

func validateMqShardSpec(spec MqShardSpec) error {
	switch {
	case spec.Shards < 1:
		return fmt.Errorf("shards must be at least 1, got %d", spec.Shards)
	case spec.DedicatedWorkers < 1:
		return fmt.Errorf("dedicated_workers must be at least 1, got %d", spec.DedicatedWorkers)
	case spec.SharedWorkers < 1:
		return fmt.Errorf("shared_workers must be at least 1, got %d", spec.SharedWorkers)
	case spec.RetiredShards < 0:
		return fmt.Errorf("retired_shards must not be negative, got %d", spec.RetiredShards)
	case spec.RetiredShards != 0 && spec.RetiredShards <= spec.Shards:
		return fmt.Errorf("retired_shards (%d) must be greater than shards (%d), or 0", spec.RetiredShards, spec.Shards)
	}
	seen := map[string]string{}
	for _, list := range []struct {
		name    string
		tenants []string
	}{{"dedicated", spec.Dedicated}, {"retired_dedicated", spec.RetiredDedicated}} {
		for _, tenant := range list.tenants {
			if tenant == "" || strings.ContainsAny(tenant, " .\t\n") {
				return fmt.Errorf("%s: invalid tenant id %q", list.name, tenant)
			}
			if prev, ok := seen[tenant]; ok {
				return fmt.Errorf("tenant %s is listed in both %s and %s", tenant, prev, list.name)
			}
			seen[tenant] = list.name
		}
	}
	return nil
}
